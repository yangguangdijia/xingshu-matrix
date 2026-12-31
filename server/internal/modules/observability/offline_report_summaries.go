package observability

import (
	"encoding/json"
	"slices"
	"time"
)

const (
	OfflineReportAlerts     = "alerts"
	OfflineReportChanges    = "changes"
	OfflineReportOncall     = "oncall"
	OfflineReportInspection = "inspection"
)

type OfflineAlertSummary struct {
	Key      OfflineReportKey // At is the first firing time of one logical alert
	Severity string
	Resolved *time.Time
	Noise    *bool // only if an explicit authorized quality decision exists
}

type OfflineChangeSummary struct {
	Key       OfflineReportKey // At is registration time
	Outcome   string           // completed, failed, pending, unknown, or not_executed, as of the report end
	Emergency *bool
}

type OfflineOncallSummary struct {
	Key     OfflineReportKey // At is the start of a slot already clipped to the report window
	End     time.Time
	Covered bool
}

// OfflineInspectionSummary is the minimum projection of an existing authorized
// report or synthetic findings snapshot. No private report evidence is copied.
type OfflineInspectionSummary struct {
	Key      OfflineReportKey // At is the capture time
	Complete bool
}

type OfflineAlertDataset struct {
	State          string   `json:"state"`
	KnownAlerts    int      `json:"known_alerts"`
	KnownCritical  int      `json:"known_critical"`
	KnownResolved  int      `json:"known_resolved"`
	NoiseDecisions int      `json:"noise_decisions"`
	KnownNoise     int      `json:"known_noise"`
	NoiseFraction  *float64 `json:"noise_fraction_among_decisions"`
}

type OfflineChangeDataset struct {
	State             string   `json:"state"`
	KnownChanges      int      `json:"known_changes"`
	Succeeded         int      `json:"succeeded"`
	Failed            int      `json:"failed"`
	Pending           int      `json:"pending"`
	UnknownOutcome    int      `json:"unknown_outcome"`
	NotExecuted       int      `json:"not_executed"`
	EmergencyKnown    int      `json:"emergency_known"`
	Emergency         int      `json:"emergency"`
	SuccessFraction   *float64 `json:"success_fraction_among_decided_executions"`
	EmergencyFraction *float64 `json:"emergency_fraction_among_known"`
}

type OfflineOncallDataset struct {
	State                     string   `json:"state"`
	KnownSlots                int      `json:"known_slots"`
	CoveredSlotSeconds        int64    `json:"covered_slot_seconds"`
	UncoveredSlotSeconds      int64    `json:"uncovered_slot_seconds"`
	KnownSlotCoverageFraction *float64 `json:"known_slot_coverage_fraction"`
}

type OfflineInspectionDataset struct {
	State               string `json:"state"`
	KnownSnapshots      int    `json:"known_snapshots"`
	CompleteSnapshots   int    `json:"complete_snapshots"`
	IncompleteSnapshots int    `json:"incomplete_snapshots"`
}

// ExportOfflineReportDataset rebuilds the exact projection from a fresh trusted
// grant. It cannot serialize a previous caller's projection or raw records.
// The returned JSON is in memory only and has a fixed set of aggregate fields.
func ExportOfflineReportDataset(grant OfflineReportGrant, window OfflineReportWindow, input OfflineReportInput) ([]byte, error) {
	if !grant.AllowExport {
		return nil, errOfflineReport
	}
	dataset, err := BuildOfflineReportDataset(grant, window, input)
	if err != nil {
		return nil, err
	}
	return json.Marshal(dataset)
}

func offlineSummaryFraction(known, total int64) *float64 {
	if total == 0 {
		return nil
	}
	fraction := float64(known) / float64(total)
	return &fraction
}

