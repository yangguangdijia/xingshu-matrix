package observability

import (
	"errors"
	"slices"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const maxOfflineReportRows = 32768

const (
	OfflineReportStability = "stability"
	OfflineReportSLO       = "slo"
)

var errOfflineReport = errors.New("invalid or unavailable synthetic report input")

// OfflineReportScope is an exact reporting partition, not a wildcard. Space
// and business-system membership must be resolved before creating summaries.
type OfflineReportScope struct {
	Tenant         string `json:"tenant"`
	Environment    string `json:"environment"`
	Namespace      string `json:"namespace"`
	BusinessSystem string `json:"business_system"`
	SpaceID        int64  `json:"space_id"`
	ClusterID      int64  `json:"cluster_id"`
}

type OfflineReportWindow struct {
	Scope OfflineReportScope `json:"scope"`
	// The half-open window uses UTC-aligned boundaries compatible with SLO buckets.
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// OfflineReportGrant comes from trusted authorization, not fixture metadata or
// a filter supplied by the report reader. Kinds are independently granted.
type OfflineReportGrant struct {
	Scope       OfflineReportScope
	Kinds       []string
	AllowExport bool
}

// OfflineReportCoverage is trusted source completeness for an exact window and
// kind. An absent declaration is not evidence of an empty data set.
type OfflineReportCoverage struct {
	Window   OfflineReportWindow
	Kind     string
	Complete bool
}

type OfflineReportKey struct {
	Scope OfflineReportScope
	ID    string
	At    time.Time
}

type OfflineIncidentSummary struct {
	Key                                              OfflineReportKey // At is declaration time
	Severity                                         string
	Detected, Acknowledged, Recovered, ImpactStarted *time.Time
}

// The caller must attach an evaluation only after resolving its service into
// the space and business system; SLO scope alone cannot prove that membership.
type OfflineSLOReportInput struct {
	Scope      OfflineReportScope
	Evaluation OfflineSLOEvaluation
}

type OfflineReportInput struct {
	Coverage    []OfflineReportCoverage
	Incidents   []OfflineIncidentSummary
	SLOs        []OfflineSLOReportInput
	Alerts      []OfflineAlertSummary
	Changes     []OfflineChangeSummary
	Oncall      []OfflineOncallSummary
	Inspections []OfflineInspectionSummary
}

type OfflineReportMeasure struct {
	Samples      int      `json:"samples"`
	TotalSeconds *int64   `json:"total_seconds"`
	MeanSeconds  *float64 `json:"mean_seconds"`
}

type OfflineStabilityDataset struct {
	State               string               `json:"state"`
	KnownIncidents      int                  `json:"known_incidents"`
	KnownP1P2           int                  `json:"known_p1_p2"`
	DetectionToAck      OfflineReportMeasure `json:"detection_to_ack"`
	DetectionToRecovery OfflineReportMeasure `json:"detection_to_recovery"`
	CompletedImpact     OfflineReportMeasure `json:"completed_impact"`
}

type OfflineSLODataset struct {
	State           string `json:"state"`
	KnownObjectives int    `json:"known_objectives"`
	Met             int    `json:"met"`
	Missed          int    `json:"missed"`
	MissingBuckets  int    `json:"missing_buckets"`
	NoTraffic       int    `json:"no_traffic"`
	Insufficient    int    `json:"insufficient_events"`
}

type OfflineReportDataset struct {
	Window        OfflineReportWindow       `json:"window"`
	SyntheticOnly bool                      `json:"synthetic_only"`
	Stability     *OfflineStabilityDataset  `json:"stability,omitempty"`
	SLO           *OfflineSLODataset        `json:"slo,omitempty"`
	Alerts        *OfflineAlertDataset      `json:"alerts,omitempty"`
	Changes       *OfflineChangeDataset     `json:"changes,omitempty"`
	Oncall        *OfflineOncallDataset     `json:"oncall,omitempty"`
	Inspection    *OfflineInspectionDataset `json:"inspection,omitempty"`
}

// BuildOfflineReportDataset filters on trusted scope and kind before counting,
// checking duplicate keys, or validating any summary payload.
func BuildOfflineReportDataset(grant OfflineReportGrant, window OfflineReportWindow, input OfflineReportInput) (OfflineReportDataset, error) {
	allowed, err := offlineReportKinds(grant, window)
	if err != nil {
		return OfflineReportDataset{}, err
	}
	window.Start, window.End = window.Start.UTC(), window.End.UTC()
	coverage := make(map[string]bool)
	for _, c := range input.Coverage {
		if !allowed[c.Kind] || c.Window.Scope != window.Scope || !c.Window.Start.Equal(window.Start) || !c.Window.End.Equal(window.End) {
			continue
		}
		if _, duplicate := coverage[c.Kind]; duplicate {
			return OfflineReportDataset{}, errOfflineReport
		}
		coverage[c.Kind] = c.Complete
	}
	out := OfflineReportDataset{Window: window, SyntheticOnly: true}
	if allowed[OfflineReportStability] {
		out.Stability, err = buildOfflineStability(window, coverage[OfflineReportStability], input.Incidents)
		if err != nil {
			return OfflineReportDataset{}, err
		}
	}
	if allowed[OfflineReportSLO] {
		out.SLO, err = buildOfflineSLODataset(window, coverage[OfflineReportSLO], input.SLOs)
		if err != nil {
			return OfflineReportDataset{}, err
		}
	}
	if allowed[OfflineReportAlerts] {
		out.Alerts, err = buildOfflineAlertDataset(window, coverage[OfflineReportAlerts], input.Alerts)
		if err != nil {
			return OfflineReportDataset{}, err
		}
	}
	if allowed[OfflineReportChanges] {
		out.Changes, err = buildOfflineChangeDataset(window, coverage[OfflineReportChanges], input.Changes)
		if err != nil {
			return OfflineReportDataset{}, err
		}
	}
	if allowed[OfflineReportOncall] {
		out.Oncall, err = buildOfflineOncallDataset(window, coverage[OfflineReportOncall], input.Oncall)
		if err != nil {
			return OfflineReportDataset{}, err
		}
	}
	if allowed[OfflineReportInspection] {
		out.Inspection, err = buildOfflineInspectionDataset(window, coverage[OfflineReportInspection], input.Inspections)
		if err != nil {
			return OfflineReportDataset{}, err
		}
	}
	return out, nil
}

func offlineReportKinds(grant OfflineReportGrant, window OfflineReportWindow) (map[string]bool, error) {
	s := window.Scope
	if grant.Scope != s || s.SpaceID <= 0 || s.ClusterID <= 0 || !offlineLabelValue(s.Tenant) || !offlineLabelValue(s.Environment) ||
		!rbac.ValidNamespace(s.Namespace) || !offlineLabelValue(s.BusinessSystem) || len(grant.Kinds) == 0 || len(grant.Kinds) > 8 ||
		!validOfflineReportTime(window.Start) || !validOfflineReportTime(window.End) || !offlineSLIBoundary(window.Start) || !offlineSLIBoundary(window.End) ||
		!window.End.After(window.Start) || window.End.Sub(window.Start) > 31*24*time.Hour {
		return nil, errOfflineReport
	}
	allowed := make(map[string]bool)
	for _, kind := range grant.Kinds {
		if allowed[kind] || !supportedOfflineReportKind(kind) {
			return nil, errOfflineReport
		}
		allowed[kind] = true
	}
	return allowed, nil
}

func validOfflineReportTime(t time.Time) bool {
	return !t.IsZero() && t.UTC().Year() >= 1971 && t.UTC().Year() <= 9999
}

func offlineReportRowVisible(k OfflineReportKey, w OfflineReportWindow) bool {
	return k.Scope == w.Scope && !k.At.Before(w.Start) && k.At.Before(w.End)
}

func recordOfflineReportKey(seen map[string]bool, k OfflineReportKey) error {
	if !offlineLabelValue(k.ID) || seen[k.ID] || len(seen) >= maxOfflineReportRows {
		return errOfflineReport
	}
	seen[k.ID] = true
	return nil
}

func offlineReportState(complete bool, known int) string {
	switch {
	case !complete && known == 0:
		return "missing"
	case !complete:
		return "partial"
	case known == 0:
		return "empty"
	default:
		return "complete"
	}
}

func buildOfflineStability(w OfflineReportWindow, complete bool, rows []OfflineIncidentSummary) (*OfflineStabilityDataset, error) {
	out := &OfflineStabilityDataset{}
	seen := make(map[string]bool)
	var mtta, mttr, impact offlineReportDuration
	for _, i := range rows {
		if !offlineReportRowVisible(i.Key, w) {
			continue
		}
		if recordOfflineReportKey(seen, i.Key) != nil || !slices.Contains([]string{"P1", "P2", "P3", "P4"}, i.Severity) ||
			!offlineReportOrdered(i.Detected, i.Acknowledged) || !offlineReportOrdered(i.Detected, i.Recovered) || !offlineReportOrdered(i.ImpactStarted, i.Recovered) {
			return nil, errOfflineReport
		}
		out.KnownIncidents++
		if i.Severity == "P1" || i.Severity == "P2" {
			out.KnownP1P2++
		}
		mtta.add(i.Detected, i.Acknowledged, w.End)
		mttr.add(i.Detected, i.Recovered, w.End)
		impact.add(i.ImpactStarted, i.Recovered, w.End)
	}
	out.State = offlineReportState(complete, out.KnownIncidents)
	out.DetectionToAck, out.DetectionToRecovery, out.CompletedImpact = mtta.measure(), mttr.measure(), impact.measure()
	return out, nil
}

func offlineReportOrdered(start, end *time.Time) bool {
	return (start == nil || validOfflineReportTime(*start)) && (end == nil || validOfflineReportTime(*end)) && (start == nil || end == nil || !end.Before(*start))
}

type offlineReportDuration struct {
	samples int
	seconds int64
}

func (v *offlineReportDuration) add(start, end *time.Time, cutoff time.Time) {
	if start != nil && end != nil && end.Before(cutoff) {
		v.samples++
		v.seconds += end.Unix() - start.Unix()
	}
}

func (v offlineReportDuration) measure() OfflineReportMeasure {
	if v.samples == 0 {
		return OfflineReportMeasure{}
	}
	mean := float64(v.seconds) / float64(v.samples)
	return OfflineReportMeasure{Samples: v.samples, TotalSeconds: &v.seconds, MeanSeconds: &mean}
}

func buildOfflineSLODataset(w OfflineReportWindow, complete bool, rows []OfflineSLOReportInput) (*OfflineSLODataset, error) {
	out := &OfflineSLODataset{}
	type objectiveKey struct {
		scope    OfflineSLOScope
		template OfflineSLITemplate
	}
	seen := make(map[objectiveKey]bool)
	for _, row := range rows {
		if row.Scope != w.Scope {
			continue
		}
		e := row.Evaluation
		s := e.definition.Scope
		if s.Tenant != w.Scope.Tenant || s.Environment != w.Scope.Environment || s.ClusterID != w.Scope.ClusterID || s.Namespace != w.Scope.Namespace {
			continue
		}
		if !e.asOf.Equal(w.End) {
			return nil, errOfflineReport
		}
		key := objectiveKey{s, e.definition.Template}
		if seen[key] || len(seen) >= 1024 {
			return nil, errOfflineReport
		}
		seen[key] = true
		window, counts := e.window(w.Start)
		switch window.State {
		case "known":
			out.KnownObjectives++
			if counts.good*offlineSLOObjectiveScale >= counts.total*uint64(e.definition.ObjectivePPM) {
				out.Met++
			} else {
				out.Missed++
			}
		case "missing":
			out.MissingBuckets++
		case "no_traffic":
			out.NoTraffic++
		default:
			out.Insufficient++
		}
	}
	out.State = offlineReportState(complete, len(seen))
	if out.State == "complete" && out.KnownObjectives != len(seen) {
		out.State = "partial"
	}
	return out, nil
}
