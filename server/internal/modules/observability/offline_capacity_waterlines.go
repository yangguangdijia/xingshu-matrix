package observability

import (
	"errors"
	"math"
	"slices"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const (
	capacityWaterlineDays       = 28
	capacityMinimumTrendDays    = 21
	capacityForecastHorizonDays = 90
)

// OfflineCapacityScope identifies one synthetic cluster or exact namespace.
// A namespace denominator is its own declared capacity, not the cluster's.
type OfflineCapacityScope struct {
	Tenant      string `json:"tenant"`
	Environment string `json:"env"`
	ClusterID   int64  `json:"cluster_id"`
	Namespace   string `json:"namespace,omitempty"`
	SourceID    string `json:"source_id"`
}

type OfflineCapacityReading struct {
	Allocatable *uint64
	ActualPeak  *uint64
	Allocated   *uint64
}

type OfflineCapacityDay struct {
	Scope                      OfflineCapacityScope
	Day                        time.Time // UTC date of a completed day
	CPU, Memory, Pods, Storage OfflineCapacityReading
}

type OfflineCapacityCoverage struct {
	ExpectedDays int     `json:"expected_days"`
	ObservedDays int     `json:"observed_days"`
	Fraction     float64 `json:"fraction"`
}

type OfflineCapacityWaterline struct {
	Resource            string                    `json:"resource"`
	Unit                string                    `json:"unit"`
	Allocatable         *uint64                   `json:"allocatable"`
	ActualPeak          *uint64                   `json:"actual_peak"`
	Allocated           *uint64                   `json:"allocated"`
	ActualFraction      *float64                  `json:"actual_fraction"`
	AllocatedFraction   *float64                  `json:"allocated_fraction"`
	AllocationGap       *float64                  `json:"allocation_minus_actual_fraction"`
	AllocatableCoverage OfflineCapacityCoverage   `json:"allocatable_coverage"`
	ActualCoverage      OfflineCapacityCoverage   `json:"actual_fraction_coverage"`
	AllocationCoverage  OfflineCapacityCoverage   `json:"allocated_fraction_coverage"`
	Exhaustion          []OfflineCapacityForecast `json:"actual_peak_thresholds"`
}

type OfflineCapacityForecast struct {
	ThresholdPercent int        `json:"threshold_percent"`
	Status           string     `json:"status"`
	EstimatedOn      *time.Time `json:"estimated_on"`
	EarliestOn       *time.Time `json:"earliest_on"`
	LatestOn         *time.Time `json:"latest_on"`
	IntervalStatus   string     `json:"interval_status,omitempty"`
}

type OfflineCapacityWaterlines struct {
	Scope             OfflineCapacityScope       `json:"scope"`
	ThroughDay        time.Time                  `json:"through_day"`
	SyntheticOnly     bool                       `json:"synthetic_only"`
	ForecastMethod    string                     `json:"forecast_method"`
	UncertaintyMethod string                     `json:"uncertainty_method"`
	HorizonDays       int                        `json:"horizon_days"`
	Waterlines        []OfflineCapacityWaterline `json:"waterlines"`
}

// CalculateOfflineCapacityWaterlines evaluates injected daily summaries only.
// Access must come from a trusted, freshly resolved metrics grant, never from
// the sample payload. Hidden scopes do not participate in validation or output.
func CalculateOfflineCapacityWaterlines(access OfflineMetricAccess, scope OfflineCapacityScope, throughDay time.Time, days []OfflineCapacityDay) (OfflineCapacityWaterlines, error) {
	if !offlineCapacityAuthorized(access, scope) {
		return OfflineCapacityWaterlines{}, errors.New("offline capacity scope is not authorized or unavailable")
	}
	if !offlineCapacityDay(throughDay) {
		return OfflineCapacityWaterlines{}, errors.New("invalid offline capacity date")
	}
	throughDay = throughDay.UTC()
	first := throughDay.AddDate(0, 0, 1-capacityWaterlineDays)
	if first.Year() < 1 || throughDay.AddDate(0, 0, capacityForecastHorizonDays).Year() > 9999 {
		return OfflineCapacityWaterlines{}, errors.New("offline capacity dates exceed the supported range")
	}
	var window [capacityWaterlineDays]OfflineCapacityDay
	var seen [capacityWaterlineDays]bool
	for _, day := range days {
		if day.Scope != scope {
			continue
		}
		if !offlineCapacityDay(day.Day) {
			return OfflineCapacityWaterlines{}, errors.New("invalid offline capacity sample day")
		}
		if day.Day.Before(first) || day.Day.After(throughDay) {
			continue
		}
		i := int(day.Day.Sub(first) / (24 * time.Hour))
		if seen[i] {
			return OfflineCapacityWaterlines{}, errors.New("duplicate offline capacity sample day")
		}
		seen[i], window[i] = true, day
	}
	out := OfflineCapacityWaterlines{Scope: scope, ThroughDay: throughDay, SyntheticOnly: true, HorizonDays: capacityForecastHorizonDays,
		ForecastMethod:    "Theil–Sen on daily actual fractions with constant capacity",
		UncertaintyMethod: "Residual spread (±2 RMS), heuristic only; no nominal statistical confidence level"}
	for _, resource := range []struct {
		name, unit string
		reading    func(OfflineCapacityDay) OfflineCapacityReading
	}{
		{"cpu", "millicores", func(d OfflineCapacityDay) OfflineCapacityReading { return d.CPU }},
		{"memory", "bytes", func(d OfflineCapacityDay) OfflineCapacityReading { return d.Memory }},
		{"pods", "count", func(d OfflineCapacityDay) OfflineCapacityReading { return d.Pods }},
		{"storage", "bytes", func(d OfflineCapacityDay) OfflineCapacityReading { return d.Storage }},
	} {
		out.Waterlines = append(out.Waterlines, capacityWaterline(resource.name, resource.unit, throughDay, window, resource.reading))
	}
	return out, nil
}

func offlineCapacityAuthorized(access OfflineMetricAccess, scope OfflineCapacityScope) bool {
	if access.Tenant != scope.Tenant || !offlineLabelValue(scope.Tenant) || !offlineLabelValue(scope.Environment) || !offlineLabelValue(scope.SourceID) || scope.ClusterID < 1 || len(access.Bindings) > 4096 || (scope.Namespace != "" && !rbac.ValidNamespace(scope.Namespace)) {
		return false
	}
	matched := false
	for _, b := range access.Bindings {
		if b.SourceID != scope.SourceID || b.Environment != scope.Environment || b.ClusterID != scope.ClusterID {
			continue
		}
		if matched || !validOfflineBinding(b) || (!b.ClusterWide && (scope.Namespace == "" || !slices.Contains(b.Namespaces, scope.Namespace))) {
			return false
		}
		matched = true
	}
	return matched
}

func offlineCapacityDay(t time.Time) bool {
	_, offset := t.Zone()
	return !t.IsZero() && offset == 0 && t.Year() >= 1 && t.Year() <= 9999 && t.Equal(t.Truncate(24*time.Hour))
}

func capacityCoverage(observed, expected int) OfflineCapacityCoverage {
	return OfflineCapacityCoverage{ExpectedDays: expected, ObservedDays: observed, Fraction: float64(observed) / float64(expected)}
}

func capacityFraction(n, d *uint64) *float64 {
	if n == nil || d == nil || *d == 0 {
		return nil
	}
	p := float64(*n) / float64(*d)
	return &p
}

func capacityValue(v *uint64) *uint64 {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}

type capacityTrendPoint struct{ day, fraction float64 }

func capacityWaterline(resource, unit string, through time.Time, window [capacityWaterlineDays]OfflineCapacityDay, reading func(OfflineCapacityDay) OfflineCapacityReading) OfflineCapacityWaterline {
	last := reading(window[len(window)-1])
	out := OfflineCapacityWaterline{Resource: resource, Unit: unit, Allocatable: capacityValue(last.Allocatable), ActualPeak: capacityValue(last.ActualPeak), Allocated: capacityValue(last.Allocated), ActualFraction: capacityFraction(last.ActualPeak, last.Allocatable), AllocatedFraction: capacityFraction(last.Allocated, last.Allocatable)}
	if out.ActualFraction != nil && out.AllocatedFraction != nil {
		gap := *out.AllocatedFraction - *out.ActualFraction
		out.AllocationGap = &gap
	}
	var usableCapacity, coveredAllocation int
	var points []capacityTrendPoint
	capacityChanged := false
	for i, day := range window {
		r := reading(day)
		if r.Allocatable != nil {
			if *r.Allocatable > 0 {
				usableCapacity++
			}
			if last.Allocatable != nil && *r.Allocatable != *last.Allocatable {
				capacityChanged = true
			}
		}
		if f := capacityFraction(r.ActualPeak, r.Allocatable); f != nil {
			points = append(points, capacityTrendPoint{float64(i - len(window) + 1), *f})
		}
		if capacityFraction(r.Allocated, r.Allocatable) != nil {
			coveredAllocation++
		}
	}
	out.AllocatableCoverage = capacityCoverage(usableCapacity, len(window))
	out.ActualCoverage = capacityCoverage(len(points), len(window))
	out.AllocationCoverage = capacityCoverage(coveredAllocation, len(window))
	for _, threshold := range []int{80, 100} {
		out.Exhaustion = append(out.Exhaustion, capacityExhaustion(through, threshold, out.ActualFraction, points, capacityChanged))
	}
	return out
}

func capacityExhaustion(through time.Time, threshold int, current *float64, points []capacityTrendPoint, capacityChanged bool) OfflineCapacityForecast {
	out := OfflineCapacityForecast{ThresholdPercent: threshold}
	target := float64(threshold) / 100
	switch {
	case current == nil:
		out.Status = "current_day_unavailable"
	case *current >= target:
		out.Status = "reached_on_current_day"
	case len(points) < capacityMinimumTrendDays:
		out.Status = "insufficient_coverage"
	case capacityChanged:
		out.Status = "capacity_changed"
	default:
		level, slope, spread := fitCapacityTrend(points)
		switch {
		case slope <= 0:
			out.Status = "no_growth"
		case level >= target:
			out.Status = "inconsistent_baseline"
		default:
			out.EstimatedOn = capacityCrossingDay(through, target, level, slope)
			if out.EstimatedOn == nil {
				out.Status = "beyond_horizon"
				return out
			}
			out.Status = "estimated"
			out.EarliestOn = capacityCrossingDay(through, target, level+spread, slope)
			out.LatestOn = capacityCrossingDay(through, target, level-spread, slope)
			out.IntervalStatus = "heuristic"
			if out.LatestOn == nil {
				out.IntervalStatus = "upper_bound_beyond_horizon"
			}
		}
	}
	return out
}

func fitCapacityTrend(points []capacityTrendPoint) (level, slope, spread float64) {
	slopes := make([]float64, 0, len(points)*(len(points)-1)/2)
	for i, a := range points {
		for _, b := range points[i+1:] {
			slopes = append(slopes, (b.fraction-a.fraction)/(b.day-a.day))
		}
	}
	slope = capacityMedian(slopes)
	intercepts := make([]float64, 0, len(points))
	for _, p := range points {
		intercepts = append(intercepts, p.fraction-p.day*slope)
	}
	level = capacityMedian(intercepts)
	var squared float64
	for _, intercept := range intercepts {
		r := intercept - level
		squared += r * r
	}
	spread = 2 * math.Sqrt(squared/float64(len(points)))
	return
}

func capacityMedian(values []float64) float64 {
	slices.Sort(values)
	i := len(values) / 2
	if len(values)%2 == 0 {
		return (values[i-1] + values[i]) / 2
	}
	return values[i]
}

func capacityCrossingDay(through time.Time, target, level, slope float64) *time.Time {
	days := math.Max(0, math.Ceil((target-level)/slope))
	if days > capacityForecastHorizonDays {
		return nil
	}
	date := through.AddDate(0, 0, int(days))
	return &date
}
