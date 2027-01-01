package observability

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

var (
	ErrAlertNoiseDenied  = errors.New("offline alert noise analysis is not authorized")
	ErrAlertNoiseInvalid = errors.New("invalid offline alert noise snapshot")
)

const (
	maxNoiseAlerts              = 256
	maxNoiseRules               = 64
	maxNoiseTransitions         = 4096
	maxPerAlertNoiseTransitions = 256
	maxNoiseWindow              = 31 * 24 * time.Hour
)

type AlertNoiseScope struct {
	TenantID    uuid.UUID
	Environment string
	ClusterID   int64
	Namespace   string
}

type AlertNoiseRequest struct {
	Scope        AlertNoiseScope
	ProjectionID uuid.UUID
	From, AsOf   time.Time
}

type AlertNoiseGrant struct {
	SubjectID           int64
	Version             uuid.UUID
	Synthetic, Ordinary bool
}

// AlertNoiseAuthorizer resolves the authenticated subject and current grants.
// It must cover the exact ordinary, synthetic projection and its policies,
// not just the namespace. Version changes on any visibility/policy change.
type AlertNoiseAuthorizer func(context.Context, *rbac.Principal, AlertNoiseRequest) (AlertNoiseGrant, error)

// AlertNoiseLoader returns only an authorized local projection, never a global
// graph with hidden records removed after evaluation. Only the selected fields
// and explicit rules allowed by the grant may be returned. CompleteHistory is
// valid only if the loader can prove a full transition slice for that visible
// series; the alert intake current-state table alone does not prove it.
type AlertNoiseLoader func(context.Context, AlertNoiseRequest, AlertNoiseGrant) (AlertNoiseSnapshot, error)

type AlertNoiseSnapshot struct {
	Scope                 AlertNoiseScope
	ProjectionID, Version uuid.UUID
	Synthetic, Ordinary   bool
	Alerts                []AlertNoiseSeries
	Windows               []AlertNoiseWindow
	Inhibitions           []AlertNoiseInhibition
	FlapThreshold         int
}

type AlertNoiseSeries struct {
	ID                                   uuid.UUID // opaque identity of an authorized series in this projection
	Scope                                AlertNoiseScope
	AlertName, Service, Severity, Status string
	Labels                               map[string]string
	CompleteHistory                      bool
	InitialStatus                        string // state immediately before From; required for complete history
	Transitions                          []AlertNoiseTransition
}

type AlertNoiseWindow struct {
	ID         uuid.UUID
	Scope      AlertNoiseScope
	Kind       string // maintenance or silence, both half-open absolute intervals
	Start, End time.Time
	Matchers   []SilenceMatcher
}

type AlertNoiseInhibition struct {
	ID             uuid.UUID
	Scope          AlertNoiseScope
	Source, Target []SilenceMatcher
	EqualLabels    []string
}

type AlertNoiseEvaluator struct {
	authorize AlertNoiseAuthorizer
	load      AlertNoiseLoader
}

func NewAlertNoiseEvaluator(authorize AlertNoiseAuthorizer, load AlertNoiseLoader) (*AlertNoiseEvaluator, error) {
	if authorize == nil || load == nil {
		return nil, ErrAlertNoiseDenied
	}
	return &AlertNoiseEvaluator{authorize: authorize, load: load}, nil
}

// Evaluate does not persist or mutate any source, policy, alert or notification.
func (e *AlertNoiseEvaluator) Evaluate(ctx context.Context, req AlertNoiseRequest) (AlertNoiseResult, error) {
	p := rbac.FromContext(ctx)
	if e == nil || e.authorize == nil || e.load == nil || p == nil || p.UserID <= 0 || ctx.Err() != nil ||
		!p.Can(PermAlertRead) || !p.CanEnv(req.Scope.Environment) || !p.CanCluster(req.Scope.ClusterID) || !p.CanNamespace(req.Scope.ClusterID, req.Scope.Namespace) {
		return AlertNoiseResult{}, ErrAlertNoiseDenied
	}
	if req.Scope.TenantID == uuid.Nil || req.Scope.ClusterID <= 0 || strings.TrimSpace(req.Scope.Environment) == "" || !validIntakeText(req.Scope.Environment, 128) ||
		!rbac.ValidNamespace(req.Scope.Namespace) || req.ProjectionID == uuid.Nil || !validNoiseInterval(req.From, req.AsOf) {
		return AlertNoiseResult{}, ErrAlertNoiseInvalid
	}
	req.From, req.AsOf = req.From.UTC(), req.AsOf.UTC()
	grant, err := e.authorize(ctx, p, req)
	if err != nil || ctx.Err() != nil || grant.SubjectID != p.UserID || grant.Version == uuid.Nil || !grant.Synthetic || !grant.Ordinary {
		return AlertNoiseResult{}, ErrAlertNoiseDenied
	}
	snapshot, err := e.load(ctx, req, grant)
	if err != nil || ctx.Err() != nil || snapshot.Scope != req.Scope || snapshot.ProjectionID != req.ProjectionID || snapshot.Version != grant.Version || !snapshot.Synthetic || !snapshot.Ordinary {
		return AlertNoiseResult{}, ErrAlertNoiseDenied
	}
	result, err := evaluateAlertNoise(req, snapshot)
	if err != nil {
		return AlertNoiseResult{}, err
	}
	if current, err := e.authorize(ctx, p, req); err != nil || current != grant || ctx.Err() != nil {
		return AlertNoiseResult{}, ErrAlertNoiseDenied
	}
	return result, nil
}

