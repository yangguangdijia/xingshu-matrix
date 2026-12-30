package observability

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

type ScopedAnomalies struct {
	db        store.DB
	authorize AnomalyAuthorizer
	load      AnomalyLoader
}

func NewScopedAnomalies(db store.DB, authorize AnomalyAuthorizer, load AnomalyLoader) (*ScopedAnomalies, error) {
	if db == nil || authorize == nil || load == nil {
		return nil, ErrAnomalyDenied
	}
	return &ScopedAnomalies{db: db, authorize: authorize, load: load}, nil
}

func normalizeAnomalyRequest(req AnomalyRequest) (AnomalyRequest, error) {
	if req.Scope.TenantID == uuid.Nil || req.Scope.ClusterID <= 0 || strings.TrimSpace(req.Scope.Environment) == "" ||
		!validIntakeText(req.Scope.Environment, 128) || !rbac.ValidNamespace(req.Scope.Namespace) || req.ProjectionID == uuid.Nil ||
		!validNoiseInterval(req.From, req.AsOf) {
		return AnomalyRequest{}, ErrAnomalyInvalid
	}
	req.From, req.AsOf = req.From.UTC(), req.AsOf.UTC()
	return req, nil
}

func (s *ScopedAnomalies) grant(ctx context.Context, a AnomalyAccess) (AnomalyGrant, error) {
	p := rbac.FromContext(ctx)
	scope := a.Request.Scope
	if s == nil || s.db == nil || s.authorize == nil || s.load == nil || ctx.Err() != nil || p == nil || p.UserID <= 0 || !p.Can(PermMetricsRead) ||
		!p.CanEnv(scope.Environment) || !p.CanCluster(scope.ClusterID) || !p.CanNamespace(scope.ClusterID, scope.Namespace) {
		return AnomalyGrant{}, ErrAnomalyDenied
	}
	g, err := s.authorize(ctx, p, a)
	if err != nil || ctx.Err() != nil || g.SubjectID != p.UserID || g.Version == uuid.Nil || !g.Synthetic || !g.Ordinary {
		return AnomalyGrant{}, ErrAnomalyDenied
	}
	return g, nil
}

func (s *ScopedAnomalies) checks(ctx context.Context, req AnomalyRequest, g AnomalyGrant) ([]AnomalySeries, []AnomalyDetection, []AnomalyCheck, error) {
	p, err := s.load(ctx, req, g)
	if err != nil || ctx.Err() != nil || p.Request.Scope != req.Scope || p.Request.ProjectionID != req.ProjectionID ||
		!p.Request.From.Equal(req.From) || !p.Request.AsOf.Equal(req.AsOf) || p.Version != g.Version || !p.Synthetic || !p.Ordinary {
		return nil, nil, nil, ErrAnomalyDenied
	}
	if len(p.Series) > anomalyMaxSeries {
		return nil, nil, nil, ErrAnomalyInvalid
	}
	series := slices.Clone(p.Series)
	slices.SortFunc(series, func(a, b AnomalySeries) int { return strings.Compare(a.ID.String(), b.ID.String()) })
	var detections []AnomalyDetection
	checks := make([]AnomalyCheck, 0, 4*len(series))
	total := 0
	for i, x := range series {
		total += len(x.Samples)
		if total > anomalyMaxTotal || (i > 0 && series[i-1].ID == x.ID) {
			return nil, nil, nil, ErrAnomalyInvalid
		}
		if err := validateAnomalySeries(req, x); err != nil {
			return nil, nil, nil, err
		}
		d, c := analyzeAnomalySeries(req, x)
		detections = append(detections, d...)
		checks = append(checks, c...)
	}
	return series, detections, checks, nil
}

type AnomalyFeedback struct {
	SeriesID             uuid.UUID
	Kind, Action, Reason string
}

type AnomalyItem struct {
	AnomalyDetection
	FalsePositiveReason string
}

type AnomalyGroup struct {
	Service, Metric, Unit, Kind, Direction string
	BucketStart                            time.Time
	Reason                                 string
	Items                                  []AnomalyItem
}

type AnomalyProjection struct {
	Request     AnomalyRequest
	Version     uuid.UUID
	RuleVersion string
	Checks      []AnomalyCheck
	Groups      []AnomalyGroup
}

