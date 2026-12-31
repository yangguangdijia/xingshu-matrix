package observability

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"time"
)

// OfflineCostControl is an independently declared total for the exact same
// scope, dates, currency and source. Nil AmountMicros means no known control.
type OfflineCostControl struct {
	Period       OfflineCostPeriod
	AmountMicros *uint64
}

type OfflineTeamBudget struct {
	Scope              OfflineCapacityScope
	FirstDay, LastDay  time.Time
	Currency, Team     string
	LimitMicros        *uint64
	WarningBasisPoints uint64 // 1..10000, ignored when the limit is unknown
}

type OfflineCostReconciliation struct {
	Status                     string  `json:"status"`
	KnownEntryMicros           uint64  `json:"known_entry_micros"`
	KnownAssignedMicros        uint64  `json:"known_assigned_micros"`
	KnownRetainedSharedMicros  uint64  `json:"known_retained_shared_micros"`
	KnownRetainedIdleMicros    uint64  `json:"known_retained_idle_micros"`
	KnownUnassignedMicros      uint64  `json:"known_unassigned_micros"`
	InternalDeltaMicros        int64   `json:"internal_delta_micros"`
	SharedPoolDeltaMicros      int64   `json:"shared_pool_delta_micros"`
	IdlePoolDeltaMicros        int64   `json:"idle_pool_delta_micros"`
	ControlAmountMicros        *uint64 `json:"control_amount_micros"`
	KnownMinusControlMicros    *int64  `json:"known_minus_control_micros"`
	CompleteMinusControlMicros *int64  `json:"complete_minus_control_micros"`
	UnknownEntries             int     `json:"unknown_entries"`
}

type OfflineTeamBudgetCheck struct {
	Team                string  `json:"team"`
	Status              string  `json:"status"`
	LimitMicros         *uint64 `json:"limit_micros"`
	WarningAtMicros     *uint64 `json:"warning_at_micros"`
	KnownSpendMicros    uint64  `json:"known_spend_micros"`
	CompleteSpendMicros *uint64 `json:"complete_spend_micros"`
}

type OfflineCostBudgetReport struct {
	Period         OfflineCostPeriod         `json:"period"`
	SyntheticOnly  bool                      `json:"synthetic_only"`
	Estimate       bool                      `json:"estimate"`
	AdvisoryOnly   bool                      `json:"advisory_only"`
	Reconciliation OfflineCostReconciliation `json:"reconciliation"`
	Budgets        []OfflineTeamBudgetCheck  `json:"budgets"`
}

// EvaluateOfflineCapacityBudgets requires a whole-scope finance grant, even if
// a single team has a budget: independent totals and shared weights can expose
// information about other teams. It returns no entry-level details or actions.
func EvaluateOfflineCapacityBudgets(access OfflineCostAccess, period OfflineCostPeriod, policy OfflineCostPolicy, entries []OfflineCostEntry, weights []OfflineCostTeamWeight, control *OfflineCostControl, budgets []OfflineTeamBudget) (OfflineCostBudgetReport, error) {
	costs, err := CalculateOfflineCapacityCosts(access, period, policy, entries, weights)
	if err != nil {
		return OfflineCostBudgetReport{}, err
	}
	if control != nil && (!sameOfflineCostWindow(control.Period, costs.Period) || control.Period.Source != costs.Period.Source || (control.AmountMicros != nil && *control.AmountMicros > math.MaxInt64)) {
		return OfflineCostBudgetReport{}, errors.New("offline cost control does not match report or exceeds integer range")
	}
	teamByName := make(map[string]OfflineCostTeam, len(costs.Teams))
	for _, team := range costs.Teams {
		teamByName[team.Team] = team
	}
	out := OfflineCostBudgetReport{Period: costs.Period, SyntheticOnly: true, Estimate: costs.Estimate, AdvisoryOnly: true,
		Reconciliation: reconcileOfflineCosts(costs, control), Budgets: []OfflineTeamBudgetCheck{}}
	seen := make(map[string]bool)
	for _, b := range budgets {
		budgetWindow := OfflineCostPeriod{Scope: b.Scope, FirstDay: b.FirstDay, LastDay: b.LastDay, Currency: b.Currency}
		if !sameOfflineCostWindow(budgetWindow, costs.Period) {
			continue
		}
		if !offlineLabelValue(b.Team) || seen[b.Team] || len(seen) >= maxOfflineCostEntries || (b.LimitMicros != nil && (b.WarningBasisPoints == 0 || b.WarningBasisPoints > 10000)) {
			return OfflineCostBudgetReport{}, errors.New("invalid, duplicate or excessive offline team budgets")
		}
		seen[b.Team] = true
		out.Budgets = append(out.Budgets, offlineTeamBudgetCheck(b, teamByName[b.Team], costs, out.Reconciliation.Status))
	}
	slices.SortFunc(out.Budgets, func(a, b OfflineTeamBudgetCheck) int { return cmp.Compare(a.Team, b.Team) })
	return out, nil
}

