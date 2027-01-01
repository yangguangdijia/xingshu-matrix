package observability

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/jobs"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

const (
	inspectionJobType     = "observability.private_inspection_report"
	inspectionRuleVersion = "health-alert-snapshot/v1"
	inspectionLimit       = 200
	inspectionDayLayout   = "2006-01-02"
)

var (
	ErrInspectionDenied      = errors.New("private inspection report access denied")
	ErrInspectionUnavailable = errors.New("private inspection report unavailable")
	ErrInspectionInvalid     = errors.New("invalid private inspection report scope or schedule")
)

// InspectionScope identifies one namespace and one UTC capture day.
type InspectionScope struct {
	ClusterID int64
	Namespace string
	Day       string
}

// InspectionGrant covers the complete eligible health-alert projection in one
// namespace. The adapter must change ProjectionVersion on any change in the
// effective scope, permitted projection or trusted source binding. SourceID
// must identify the existing health collector, not a user-selected datasource.
type InspectionGrant struct {
	TenantID          uuid.UUID
	SubjectID         int64
	ProjectionVersion uuid.UUID
	SourceID          int64
	Environment       string
}

// InspectionDelegation is an opaque reference to a revocable grant to run a
// daily snapshot as the subject. It is not a credential and does not itself
// authorize access.
type InspectionDelegation struct {
	TenantID  uuid.UUID
	SubjectID int64
	ID        uuid.UUID
}

// InspectionAuthorization resolves current grants from trusted identities and
// policies, including alert:read, identity and token ceilings, tenant, cluster,
// namespace, and access to all selected evidence fields and references. No
// method may authorize using the worker's privileges. AuthorizeExecution must
// re-resolve the delegated subject for the exact scope on each call. Return
// ErrInspectionDenied for a definitive refusal, not for an unavailable policy.
type InspectionAuthorization interface {
	AuthorizeSchedule(context.Context, *rbac.Principal, InspectionScope) (InspectionGrant, InspectionDelegation, error)
	AuthorizeExecution(context.Context, InspectionDelegation, InspectionScope) (InspectionGrant, error)
	AuthorizeRead(context.Context, *rbac.Principal, InspectionScope) (InspectionGrant, error)
}

// InspectionRetention must supply an approved expiry for this tenant, scope and
// capture day on each call. Return ErrInspectionDenied for a definitive refusal.
// No default is inferred. An enabled installation
// must also arrange physical deletion from the report store and its backups.
type InspectionRetention func(context.Context, InspectionGrant, InspectionScope) (time.Time, error)

// InspectionEvidence refers to an existing health finding and copies only its
// allowlisted observation, source state and timestamp, not object identifiers,
// messages, labels, annotations, or diagnostics.
type InspectionEvidence struct {
	AlertID        int64     `json:"alert_id"`
	Kind           string    `json:"kind"`
	Reason         string    `json:"reason"`
	State          string    `json:"state"`
	LastReceivedAt time.Time `json:"last_received_at"`
}

// InspectionReport is a human-readable snapshot, not a completed scan or an
// assessment of the namespace's health. Counts are present only for observed
// records; they never stand for all risk in the namespace or the day.
type InspectionReport struct {
	Day            string               `json:"day"`
	CapturedAt     time.Time            `json:"captured_at"`
	RuleVersion    string               `json:"rule_version"`
	Mode           string               `json:"mode"`
	Coverage       string               `json:"coverage"`
	RiskAssessment string               `json:"risk_assessment"`
	Unknowns       []string             `json:"unknowns"`
	Evidence       []InspectionEvidence `json:"evidence"`
	ObservedCounts map[string]int       `json:"observed_counts,omitempty"`
	Truncated      bool                 `json:"truncated"`
}

type PrivateInspectionReports struct {
	db        store.DB
	queue     *jobs.PgStore
	authority InspectionAuthorization
	retention InspectionRetention
}

// RegisterPrivateInspectionReports is explicit server-side wiring. It neither
// enqueues jobs nor starts a scheduler or registers an HTTP route.
func RegisterPrivateInspectionReports(db store.DB, registry *jobs.Registry, authority InspectionAuthorization, retention InspectionRetention) (*PrivateInspectionReports, error) {
	if db == nil || registry == nil || authority == nil || retention == nil {
		return nil, ErrInspectionDenied
	}
	s := &PrivateInspectionReports{db: db, queue: &jobs.PgStore{DB: db, Registry: registry}, authority: authority, retention: retention}
	if err := registry.Register(inspectionJobType, s.execute, jobs.HandlerOptions{Timeout: 30 * time.Second}); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *PrivateInspectionReports) ready() bool {
	return s != nil && s.db != nil && s.queue != nil && s.authority != nil && s.retention != nil
}