func buildOfflineAlertDataset(w OfflineReportWindow, complete bool, rows []OfflineAlertSummary) (*OfflineAlertDataset, error) {
	out := &OfflineAlertDataset{}
	seen := make(map[string]bool)
	for _, row := range rows {
		if !offlineReportRowVisible(row.Key, w) {
			continue
		}
		if recordOfflineReportKey(seen, row.Key) != nil || !offlineLabelValue(row.Severity) || !offlineReportOrdered(&row.Key.At, row.Resolved) {
			return nil, errOfflineReport
		}
		out.KnownAlerts++
		if row.Severity == "critical" {
			out.KnownCritical++
		}
		if row.Resolved != nil && row.Resolved.Before(w.End) {
			out.KnownResolved++
		}
		if row.Noise != nil {
			out.NoiseDecisions++
			if *row.Noise {
				out.KnownNoise++
			}
		}
	}
	out.State = offlineReportState(complete, out.KnownAlerts)
	out.NoiseFraction = offlineSummaryFraction(int64(out.KnownNoise), int64(out.NoiseDecisions))
	return out, nil
}

func buildOfflineChangeDataset(w OfflineReportWindow, complete bool, rows []OfflineChangeSummary) (*OfflineChangeDataset, error) {
	out := &OfflineChangeDataset{}
	seen := make(map[string]bool)
	for _, row := range rows {
		if !offlineReportRowVisible(row.Key, w) {
			continue
		}
		if recordOfflineReportKey(seen, row.Key) != nil {
			return nil, errOfflineReport
		}
		switch row.Outcome {
		case "completed":
			out.Succeeded++
		case "failed":
			out.Failed++
		case "pending":
			out.Pending++
		case "unknown":
			out.UnknownOutcome++
		case "not_executed":
			out.NotExecuted++
		default:
			return nil, errOfflineReport
		}
		out.KnownChanges++
		if row.Emergency != nil {
			out.EmergencyKnown++
			if *row.Emergency {
				out.Emergency++
			}
		}
	}
	out.State = offlineReportState(complete, out.KnownChanges)
	out.SuccessFraction = offlineSummaryFraction(int64(out.Succeeded), int64(out.Succeeded+out.Failed))
	out.EmergencyFraction = offlineSummaryFraction(int64(out.Emergency), int64(out.EmergencyKnown))
	return out, nil
}

func buildOfflineOncallDataset(w OfflineReportWindow, complete bool, rows []OfflineOncallSummary) (*OfflineOncallDataset, error) {
	out := &OfflineOncallDataset{}
	seen := make(map[string]bool)
	for _, row := range rows {
		if !offlineReportRowVisible(row.Key, w) {
			continue
		}
		if recordOfflineReportKey(seen, row.Key) != nil || !row.End.After(row.Key.At) || row.End.After(w.End) || row.End.Nanosecond() != 0 || row.Key.At.Nanosecond() != 0 {
			return nil, errOfflineReport
		}
		out.KnownSlots++
		seconds := row.End.Unix() - row.Key.At.Unix()
		if row.Covered {
			out.CoveredSlotSeconds += seconds
		} else {
			out.UncoveredSlotSeconds += seconds
		}
	}
	// Simultaneous layers are additive slot time, not wall-clock coverage.
	out.State = offlineReportState(complete, out.KnownSlots)
	out.KnownSlotCoverageFraction = offlineSummaryFraction(out.CoveredSlotSeconds, out.CoveredSlotSeconds+out.UncoveredSlotSeconds)
	return out, nil
}

func buildOfflineInspectionDataset(w OfflineReportWindow, complete bool, rows []OfflineInspectionSummary) (*OfflineInspectionDataset, error) {
	out := &OfflineInspectionDataset{}
	seen := make(map[string]bool)
	for _, row := range rows {
		if !offlineReportRowVisible(row.Key, w) {
			continue
		}
		if recordOfflineReportKey(seen, row.Key) != nil {
			return nil, errOfflineReport
		}
		out.KnownSnapshots++
		if row.Complete {
			out.CompleteSnapshots++
		} else {
			out.IncompleteSnapshots++
		}
	}
	out.State = offlineReportState(complete, out.KnownSnapshots)
	if out.State == "complete" && out.IncompleteSnapshots != 0 {
		out.State = "partial"
	}
	return out, nil
}

func supportedOfflineReportKind(kind string) bool {
	return slices.Contains([]string{OfflineReportStability, OfflineReportSLO, OfflineReportAlerts, OfflineReportChanges, OfflineReportOncall, OfflineReportInspection}, kind)
}