type anomalyFindingKey struct {
	id   uuid.UUID
	kind string
}
type anomalyAnnotation struct {
	split         bool
	falsePositive string
}
type anomalyGroupKey struct {
	service, metric, unit, kind, direction string
	bucket                                 time.Time
	split                                  uuid.UUID
}

func groupAnomalies(series []AnomalySeries, detections []AnomalyDetection, annotations map[anomalyFindingKey]anomalyAnnotation) []AnomalyGroup {
	type groupingMetadata struct{ service, metric, unit string }
	byID := make(map[uuid.UUID]groupingMetadata, len(series))
	for _, v := range series {
		byID[v.ID] = groupingMetadata{v.Service, v.Metric, v.Unit}
	}
	indices := map[anomalyGroupKey]int{}
	groups := make([]AnomalyGroup, 0)
	for _, d := range detections {
		x := byID[d.SeriesID]
		a := annotations[anomalyFindingKey{d.SeriesID, d.Kind}]
		k := anomalyGroupKey{service: x.service, metric: x.metric, unit: x.unit, kind: d.Kind, direction: d.Direction, bucket: d.At.UTC().Truncate(5 * time.Minute)}
		if a.split || strings.TrimSpace(x.service) == "" {
			k.split = d.SeriesID
		}
		i, ok := indices[k]
		if !ok {
			i = len(groups)
			indices[k] = i
			reason := "same_scope_service_metric_unit_kind_direction_and_utc_bucket"
			if a.split {
				reason = "manual_split"
			} else if strings.TrimSpace(x.service) == "" {
				reason = "service_unknown_no_merge"
			}
			groups = append(groups, AnomalyGroup{Service: k.service, Metric: k.metric, Unit: k.unit, Kind: k.kind, Direction: k.direction, BucketStart: k.bucket, Reason: reason})
		}
		groups[i].Items = append(groups[i].Items, AnomalyItem{AnomalyDetection: d, FalsePositiveReason: a.falsePositive})
	}
	for i := range groups {
		if len(groups[i].Items) == 1 && groups[i].Reason == "same_scope_service_metric_unit_kind_direction_and_utc_bucket" {
			groups[i].Reason = "no_matching_peer"
		}
	}
	return groups
}

func anomalyFeedbackArgs(req AnomalyRequest, g AnomalyGrant) []any {
	return []any{req.Scope.TenantID, req.Scope.Environment, req.Scope.ClusterID, req.Scope.Namespace, g.SubjectID, req.ProjectionID, g.Version, anomalyRuleVersion}
}

const anomalyFeedbackWhere = `tenant_id=$1 AND environment=$2 AND cluster_id=$3 AND namespace=$4 AND subject_id=$5
	AND projection_id=$6 AND projection_version=$7 AND rule_version=$8`

func anomalyError(err error) error {
	if err == nil || errors.Is(err, ErrAnomalyDenied) || errors.Is(err, ErrAnomalyInvalid) || errors.Is(err, ErrAnomalyConflict) {
		return err
	}
	return ErrAnomalyUnavailable
}

func (s *ScopedAnomalies) recheck(ctx context.Context, a AnomalyAccess, g AnomalyGrant) error {
	if current, err := s.grant(ctx, a); err != nil || current != g {
		return ErrAnomalyDenied
	}
	return nil
}