func inspectionDay(scope InspectionScope) (time.Time, error) {
	day, err := time.Parse(inspectionDayLayout, scope.Day)
	if err != nil || day.Year() < 1 || day.Format(inspectionDayLayout) != scope.Day || scope.ClusterID <= 0 || !rbac.ValidNamespace(scope.Namespace) {
		return time.Time{}, ErrInspectionInvalid
	}
	return day, nil
}

func validInspectionGrant(g InspectionGrant, subjectID int64) bool {
	return subjectID > 0 && g.SubjectID == subjectID && g.TenantID != uuid.Nil && g.ProjectionVersion != uuid.Nil && g.SourceID > 0 && g.Environment != ""
}

// The queue persists errors in an admin-visible field. Never forward adapter
// details or turn an interrupted policy lookup into a permanent refusal.
func inspectionPolicyError(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.Is(err, ErrInspectionDenied):
		return ErrInspectionDenied
	default:
		return ErrInspectionUnavailable
	}
}

func (s *PrivateInspectionReports) approvedExpiry(ctx context.Context, grant InspectionGrant, scope InspectionScope) (time.Time, error) {
	expires, err := s.retention(ctx, grant, scope)
	if err := inspectionPolicyError(ctx, err); err != nil {
		return time.Time{}, err
	}
	expires = expires.UTC().Truncate(time.Microsecond)
	if !expires.After(time.Now()) {
		return time.Time{}, ErrInspectionDenied
	}
	return expires, nil
}