func validNoiseInterval(from, to time.Time) bool {
	return validIntakeTimestamp(from) && validIntakeTimestamp(to) && to.After(from) && to.Sub(from) <= maxNoiseWindow
}

type noiseWindow struct {
	rule     AlertNoiseWindow
	matchers []compiledMatcher
}

type noiseInhibition struct {
	rule           AlertNoiseInhibition
	source, target []compiledMatcher
}

func noiseMatchers(ms []SilenceMatcher) ([]compiledMatcher, error) {
	for _, m := range ms {
		if !validIntakeText(m.Value, 512) {
			return nil, ErrAlertNoiseInvalid
		}
	}
	out, err := compileMatchers(ms)
	if err != nil {
		return nil, ErrAlertNoiseInvalid
	}
	return out, nil
}

func prepareNoiseRules(scope AlertNoiseScope, s AlertNoiseSnapshot) ([]noiseWindow, []noiseInhibition, error) {
	if len(s.Windows)+len(s.Inhibitions) > maxNoiseRules {
		return nil, nil, ErrAlertNoiseInvalid
	}
	seen := map[uuid.UUID]bool{}
	windows := make([]noiseWindow, 0, len(s.Windows))
	for _, r := range s.Windows {
		if r.Scope != scope {
			return nil, nil, ErrAlertNoiseDenied
		}
		if r.ID == uuid.Nil || seen[r.ID] || (r.Kind != "maintenance" && r.Kind != "silence") || !validNoiseInterval(r.Start, r.End) {
			return nil, nil, ErrAlertNoiseInvalid
		}
		seen[r.ID] = true
		var ms []compiledMatcher
		if len(r.Matchers) != 0 || r.Kind == "silence" {
			var err error
			ms, err = noiseMatchers(r.Matchers)
			if err != nil {
				return nil, nil, err
			}
		}
		windows = append(windows, noiseWindow{rule: r, matchers: ms})
	}
	inhibitions := make([]noiseInhibition, 0, len(s.Inhibitions))
	for _, r := range s.Inhibitions {
		if r.Scope != scope {
			return nil, nil, ErrAlertNoiseDenied
		}
		if r.ID == uuid.Nil || seen[r.ID] || len(r.EqualLabels) < 1 || len(r.EqualLabels) > 16 {
			return nil, nil, ErrAlertNoiseInvalid
		}
		seen[r.ID] = true
		keys := map[string]bool{}
		for _, k := range r.EqualLabels {
			if !silenceLabelRe.MatchString(k) || keys[k] {
				return nil, nil, ErrAlertNoiseInvalid
			}
			keys[k] = true
		}
		source, err := noiseMatchers(r.Source)
		if err != nil {
			return nil, nil, err
		}
		target, err := noiseMatchers(r.Target)
		if err != nil {
			return nil, nil, err
		}
		inhibitions = append(inhibitions, noiseInhibition{rule: r, source: source, target: target})
	}
	slices.SortFunc(windows, func(a, b noiseWindow) int { return strings.Compare(a.rule.ID.String(), b.rule.ID.String()) })
	slices.SortFunc(inhibitions, func(a, b noiseInhibition) int { return strings.Compare(a.rule.ID.String(), b.rule.ID.String()) })
	return windows, inhibitions, nil
}

type noiseSeries struct {
	data   AlertNoiseSeries
	labels map[string]string
}

func prepareNoiseSeries(scope AlertNoiseScope, items []AlertNoiseSeries) ([]noiseSeries, error) {
	if len(items) > maxNoiseAlerts {
		return nil, ErrAlertNoiseInvalid
	}
	out := make([]noiseSeries, 0, len(items))
	seen := map[uuid.UUID]bool{}
	transitions := 0
	for _, a := range items {
		if a.Scope != scope {
			return nil, ErrAlertNoiseDenied
		}
		transitions += len(a.Transitions)
		if a.ID == uuid.Nil || seen[a.ID] || strings.TrimSpace(a.AlertName) == "" || !validIntakeText(a.AlertName, 512) || !validIntakeText(a.Service, 128) || len(a.Labels) > 32 ||
			!noiseStatus(a.Status) || len(a.Transitions) > maxPerAlertNoiseTransitions || transitions > maxNoiseTransitions {
			return nil, ErrAlertNoiseInvalid
		}
		switch a.Severity {
		case "", "critical", "major", "minor", "info":
		default:
			return nil, ErrAlertNoiseInvalid
		}
		seen[a.ID] = true
		labels := make(map[string]string, len(a.Labels)+8)
		for k, v := range a.Labels {
			if !silenceLabelRe.MatchString(k) || !validIntakeText(v, 512) {
				return nil, ErrAlertNoiseInvalid
			}
			labels[k] = v
		}
		// Never let event labels supply scope or override normalized fields.
		labels["env"], labels["cluster_id"], labels["namespace"] = scope.Environment, strconv.FormatInt(scope.ClusterID, 10), scope.Namespace
		labels["alertname"], labels["service"], labels["severity"], labels["status"], labels["kind"] = a.AlertName, a.Service, a.Severity, a.Status, "alert"
		delete(labels, "tenant_id")
		delete(labels, "cluster")
		out = append(out, noiseSeries{data: a, labels: labels})
	}
	slices.SortFunc(out, func(a, b noiseSeries) int { return strings.Compare(a.data.ID.String(), b.data.ID.String()) })
	return out, nil
}

func noiseStatus(s string) bool { return s == "firing" || s == "resolved" }

func noiseEqualLabels(source, target map[string]string, keys []string) bool {
	for _, k := range keys {
		if source[k] == "" || source[k] != target[k] {
			return false
		}
	}
	return true
}