func (s *ScopedAnomalies) Evaluate(ctx context.Context, req AnomalyRequest) (AnomalyProjection, error) {
	req, err := normalizeAnomalyRequest(req)
	if err != nil {
		return AnomalyProjection{}, err
	}
	a := AnomalyAccess{Request: req, Operation: "evaluate"}
	g, err := s.grant(ctx, a)
	if err != nil {
		return AnomalyProjection{}, err
	}
	series, detections, checks, err := s.checks(ctx, req, g)
	if err != nil {
		return AnomalyProjection{}, err
	}
	visible := make(map[anomalyFindingKey]bool, len(detections))
	for _, d := range detections {
		visible[anomalyFindingKey{d.SeriesID, d.Kind}] = true
	}
	annotations := map[anomalyFindingKey]anomalyAnnotation{}
	rows, err := s.db.Query(ctx, `SELECT series_id,detection_kind,action,reason FROM obs_scoped_anomaly_feedback WHERE `+anomalyFeedbackWhere+` LIMIT 513`, anomalyFeedbackArgs(req, g)...)
	if err != nil {
		return AnomalyProjection{}, ErrAnomalyUnavailable
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		n++
		if n > 512 {
			return AnomalyProjection{}, ErrAnomalyUnavailable
		}
		var f AnomalyFeedback
		if err := rows.Scan(&f.SeriesID, &f.Kind, &f.Action, &f.Reason); err != nil {
			return AnomalyProjection{}, ErrAnomalyUnavailable
		}
		k := anomalyFindingKey{f.SeriesID, f.Kind}
		if !visible[k] {
			continue
		}
		v := annotations[k]
		if f.Action == "split" {
			v.split = true
		} else if f.Action == "false_positive" {
			v.falsePositive = f.Reason
		}
		annotations[k] = v
	}
	if rows.Err() != nil {
		return AnomalyProjection{}, ErrAnomalyUnavailable
	}
	groups := groupAnomalies(series, detections, annotations)
	if err := s.recheck(ctx, a, g); err != nil {
		return AnomalyProjection{}, err
	}
	return AnomalyProjection{Request: req, Version: g.Version, RuleVersion: anomalyRuleVersion, Checks: checks, Groups: groups}, nil
}

func validAnomalyFeedback(f AnomalyFeedback) bool {
	if f.SeriesID == uuid.Nil {
		return false
	}
	switch f.Kind {
	case "seasonal", "change_point", "outlier", "exhaustion":
	default:
		return false
	}
	if f.Action == "split" {
		return f.Reason == "separate_signal"
	}
	if f.Action != "false_positive" {
		return false
	}
	switch f.Reason {
	case "known_expected", "data_quality", "threshold_mismatch", "other":
		return true
	}
	return false
}

// RecordFeedback keeps an operator decision for this exact subject and
// immutable detection. It changes only that subject's projection, never the
// detector baseline, other users' views, or any actual alert/rule.
func (s *ScopedAnomalies) RecordFeedback(ctx context.Context, req AnomalyRequest, expected uuid.UUID, f AnomalyFeedback) error {
	req, err := normalizeAnomalyRequest(req)
	if err != nil || expected == uuid.Nil || !validAnomalyFeedback(f) {
		return ErrAnomalyInvalid
	}
	a := AnomalyAccess{Request: req, Operation: f.Action, SeriesID: f.SeriesID, DetectionKind: f.Kind}
	g, err := s.grant(ctx, a)
	if err != nil {
		return err
	}
	if g.Version != expected {
		return ErrAnomalyConflict
	}
	view := AnomalyAccess{Request: req, Operation: "evaluate"}
	if err := s.recheck(ctx, view, g); err != nil {
		return err
	}
	_, detections, _, err := s.checks(ctx, req, g)
	if err != nil {
		return err
	}
	found := false
	for _, d := range detections {
		if d.SeriesID == f.SeriesID && d.Kind == f.Kind {
			found = true
			break
		}
	}
	if !found {
		return ErrAnomalyDenied
	}
	return anomalyError(store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		args := append(anomalyFeedbackArgs(req, g), f.SeriesID, f.Kind, f.Action)
		_, err := tx.Exec(ctx, `INSERT INTO obs_scoped_anomaly_feedback(tenant_id,environment,cluster_id,namespace,subject_id,projection_id,
			projection_version,rule_version,series_id,detection_kind,action,reason) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
			ON CONFLICT DO NOTHING`, append(args, f.Reason)...)
		if err != nil {
			return err
		}
		var reason string
		if err := tx.QueryRow(ctx, `SELECT reason FROM obs_scoped_anomaly_feedback WHERE `+anomalyFeedbackWhere+
			` AND series_id=$9 AND detection_kind=$10 AND action=$11`, args...).Scan(&reason); err != nil {
			return err
		}
		if reason != f.Reason {
			return ErrAnomalyConflict
		}
		if err := s.recheck(ctx, view, g); err != nil {
			return err
		}
		return s.recheck(ctx, a, g)
	}))
}