// ScheduleDay makes one explicitly requested daily job. The authenticated
// caller is always the report owner; it cannot pass another subject. No
// subscription, recurrence, backfill or scheduling loop is created here.
// A stale daily key returns ErrInspectionUnavailable; it cannot renew retention
// or silently create a second attempt budget for a dead job.
func (s *PrivateInspectionReports) ScheduleDay(ctx context.Context, scope InspectionScope, runAt time.Time) error {
	p := rbac.FromContext(ctx)
	if !s.ready() || p == nil || p.UserID <= 0 || !p.Can(PermAlertRead) {
		return ErrInspectionDenied
	}
	day, err := inspectionDay(scope)
	if err != nil || runAt.Before(day) || !runAt.Before(day.AddDate(0, 0, 1)) || !time.Now().Before(day.AddDate(0, 0, 1)) {
		return ErrInspectionInvalid
	}
	grant, delegation, err := s.authority.AuthorizeSchedule(ctx, p, scope)
	if err != nil || !validInspectionGrant(grant, p.UserID) || delegation.ID == uuid.Nil || delegation.SubjectID != p.UserID || delegation.TenantID != grant.TenantID {
		return ErrInspectionDenied
	}
	expires, err := s.approvedExpiry(ctx, grant, scope)
	if err != nil || !expires.After(runAt) {
		return ErrInspectionDenied
	}
	id, err := uuid.NewRandom()
	if err != nil {
		return ErrInspectionUnavailable
	}
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `INSERT INTO obs_private_inspection_reports
			(id, tenant_id, subject_id, cluster_id, namespace, datasource_id, report_day, projection_version, rule_version, delegation_id, expires_at)
			VALUES ($1,$2,$3,$4,$5,$6,$7::text::date,$8,$9,$10,$11)
			ON CONFLICT (tenant_id, subject_id, cluster_id, namespace, report_day, projection_version, rule_version) DO NOTHING`,
			id, grant.TenantID, p.UserID, scope.ClusterID, scope.Namespace, grant.SourceID, scope.Day, grant.ProjectionVersion, inspectionRuleVersion, delegation.ID, expires)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			// A conflicting insert can commit while INSERT waits. Use a fresh
			// statement snapshot to see both its private row and its queue job.
			var available bool
			err := tx.QueryRow(ctx, `SELECT EXISTS (
				SELECT 1 FROM obs_private_inspection_reports AS r
				WHERE r.tenant_id=$1 AND r.subject_id=$2 AND r.cluster_id=$3 AND r.namespace=$4
				  AND r.report_day=$5::text::date AND r.projection_version=$6 AND r.rule_version=$7
				  AND r.datasource_id=$8 AND r.expires_at > clock_timestamp() AND r.expires_at <= $9
				  AND (r.generated_at IS NOT NULL OR EXISTS (
					SELECT 1 FROM platform_jobs AS j WHERE j.id=r.job_id AND j.type=$10
					  AND j.status IN ('queued','running','failed')
					  AND j.run_at < r.expires_at AND j.run_at < $11
				  ))
			)`, grant.TenantID, p.UserID, scope.ClusterID, scope.Namespace, scope.Day, grant.ProjectionVersion,
				inspectionRuleVersion, grant.SourceID, expires, inspectionJobType, day.AddDate(0, 0, 1)).Scan(&available)
			if err != nil || !available {
				return ErrInspectionUnavailable
			}
			return nil
		}
		// Existing job administration endpoints can see payload and CreatedBy.
		// Keep both identity and scope in the private table, joined by job ID.
		jobID, err := s.queue.EnqueueTx(ctx, tx, jobs.EnqueueRequest{Type: inspectionJobType, RunAt: runAt})
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE obs_private_inspection_reports SET job_id=$2 WHERE id=$1`, id, jobID)
		return err
	})
	if err != nil {
		return ErrInspectionUnavailable
	}
	return nil
}

type inspectionJob struct {
	id         uuid.UUID
	scope      InspectionScope
	delegation InspectionDelegation
	version    uuid.UUID
	sourceID   int64
	expiresAt  time.Time
	generated  bool
}

func (s *PrivateInspectionReports) executionGrant(ctx context.Context, r inspectionJob) (InspectionGrant, error) {
	g, err := s.authority.AuthorizeExecution(ctx, r.delegation, r.scope)
	if err := inspectionPolicyError(ctx, err); err != nil {
		return InspectionGrant{}, err
	}
	if !validInspectionGrant(g, r.delegation.SubjectID) || g.TenantID != r.delegation.TenantID || g.ProjectionVersion != r.version || g.SourceID != r.sourceID {
		return InspectionGrant{}, ErrInspectionDenied
	}
	expires, err := s.approvedExpiry(ctx, g, r.scope)
	if err != nil {
		return InspectionGrant{}, err
	}
	if expires.Before(r.expiresAt) || !r.expiresAt.After(time.Now()) {
		return InspectionGrant{}, ErrInspectionDenied
	}
	return g, nil
}

func inspectionGrantFailure(err error) error {
	if errors.Is(err, ErrInspectionDenied) {
		return jobs.Permanent(ErrInspectionDenied)
	}
	return err
}

func (s *PrivateInspectionReports) execute(ctx context.Context, job *jobs.Job) error {
	if !s.ready() || job == nil || job.Type != inspectionJobType || job.ID <= 0 || job.LockedBy == "" || job.Attempts <= 0 {
		return jobs.Permanent(ErrInspectionDenied)
	}
	var r inspectionJob
	err := s.db.QueryRow(ctx, `SELECT id, tenant_id, subject_id, delegation_id, cluster_id, namespace, datasource_id,
		to_char(report_day,'YYYY-MM-DD'), projection_version, expires_at, generated_at IS NOT NULL
		FROM obs_private_inspection_reports WHERE job_id=$1 AND rule_version=$2`, job.ID, inspectionRuleVersion).Scan(
		&r.id, &r.delegation.TenantID, &r.delegation.SubjectID, &r.delegation.ID, &r.scope.ClusterID, &r.scope.Namespace, &r.sourceID,
		&r.scope.Day, &r.version, &r.expiresAt, &r.generated)
	if errors.Is(err, pgx.ErrNoRows) {
		return jobs.Permanent(ErrInspectionUnavailable)
	}
	if err != nil {
		return ErrInspectionUnavailable
	}
	grant, err := s.executionGrant(ctx, r)
	if err != nil {
		return inspectionGrantFailure(err)
	}
	if r.generated {
		return nil
	}
	day, err := inspectionDay(r.scope)
	now := time.Now()
	if err != nil || now.Before(day) || !now.Before(day.AddDate(0, 0, 1)) {
		return jobs.Permanent(ErrInspectionInvalid)
	}
	evidence, capturedAt, truncated, err := s.snapshot(ctx, r.scope, grant, day)
	if err != nil {
		return err
	}
	if capturedAt.Before(day) || !capturedAt.Before(day.AddDate(0, 0, 1)) {
		return jobs.Permanent(ErrInspectionInvalid)
	}
	current, err := s.executionGrant(ctx, r)
	if err != nil {
		return inspectionGrantFailure(err)
	}
	if current != grant {
		return jobs.Permanent(ErrInspectionDenied)
	}
	raw, err := json.Marshal(evidence)
	if err != nil {
		return ErrInspectionUnavailable
	}
	// Lock the exact attempt while publishing. An old attempt cannot publish
	// after lease expiry or re-claim, even by the same worker ID.
	tag, err := s.db.Exec(ctx, `WITH lease AS (
		SELECT id, locked_until FROM platform_jobs WHERE id=$2 AND type=$3 AND status='running' AND locked_by=$4
		  AND attempts=$5 AND locked_until > clock_timestamp() FOR UPDATE
	) UPDATE obs_private_inspection_reports AS r
	  SET evidence=$6::jsonb, truncated=$7, generated_at=$8 FROM lease
	  WHERE r.id=$1 AND r.job_id=lease.id AND r.generated_at IS NULL
	    AND lease.locked_until > clock_timestamp() AND r.expires_at > clock_timestamp()`,
		r.id, job.ID, inspectionJobType, job.LockedBy, job.Attempts, string(raw), truncated, capturedAt)
	if err != nil {
		return ErrInspectionUnavailable
	}
	if tag.RowsAffected() != 1 {
		return jobs.ErrLeaseLost
	}
	return nil
}

// healthInspectionSourceClause binds the configured collector to the exact
// cluster and its current registered environment, not an alert's labels alone.
const healthInspectionSourceClause = `FROM obs_datasources AS ds JOIN cluster_clusters AS cl ON cl.id=$2
	WHERE ds.id=$1 AND ds.env=$3 AND cl.env=$3 AND ds.type='kubernetes' AND ds.created_by='aiops'
	  AND ds.options->>'managed_by'='aiops' AND ds.options->>'cluster_id'=$4`

func (s *PrivateInspectionReports) snapshot(ctx context.Context, scope InspectionScope, g InspectionGrant, day time.Time) ([]InspectionEvidence, time.Time, bool, error) {
	rows, err := s.db.Query(ctx, `WITH source AS (SELECT ds.id `+healthInspectionSourceClause+`)
		SELECT statement_timestamp(), a.id, a.labels->>'kind', a.alertname, a.status, a.last_received_at
		FROM source LEFT JOIN LATERAL (
			SELECT a.id, a.labels, a.alertname, a.status, a.last_received_at FROM obs_alerts AS a
			WHERE a.datasource_id=source.id AND a.labels->>'cluster_id'=$4 AND a.labels->>'namespace'=$5
			  AND a.labels->>'reason'=a.alertname AND a.last_received_at >= $6 AND a.last_received_at <= statement_timestamp()
			  AND (a.labels->>'kind', a.alertname) IN (
				('Pod','CrashLoopBackOff'), ('Pod','ImagePullBackOff'), ('Pod','ErrImagePull'),
				('Pod','CreateContainerConfigError'), ('Pod','RunContainerError'), ('Pod','OOMKilled'),
				('Pod','PodPending'), ('Pod','PodFailed'), ('Deployment','DeploymentUnavailable'),
				('StatefulSet','StatefulSetNotReady'), ('DaemonSet','DaemonSetNotReady'),
				('PersistentVolumeClaim','VolumePending'))
			ORDER BY a.last_received_at DESC, a.id DESC LIMIT $7
		) AS a ON TRUE ORDER BY a.last_received_at DESC, a.id DESC`,
		g.SourceID, scope.ClusterID, g.Environment, strconv.FormatInt(scope.ClusterID, 10), scope.Namespace, day, inspectionLimit+1)
	if err != nil {
		return nil, time.Time{}, false, ErrInspectionUnavailable
	}
	defer rows.Close()
	items := make([]InspectionEvidence, 0)
	var capturedAt time.Time
	for rows.Next() {
		var id *int64
		var kind, reason, state *string
		var last *time.Time
		if err := rows.Scan(&capturedAt, &id, &kind, &reason, &state, &last); err != nil {
			return nil, time.Time{}, false, ErrInspectionUnavailable
		}
		if id != nil && kind != nil && reason != nil && state != nil && last != nil {
			items = append(items, InspectionEvidence{AlertID: *id, Kind: *kind, Reason: *reason, State: *state, LastReceivedAt: last.UTC()})
		}
	}
	if rows.Err() != nil || capturedAt.IsZero() {
		return nil, time.Time{}, false, ErrInspectionUnavailable
	}
	if len(items) > inspectionLimit {
		return items[:inspectionLimit], capturedAt, true, nil
	}
	return items, capturedAt, false, nil
}

func (s *PrivateInspectionReports) readGrant(ctx context.Context, p *rbac.Principal, scope InspectionScope) (InspectionGrant, time.Time, error) {
	g, err := s.authority.AuthorizeRead(ctx, p, scope)
	if err != nil || !validInspectionGrant(g, p.UserID) {
		return InspectionGrant{}, time.Time{}, ErrInspectionDenied
	}
	expires, err := s.approvedExpiry(ctx, g, scope)
	if err != nil {
		return InspectionGrant{}, time.Time{}, ErrInspectionDenied
	}
	return g, expires, nil
}

// ReadDay returns only the caller's own report at the currently authorized
// projection version. Older versions and expired reports are not a fallback.
func (s *PrivateInspectionReports) ReadDay(ctx context.Context, scope InspectionScope) (InspectionReport, error) {
	p := rbac.FromContext(ctx)
	if !s.ready() || p == nil || p.UserID <= 0 || !p.Can(PermAlertRead) {
		return InspectionReport{}, ErrInspectionDenied
	}
	if _, err := inspectionDay(scope); err != nil {
		return InspectionReport{}, err
	}
	grant, expires, err := s.readGrant(ctx, p, scope)
	if err != nil {
		return InspectionReport{}, err
	}
	var result InspectionReport
	var raw []byte
	var storedExpiry time.Time
	readErr := s.db.QueryRow(ctx, `WITH source AS (SELECT ds.id `+healthInspectionSourceClause+`)
		SELECT r.generated_at, r.expires_at, r.truncated, r.evidence
		FROM obs_private_inspection_reports AS r JOIN source ON source.id=r.datasource_id
		WHERE r.tenant_id=$5 AND r.subject_id=$6 AND r.cluster_id=$2 AND r.namespace=$7 AND r.report_day=$8::text::date
		  AND r.projection_version=$9 AND r.rule_version=$10 AND r.generated_at IS NOT NULL
		  AND r.expires_at > clock_timestamp() AND r.expires_at <= $11`,
		grant.SourceID, scope.ClusterID, grant.Environment, strconv.FormatInt(scope.ClusterID, 10), grant.TenantID,
		p.UserID, scope.Namespace, scope.Day, grant.ProjectionVersion, inspectionRuleVersion, expires).Scan(&result.CapturedAt, &storedExpiry, &result.Truncated, &raw)
	current, expiry, err := s.readGrant(ctx, p, scope)
	if err != nil || current != grant {
		return InspectionReport{}, ErrInspectionDenied
	}
	if readErr != nil || !storedExpiry.After(time.Now()) || expiry.Before(storedExpiry) || json.Unmarshal(raw, &result.Evidence) != nil || result.Evidence == nil {
		return InspectionReport{}, ErrInspectionUnavailable
	}
	result.Day, result.RuleVersion = scope.Day, inspectionRuleVersion
	result.Mode, result.Coverage, result.RiskAssessment = "human_readable_snapshot", "unknown", "not_assessed"
	result.CapturedAt = result.CapturedAt.UTC()
	result.Unknowns = []string{"collector_coverage_unverified", "mutable_alert_rows_not_daily_history", "root_cause_and_namespace_risk_not_assessed"}
	if result.Truncated {
		result.Unknowns = append(result.Unknowns, "additional_matching_records_not_included")
	}
	if len(result.Evidence) == 0 {
		result.Unknowns = append(result.Unknowns, "no_visible_records_not_evidence_of_no_risk")
	} else {
		result.ObservedCounts = make(map[string]int)
		for _, item := range result.Evidence {
			result.ObservedCounts[item.State]++
		}
	}
	return result, nil
}
