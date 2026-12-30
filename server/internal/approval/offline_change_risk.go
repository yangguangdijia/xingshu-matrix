package approval

import (
	"errors"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

// OfflineRiskFacts are separately resolved, visible synthetic evidence for one
// entry. Nil counters or indicators mean unknown, never inferred from other scopes.
type OfflineRiskFacts struct {
	EnvironmentClass                  string // production, staging, other
	BusinessTier                      string // core, important, general, or empty when unknown
	Impact                            string // cluster, broad, narrow, or empty when unknown
	ChangeClass                       string // ddl, network, cluster_apply, config, canary, other
	HistoricalFailed, HistoricalTotal int
	ActiveSevereIncident              *bool
	ErrorBudgetRemainingBP            *int
	PeakWindow                        *bool
	RecentPeerChanges                 *int
	HasRollback, HasVerification      bool
}

type OfflineRiskFactor struct {
	Name, Evidence string
	Value, Points  int
}

type OfflineChangeRisk struct {
	RuleVersion string
	Score       int
	Level       string
	Factors     []OfflineRiskFactor
	Unknown     []string
}

// Risk explains a score only. It cannot approve a change, alter a freeze,
// or substitute for an authorization or the offline production gate.
func (l *OfflineChangeLedger) Risk(p *rbac.Principal, id string, f OfflineRiskFacts) (OfflineChangeRisk, error) {
	l.mu.RLock()
	record := l.entries[id]
	visible := record != nil && calendarCan(p, calendarScope(record.entry.Intent), "cluster:read")
	l.mu.RUnlock()
	if !visible {
		return OfflineChangeRisk{}, errLedgerUnavailable
	}
	return scoreOfflineChange(f)
}

func scoreOfflineChange(f OfflineRiskFacts) (OfflineChangeRisk, error) {
	if f.HistoricalFailed < 0 || f.HistoricalTotal < f.HistoricalFailed || f.HistoricalTotal > 10000 {
		return OfflineChangeRisk{}, errors.New("invalid offline change risk history")
	}
	result := OfflineChangeRisk{RuleVersion: "offline-v1", Factors: []OfflineRiskFactor{}, Unknown: []string{}}
	raw := 0
	add := func(name, evidence string, value, points int) {
		raw += points
		result.Factors = append(result.Factors, OfflineRiskFactor{name, evidence, value, points})
	}
	unknown := func(name string) { result.Unknown = append(result.Unknown, name) }
	switch f.EnvironmentClass {
	case "production":
		add("environment", "production", 1, 25)
	case "staging":
		add("environment", "staging", 1, 10)
	case "other":
		add("environment", "other", 1, 0)
	default:
		return OfflineChangeRisk{}, errors.New("invalid offline change environment class")
	}
	switch f.BusinessTier {
	case "core":
		add("business_tier", "core", 1, 20)
	case "important":
		add("business_tier", "important", 1, 10)
	case "general":
		add("business_tier", "general", 1, 0)
	case "":
		unknown("business_tier")
	default:
		return OfflineChangeRisk{}, errors.New("invalid offline change business tier")
	}
	switch f.Impact {
	case "cluster":
		add("impact", "cluster", 1, 20)
	case "broad":
		add("impact", "broad", 1, 10)
	case "narrow":
		add("impact", "narrow", 1, 0)
	case "":
		unknown("impact")
	default:
		return OfflineChangeRisk{}, errors.New("invalid offline change impact class")
	}
	switch f.ChangeClass {
	case "ddl", "network", "cluster_apply":
		add("change_class", f.ChangeClass, 1, 15)
	case "config":
		add("change_class", "config", 1, 8)
	case "canary":
		add("change_class", "canary", 1, -10)
	case "other":
		add("change_class", "other", 1, 0)
	default:
		return OfflineChangeRisk{}, errors.New("invalid offline change class")
	}
	if f.HistoricalTotal == 0 {
		unknown("historical_failure_rate")
	} else {
		add("historical_failure_rate", "fixture_history_basis_points", 10000*f.HistoricalFailed/f.HistoricalTotal, 30*f.HistoricalFailed/f.HistoricalTotal)
	}
	flag := func(name, evidence string, v *bool, weight int) {
		if v == nil {
			unknown(name)
			return
		}
		if *v {
			add(name, evidence, 1, weight)
		} else {
			add(name, evidence, 0, 0)
		}
	}
	flag("active_severe_incident", "fixture_incident", f.ActiveSevereIncident, 15)
	flag("peak_window", "fixture_business_peak", f.PeakWindow, 5)
	if v := f.ErrorBudgetRemainingBP; v == nil {
		unknown("error_budget")
	} else if *v < 0 || *v > 10000 {
		return OfflineChangeRisk{}, errors.New("invalid error budget basis points")
	} else {
		points := 0
		if *v < 2500 {
			points = 10
		}
		add("error_budget", "fixture_remaining_basis_points", *v, points)
	}
	if v := f.RecentPeerChanges; v == nil {
		unknown("peer_changes")
	} else if *v < 0 || *v > 10000 {
		return OfflineChangeRisk{}, errors.New("invalid recent change count")
	} else {
		points := 0
		if *v >= 3 {
			points = 5
		}
		add("peer_changes", "fixture_visible_24h_changes", *v, points)
	}
	flag("missing_rollback", "plan_completeness", boolValue(!f.HasRollback), 10)
	flag("missing_verification", "plan_completeness", boolValue(!f.HasVerification), 10)
	result.Score = max(0, min(100, raw))
	switch {
	case result.Score >= 75:
		result.Level = "critical"
	case result.Score >= 50:
		result.Level = "high"
	case result.Score >= 25:
		result.Level = "medium"
	default:
		result.Level = "low"
	}
	return result, nil
}

func boolValue(v bool) *bool { return &v }
