package observability

import (
	"cmp"
	"errors"
	"math"
	"math/bits"
	"slices"
	"time"
)

const maxOfflineCostEntries = 32768

// OfflineCostAccess contains trusted finance grants. Metrics grants alone do not
// authorize costs. A grant covers the entire exact scope, including all teams.
type OfflineCostAccess struct {
	Metrics OfflineMetricAccess
	Scopes  []OfflineCapacityScope
}

type OfflineCostPeriod struct {
	Scope             OfflineCapacityScope `json:"scope"`
	FirstDay          time.Time            `json:"first_day"`
	LastDay           time.Time            `json:"last_day"`
	Currency          string               `json:"currency"`
	Source            string               `json:"source"` // matrix_estimate or synthetic_opencost
	InventoryComplete bool                 `json:"inventory_complete"`
}

// For estimates, CPU and GPU use milli-unit-hours, memory uses byte-hours,
// and storage uses byte-months. Prices are in currency micros per core-hour,
// GPU-hour, decimal GB-hour, or decimal GB-month respectively.
type OfflineCostEntry struct {
	Scope                OfflineCapacityScope
	ID                   string
	Day                  time.Time
	Class                string // direct, shared, idle; a direct entry without a team is unassigned
	Team                 string // supplied by trusted synthetic ownership mapping
	Resource             string // cpu, memory, storage, gpu
	Actual, Requested    *uint64
	OpenCostAmountMicros *uint64
}

type OfflineCostPolicy struct {
	PricesMicros    map[string]uint64
	ShareBasis      string // none, equal, requests or usage
	WeightsComplete bool   // the roster and its declared basis cover all eligible teams in this scope
}

type OfflineCostTeamWeight struct {
	Scope           OfflineCapacityScope
	Team            string
	Requests, Usage *uint64 // comparable synthetic weights, not sums of mixed resource units
}

type OfflineCostDetail struct {
	ID              string    `json:"id"`
	Day             time.Time `json:"day"`
	Class           string    `json:"class"`
	Team            string    `json:"team,omitempty"`
	Resource        string    `json:"resource"`
	ChargeQuantity  *uint64   `json:"charge_quantity"`
	RateMicros      *uint64   `json:"rate_micros"`
	QuantityPerRate uint64    `json:"quantity_per_rate,omitempty"`
	AmountMicros    *uint64   `json:"amount_micros"`
	Status          string    `json:"status"`
}

type OfflineCostTeam struct {
	Team                 string  `json:"team"`
	Weight               *uint64 `json:"allocation_weight"`
	KnownDirectMicros    uint64  `json:"known_direct_micros"`
	KnownSharedMicros    uint64  `json:"known_shared_micros"`
	KnownIdleMicros      uint64  `json:"known_idle_micros"`
	UnknownDirectEntries int     `json:"unknown_direct_entries"`
}

type OfflineCostPool struct {
	KnownMicros       uint64 `json:"known_micros"`
	DistributedMicros uint64 `json:"distributed_micros"`
	RemainingMicros   uint64 `json:"remaining_micros"`
	UnknownEntries    int    `json:"unknown_entries"`
}

type OfflineCostReport struct {
	Period               OfflineCostPeriod   `json:"period"`
	SyntheticOnly        bool                `json:"synthetic_only"`
	Estimate             bool                `json:"estimate"`
	ShareBasis           string              `json:"share_basis"`
	DistributionStatus   string              `json:"distribution_status"`
	Details              []OfflineCostDetail `json:"details"`
	Teams                []OfflineCostTeam   `json:"teams"`
	Shared               OfflineCostPool     `json:"shared"`
	Idle                 OfflineCostPool     `json:"idle"`
	Unassigned           OfflineCostPool     `json:"unassigned"`
	KnownEntryMicros     uint64              `json:"known_entry_micros"`
	UnknownEntries       int                 `json:"unknown_entries"`
	CompleteAmountMicros *uint64             `json:"complete_amount_micros"`
}