func sameOfflineCostWindow(a, b OfflineCostPeriod) bool {
	return a.Scope == b.Scope && a.Currency == b.Currency && offlineCapacityDay(a.FirstDay) && offlineCapacityDay(a.LastDay) && a.FirstDay.Equal(b.FirstDay) && a.LastDay.Equal(b.LastDay)
}

func reconcileOfflineCosts(costs OfflineCostReport, control *OfflineCostControl) OfflineCostReconciliation {
	out := OfflineCostReconciliation{KnownEntryMicros: costs.KnownEntryMicros,
		KnownRetainedSharedMicros: costs.Shared.RemainingMicros, KnownRetainedIdleMicros: costs.Idle.RemainingMicros,
		KnownUnassignedMicros: costs.Unassigned.RemainingMicros, UnknownEntries: costs.UnknownEntries}
	var sharedAssigned, idleAssigned uint64
	for _, t := range costs.Teams {
		out.KnownAssignedMicros += t.KnownDirectMicros + t.KnownSharedMicros + t.KnownIdleMicros
		sharedAssigned += t.KnownSharedMicros
		idleAssigned += t.KnownIdleMicros
	}
	knownLedger := out.KnownAssignedMicros + out.KnownRetainedSharedMicros + out.KnownRetainedIdleMicros + out.KnownUnassignedMicros
	out.InternalDeltaMicros = int64(knownLedger) - int64(costs.KnownEntryMicros)
	out.SharedPoolDeltaMicros = int64(sharedAssigned+costs.Shared.RemainingMicros) - int64(costs.Shared.KnownMicros)
	out.IdlePoolDeltaMicros = int64(idleAssigned+costs.Idle.RemainingMicros) - int64(costs.Idle.KnownMicros)
	if control != nil && control.AmountMicros != nil {
		out.ControlAmountMicros = capacityValue(control.AmountMicros)
		delta := int64(costs.KnownEntryMicros) - int64(*control.AmountMicros)
		out.KnownMinusControlMicros = &delta
		if costs.CompleteAmountMicros != nil {
			out.CompleteMinusControlMicros = &delta
		}
	}
	switch {
	case out.InternalDeltaMicros != 0 || out.SharedPoolDeltaMicros != 0 || out.IdlePoolDeltaMicros != 0 || sharedAssigned != costs.Shared.DistributedMicros || idleAssigned != costs.Idle.DistributedMicros:
		out.Status = "allocation_mismatch"
	case out.KnownMinusControlMicros != nil && (*out.KnownMinusControlMicros > 0 || (out.CompleteMinusControlMicros != nil && *out.CompleteMinusControlMicros != 0)):
		out.Status = "control_mismatch"
	case costs.CompleteAmountMicros == nil:
		out.Status = "incomplete_amounts"
	case out.ControlAmountMicros == nil:
		out.Status = "missing_control"
	default:
		out.Status = "balanced"
	}
	return out
}

func offlineTeamBudgetCheck(b OfflineTeamBudget, team OfflineCostTeam, costs OfflineCostReport, reconciliation string) OfflineTeamBudgetCheck {
	known := team.KnownDirectMicros + team.KnownSharedMicros + team.KnownIdleMicros
	out := OfflineTeamBudgetCheck{Team: b.Team, LimitMicros: capacityValue(b.LimitMicros), KnownSpendMicros: known}
	distributionPending := costs.ShareBasis != "none" && (costs.Shared.UnknownEntries > 0 || costs.Idle.UnknownEntries > 0 ||
		costs.Shared.RemainingMicros != 0 || costs.Idle.RemainingMicros != 0)
	complete := reconciliation == "balanced" && !distributionPending && team.UnknownDirectEntries == 0 && costs.Unassigned.UnknownEntries == 0 && costs.Unassigned.KnownMicros == 0
	if complete {
		out.CompleteSpendMicros = &known
	}
	if b.LimitMicros != nil {
		// The validated basis is at most 100%, so the rounded threshold fits.
		warning, _ := capacityRoundUp(*b.LimitMicros, b.WarningBasisPoints, 10000)
		out.WarningAtMicros = &warning
	}
	switch {
	case b.LimitMicros == nil:
		out.Status = "unknown_budget"
	case reconciliation == "allocation_mismatch" || reconciliation == "control_mismatch":
		out.Status = "blocked_reconciliation_mismatch"
	case known > *b.LimitMicros:
		if complete {
			out.Status = "over_budget"
		} else {
			out.Status = "known_minimum_over_budget"
		}
	case !complete:
		out.Status = "unknown_spend"
	case known == *b.LimitMicros:
		out.Status = "at_budget"
	case known >= *out.WarningAtMicros:
		out.Status = "near_budget"
	default:
		out.Status = "within_budget"
	}
	return out
}
