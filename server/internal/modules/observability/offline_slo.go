package observability

import (
	"errors"
	"slices"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const (
	offlineSLIStep           = 5 * time.Minute
	offlineSLOObjectiveScale = 1_000_000
	maxOfflineSLIBucketTotal = 100_000_000
)

var errOfflineSLO = errors.New("invalid or unavailable synthetic SLO definition or scope")

// OfflineSLOScope is the exact scope of one already-authorized synthetic SLI.
type OfflineSLOScope struct {
	Tenant, SourceID, Environment, Namespace, Service string
	ClusterID                                         int64
}

// OfflineSLITemplate identifies prebucketed eligible/good counts. For latency,
// good means requests at or below the declared inclusive histogram boundary.
type OfflineSLITemplate struct {
	Kind, ID         string
	LatencyThreshold time.Duration
}

type OfflineSLODefinition struct {
	Scope         OfflineSLOScope
	Template      OfflineSLITemplate
	ObjectivePPM  int
	MinimumEvents uint64
}

// OfflineSLIBucket describes the five-minute interval starting at Start.
// Counts are deltas, not cumulative counters. An absent interval is not zero.
type OfflineSLIBucket struct {
	Scope       OfflineSLOScope
	Template    OfflineSLITemplate
	Start       time.Time
	Good, Total uint64
}

type OfflineSLIWindow struct {
	Start, End time.Time
	State      string
	BurnRate   *float64
}

type OfflineSLOBurnRule struct {
	Severity        string
	Short, Long     time.Duration
	ThresholdTenths uint64
}

type OfflineSLOBurnEvaluation struct {
	Rule        OfflineSLOBurnRule
	Short, Long OfflineSLIWindow
	State       string
}

// OfflineSLOEvaluation is a read-only snapshot with no network or rule runner.
type OfflineSLOEvaluation struct {
	definition OfflineSLODefinition
	asOf       time.Time
	buckets    map[time.Time]offlineSLOCounts
}

type offlineSLOCounts struct{ good, total uint64 }

// PrepareOfflineSLO intersects the metric partition with a separately trusted
// service grant. Fixture tags alone never select or authorize a service.
func PrepareOfflineSLO(access OfflineMetricAccess, serviceGrant OfflineSLOScope, d OfflineSLODefinition, asOf time.Time, fixtures []OfflineSLIBucket) (OfflineSLOEvaluation, error) {
	s := d.Scope
	if s != serviceGrant || s.Tenant != access.Tenant || !offlineLabelValue(s.Tenant) || !offlineLabelValue(s.SourceID) ||
		!offlineLabelValue(s.Environment) || !offlineLabelValue(s.Service) || s.ClusterID <= 0 ||
		(s.Namespace != "" && !rbac.ValidNamespace(s.Namespace)) || len(access.Bindings) > 4096 ||
		!validOfflineSLITemplate(d.Template) || d.ObjectivePPM <= 0 || d.ObjectivePPM >= offlineSLOObjectiveScale || d.MinimumEvents == 0 ||
		!offlineSLIBoundary(asOf) {
		return OfflineSLOEvaluation{}, errOfflineSLO
	}
	var bound OfflineMetricBinding
	for _, b := range access.Bindings {
		if b.SourceID != s.SourceID || b.Environment != s.Environment || b.ClusterID != s.ClusterID {
			continue
		}
		if bound.SourceID != "" || !validOfflineBinding(b) ||
			(!b.ClusterWide && (s.Namespace == "" || !slices.Contains(b.Namespaces, s.Namespace))) {
			return OfflineSLOEvaluation{}, errOfflineSLO
		}
		bound = b
	}
	if bound.SourceID == "" {
		return OfflineSLOEvaluation{}, errOfflineSLO
	}
	for _, b := range access.Bindings {
		if b.SourceID == bound.SourceID && (b.ClusterID != bound.ClusterID || b.Environment != bound.Environment) &&
			(!validOfflineBinding(b) || b.Backend != bound.Backend || b.TenantValue != bound.TenantValue ||
				(b.EnvironmentValue == bound.EnvironmentValue && b.ClusterValue == bound.ClusterValue)) {
			return OfflineSLOEvaluation{}, errOfflineSLO
		}
	}
	asOf = asOf.UTC()
	oldest := asOf.Add(-93 * 24 * time.Hour)
	buckets := make(map[time.Time]offlineSLOCounts)
	for _, item := range fixtures {
		if item.Scope != s || item.Template != d.Template || item.Start.Before(oldest) || !item.Start.Before(asOf) {
			continue
		}
		start := item.Start.UTC()
		if _, exists := buckets[start]; exists || !offlineSLIBoundary(start) || item.Good > item.Total || item.Total > maxOfflineSLIBucketTotal {
			return OfflineSLOEvaluation{}, errOfflineSLO
		}
		buckets[start] = offlineSLOCounts{item.Good, item.Total}
	}
	return OfflineSLOEvaluation{definition: d, asOf: asOf, buckets: buckets}, nil
}

func validOfflineSLITemplate(t OfflineSLITemplate) bool {
	if !offlineLabelValue(t.ID) {
		return false
	}
	switch t.Kind {
	case "availability", "ratio":
		return t.LatencyThreshold == 0
	case "latency":
		return t.LatencyThreshold > 0
	default:
		return false
	}
}

func offlineSLIBoundary(t time.Time) bool {
	return !t.IsZero() && t.Nanosecond() == 0 && t.Unix()%int64(offlineSLIStep/time.Second) == 0
}

func (e OfflineSLOEvaluation) window(start time.Time) (OfflineSLIWindow, offlineSLOCounts) {
	start = start.UTC()
	w := OfflineSLIWindow{Start: start, End: e.asOf, State: "insufficient"}
	var counts offlineSLOCounts
	if !offlineSLIBoundary(start) || !start.Before(e.asOf) {
		return w, counts
	}
	for t := start; t.Before(e.asOf); t = t.Add(offlineSLIStep) {
		bucket, ok := e.buckets[t]
		if !ok {
			w.State = "missing"
			return w, offlineSLOCounts{}
		}
		counts.good += bucket.good
		counts.total += bucket.total
	}
	if counts.total == 0 {
		w.State = "no_traffic"
		return w, counts
	}
	if counts.total < e.definition.MinimumEvents {
		return w, counts
	}
	rate := float64(counts.total-counts.good) / float64(counts.total) * offlineSLOObjectiveScale / float64(offlineSLOObjectiveScale-e.definition.ObjectivePPM)
	w.State, w.BurnRate = "known", &rate
	return w, counts
}

// BurnRules keeps the 30-day reference profile explicit. Other budget periods
// do not implicitly rescale these thresholds or turn them into alert policy.
func (e OfflineSLOEvaluation) BurnRules() []OfflineSLOBurnEvaluation {
	if e.asOf.IsZero() {
		return nil
	}
	rules := [...]OfflineSLOBurnRule{
		{"page", 5 * time.Minute, time.Hour, 144}, {"page", 30 * time.Minute, 6 * time.Hour, 60},
		{"ticket", 2 * time.Hour, 24 * time.Hour, 30}, {"ticket", 6 * time.Hour, 72 * time.Hour, 10},
	}
	out := make([]OfflineSLOBurnEvaluation, 0, len(rules))
	for _, rule := range rules {
		short, sc := e.window(e.asOf.Add(-rule.Short))
		long, lc := e.window(e.asOf.Add(-rule.Long))
		state := "unknown"
		if short.BurnRate != nil && long.BurnRate != nil {
			state = "clear"
			allowed := uint64(offlineSLOObjectiveScale - e.definition.ObjectivePPM)
			above := func(c offlineSLOCounts) bool {
				// Compare before rounding the displayed rate. The bucket cap and
				// fixed rule windows bound both products to uint64.
				return (c.total-c.good)*10*offlineSLOObjectiveScale > rule.ThresholdTenths*allowed*c.total
			}
			if above(sc) && above(lc) {
				state = "breached"
			}
		}
		out = append(out, OfflineSLOBurnEvaluation{rule, short, long, state})
	}
	return out
}