// CalculateOfflineCapacityCosts accepts only injected synthetic entries and a
// synthetic ownership roster. It never queries a meter, makes a payment, or
// infers either a missing owner or a finance grant from labels.
func CalculateOfflineCapacityCosts(access OfflineCostAccess, period OfflineCostPeriod, policy OfflineCostPolicy, entries []OfflineCostEntry, weights []OfflineCostTeamWeight) (OfflineCostReport, error) {
	if !slices.Contains(access.Scopes, period.Scope) || !offlineCapacityAuthorized(access.Metrics, period.Scope) {
		return OfflineCostReport{}, errors.New("offline cost scope is not authorized or unavailable")
	}
	if !offlineCapacityDay(period.FirstDay) || !offlineCapacityDay(period.LastDay) || period.LastDay.Before(period.FirstDay) || period.LastDay.Sub(period.FirstDay) >= 31*24*time.Hour || !validCostCurrency(period.Currency) || (period.Source != "matrix_estimate" && period.Source != "synthetic_opencost") {
		return OfflineCostReport{}, errors.New("invalid offline cost period or source")
	}
	switch policy.ShareBasis {
	case "none", "equal", "requests", "usage":
	default:
		return OfflineCostReport{}, errors.New("invalid offline cost sharing basis")
	}
	period.FirstDay, period.LastDay = period.FirstDay.UTC(), period.LastDay.UTC()
	out := OfflineCostReport{Period: period, SyntheticOnly: true, Estimate: period.Source == "matrix_estimate", ShareBasis: policy.ShareBasis, Details: []OfflineCostDetail{}, Teams: []OfflineCostTeam{}}
	teams := make(map[string]*OfflineCostTeam)
	roster := make(map[string]uint64)
	canDistribute := policy.WeightsComplete
	var weightTotal uint64
	for _, w := range weights {
		if w.Scope != period.Scope {
			continue
		}
		if _, duplicate := roster[w.Team]; duplicate || !offlineLabelValue(w.Team) || len(roster) >= maxOfflineCostEntries {
			return OfflineCostReport{}, errors.New("invalid, duplicate or excessive offline cost team weights")
		}
		weight := offlineCostWeight(policy.ShareBasis, w)
		if weight == nil {
			canDistribute = false
			roster[w.Team] = 0
		} else {
			var carry uint64
			weightTotal, carry = bits.Add64(weightTotal, *weight, 0)
			if carry != 0 {
				return OfflineCostReport{}, errors.New("offline cost weights exceed integer range")
			}
			roster[w.Team] = *weight
		}
		teams[w.Team] = &OfflineCostTeam{Team: w.Team, Weight: capacityValue(weight)}
	}
	seen := make(map[string]bool)
	for _, e := range entries {
		if e.Scope != period.Scope {
			continue
		}
		if !offlineCapacityDay(e.Day) {
			return OfflineCostReport{}, errors.New("invalid offline cost entry day")
		}
		if e.Day.Before(period.FirstDay) || e.Day.After(period.LastDay) {
			continue
		}
		if !offlineLabelValue(e.ID) || seen[e.ID] || len(seen) >= maxOfflineCostEntries || (e.Team != "" && (!offlineLabelValue(e.Team) || e.Class != "direct")) {
			return OfflineCostReport{}, errors.New("invalid, duplicate or excessive offline cost entries")
		}
		seen[e.ID] = true
		detail, err := offlineCostDetail(e, out.Estimate, policy.PricesMicros)
		if err != nil {
			return OfflineCostReport{}, err
		}
		out.Details = append(out.Details, detail)
		if detail.AmountMicros == nil {
			out.UnknownEntries++
		} else if *detail.AmountMicros > math.MaxInt64-out.KnownEntryMicros {
			return OfflineCostReport{}, errors.New("offline cost amounts exceed report integer range")
		} else {
			out.KnownEntryMicros += *detail.AmountMicros
		}
		switch detail.Class {
		case "shared":
			addOfflineCostPool(&out.Shared, detail.AmountMicros)
		case "idle":
			addOfflineCostPool(&out.Idle, detail.AmountMicros)
		case "unassigned":
			addOfflineCostPool(&out.Unassigned, detail.AmountMicros)
		case "direct":
			t := teams[e.Team]
			if t == nil {
				canDistribute = false
				t = &OfflineCostTeam{Team: e.Team}
				teams[e.Team] = t
			}
			if detail.AmountMicros == nil {
				t.UnknownDirectEntries++
			} else {
				t.KnownDirectMicros += *detail.AmountMicros
			}
		}
	}
	out.Shared.RemainingMicros, out.Idle.RemainingMicros, out.Unassigned.RemainingMicros = out.Shared.KnownMicros, out.Idle.KnownMicros, out.Unassigned.KnownMicros
	switch {
	case policy.ShareBasis == "none":
		out.DistributionStatus = "retained_by_policy"
	case !canDistribute:
		out.DistributionStatus = "incomplete_weights"
	case weightTotal == 0:
		out.DistributionStatus = "zero_weight"
	default:
		out.DistributionStatus = "distributed_known_amounts"
		for team, amount := range allocateOfflineCostPool(out.Shared.KnownMicros, weightTotal, roster) {
			teams[team].KnownSharedMicros = amount
		}
		for team, amount := range allocateOfflineCostPool(out.Idle.KnownMicros, weightTotal, roster) {
			teams[team].KnownIdleMicros = amount
		}
		out.Shared.DistributedMicros, out.Shared.RemainingMicros = out.Shared.KnownMicros, 0
		out.Idle.DistributedMicros, out.Idle.RemainingMicros = out.Idle.KnownMicros, 0
	}
	for _, t := range teams {
		out.Teams = append(out.Teams, *t)
	}
	slices.SortFunc(out.Teams, func(a, b OfflineCostTeam) int { return cmp.Compare(a.Team, b.Team) })
	slices.SortFunc(out.Details, func(a, b OfflineCostDetail) int {
		if order := a.Day.Compare(b.Day); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if period.InventoryComplete && out.UnknownEntries == 0 {
		out.CompleteAmountMicros = capacityValue(&out.KnownEntryMicros)
	}
	return out, nil
}

func validCostCurrency(code string) bool {
	return len(code) == 3 && code[0] >= 'A' && code[0] <= 'Z' && code[1] >= 'A' && code[1] <= 'Z' && code[2] >= 'A' && code[2] <= 'Z'
}

func offlineCostWeight(basis string, w OfflineCostTeamWeight) *uint64 {
	switch basis {
	case "requests":
		return w.Requests
	case "usage":
		return w.Usage
	case "equal":
		one := uint64(1)
		return &one
	}
	return nil
}

func offlineCostDetail(e OfflineCostEntry, estimate bool, prices map[string]uint64) (OfflineCostDetail, error) {
	d := OfflineCostDetail{ID: e.ID, Day: e.Day.UTC(), Class: e.Class, Team: e.Team, Resource: e.Resource}
	switch d.Class {
	case "direct":
		if d.Team == "" {
			d.Class = "unassigned"
		}
	case "shared", "idle":
	default:
		return OfflineCostDetail{}, errors.New("invalid offline cost entry class")
	}
	var quantum uint64
	switch e.Resource {
	case "cpu", "gpu":
		quantum = 1000
	case "memory", "storage":
		quantum = 1000000000
	default:
		return OfflineCostDetail{}, errors.New("invalid offline cost resource")
	}
	if !estimate {
		d.AmountMicros, d.Status = capacityValue(e.OpenCostAmountMicros), "synthetic_opencost"
		if d.AmountMicros == nil {
			d.Status = "missing_opencost_amount"
		}
		return d, nil
	}
	d.QuantityPerRate = quantum
	price, hasPrice := prices[e.Resource]
	if hasPrice {
		d.RateMicros = &price
	}
	if e.Actual != nil && e.Requested != nil {
		quantity := max(*e.Actual, *e.Requested)
		d.ChargeQuantity = &quantity
	}
	switch {
	case !hasPrice && d.ChargeQuantity == nil:
		d.Status = "missing_price_and_quantity"
	case !hasPrice:
		d.Status = "missing_price"
	case d.ChargeQuantity == nil:
		d.Status = "missing_quantity"
	default:
		amount, ok := capacityRoundUp(*d.ChargeQuantity, price, quantum)
		if !ok {
			return OfflineCostDetail{}, errors.New("offline cost estimate exceeds integer range")
		}
		d.AmountMicros, d.Status = &amount, "matrix_estimate"
	}
	return d, nil
}

func addOfflineCostPool(p *OfflineCostPool, amount *uint64) {
	if amount == nil {
		p.UnknownEntries++
		return
	}
	p.KnownMicros += *amount
}

// Largest remainder preserves every currency micro; team names give stable ties.
func allocateOfflineCostPool(amount, totalWeight uint64, weights map[string]uint64) map[string]uint64 {
	type candidate struct {
		team      string
		remainder uint64
	}
	allocated := make(map[string]uint64, len(weights))
	var candidates []candidate
	left := amount
	for team, weight := range weights {
		if weight == 0 {
			continue
		}
		hi, lo := bits.Mul64(amount, weight)
		quotient, remainder := bits.Div64(hi, lo, totalWeight)
		allocated[team] = quotient
		left -= quotient
		candidates = append(candidates, candidate{team, remainder})
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		if order := cmp.Compare(b.remainder, a.remainder); order != 0 {
			return order
		}
		return cmp.Compare(a.team, b.team)
	})
	for _, c := range candidates[:int(left)] {
		allocated[c.team]++
	}
	return allocated
}
