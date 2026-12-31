package observability

import (
	"cmp"
	"errors"
	"math/bits"
	"slices"
	"time"
)

const (
	capacitySizingDefaultDays = 14
	capacitySizingMinDays     = 3
	capacitySizingMaxDays     = 28
	capacitySizingMaxTargets  = 4096
	capacitySevereThrottleBPS = 2500
)

// OfflineSizingTarget identifies one container template, not an individual pod.
// ReplicaCount is the explicit current synthetic multiplicity, not a forecast.
type OfflineSizingTarget struct {
	Scope                                          OfflineCapacityScope
	Workload, Container                            string
	ReplicaCount                                   uint64
	CurrentCPUMillicores, CurrentMemoryBytes       *uint64
	MaxCPURequestMillicores, MaxCPULimitMillicores uint64
	MaxMemoryRequestBytes, MaxMemoryLimitBytes     uint64
}

type OfflineSizingDay struct {
	Scope                              OfflineCapacityScope
	Workload, Container                string
	Day                                time.Time
	CPUP95Millicores, CPUP99Millicores *uint64
	MemoryP99Bytes, MemoryPeakBytes    *uint64
	CPUThrottleBasisPoints             *uint64
	OOMKilled                          *bool
	PreOOMMemoryPeakBytes              *uint64
}

type OfflineSizingSpec struct {
	CPURequestMillicores uint64 `json:"cpu_request_millicores"`
	CPULimitMillicores   uint64 `json:"cpu_limit_millicores"`
	MemoryRequestBytes   uint64 `json:"memory_request_bytes"`
	MemoryLimitBytes     uint64 `json:"memory_limit_bytes"`
}

type OfflineSizingDecision struct {
	Workload             string                  `json:"workload"`
	Container            string                  `json:"container"`
	ReplicaCount         uint64                  `json:"replica_count"`
	Coverage             OfflineCapacityCoverage `json:"coverage"`
	Status               string                  `json:"status"`
	Reasons              []string                `json:"reasons"`
	Spec                 *OfflineSizingSpec      `json:"spec"`
	ReclaimCPUMillicores *uint64                 `json:"reclaim_cpu_millicores"`
	ReclaimMemoryBytes   *uint64                 `json:"reclaim_memory_bytes"`
}

type OfflineSizingReport struct {
	Scope                     OfflineCapacityScope    `json:"scope"`
	ThroughDay                time.Time               `json:"through_day"`
	WindowDays                int                     `json:"window_days"`
	SyntheticOnly             bool                    `json:"synthetic_only"`
	Policy                    string                  `json:"policy"`
	Decisions                 []OfflineSizingDecision `json:"decisions"`
	RecommendedContainers     int                     `json:"recommended_containers"`
	ReclaimCompleteForTargets bool                    `json:"reclaim_complete_for_targets"`
	KnownReclaimCPUMillicores *uint64                 `json:"known_reclaim_cpu_millicores"`
	KnownReclaimMemoryBytes   *uint64                 `json:"known_reclaim_memory_bytes"`
}

type capacitySizingKey struct{ workload, container string }

// RecommendOfflineCapacitySizes uses a caller-declared synthetic namespace
// inventory. Reclaim is gross request reduction for the recommended subset only;
// it is not deployable node capacity and is never used to apply a change.
func RecommendOfflineCapacitySizes(access OfflineMetricAccess, scope OfflineCapacityScope, through time.Time, windowDays int, targets []OfflineSizingTarget, samples []OfflineSizingDay) (OfflineSizingReport, error) {
	if scope.Namespace == "" || !offlineCapacityAuthorized(access, scope) {
		return OfflineSizingReport{}, errors.New("offline sizing namespace is not authorized or unavailable")
	}
	if windowDays == 0 {
		windowDays = capacitySizingDefaultDays
	}
	if !offlineCapacityDay(through) || windowDays < capacitySizingMinDays || windowDays > capacitySizingMaxDays {
		return OfflineSizingReport{}, errors.New("invalid offline sizing date or window")
	}
	through = through.UTC()
	first := through.AddDate(0, 0, 1-windowDays)
	if first.Year() < 1 {
		return OfflineSizingReport{}, errors.New("offline sizing dates exceed the supported range")
	}
	type evidence struct {
		target OfflineSizingTarget
		days   map[int]OfflineSizingDay
	}
	byTarget := make(map[capacitySizingKey]evidence)
	for _, t := range targets {
		if t.Scope != scope {
			continue
		}
		key := capacitySizingKey{t.Workload, t.Container}
		if _, exists := byTarget[key]; exists || !offlineLabelValue(t.Workload) || !offlineLabelValue(t.Container) || len(byTarget) == capacitySizingMaxTargets {
			return OfflineSizingReport{}, errors.New("invalid, duplicate or excessive offline sizing targets")
		}
		byTarget[key] = evidence{t, make(map[int]OfflineSizingDay)}
	}
	for _, sample := range samples {
		if sample.Scope != scope {
			continue
		}
		key := capacitySizingKey{sample.Workload, sample.Container}
		entry, ok := byTarget[key]
		if !ok {
			continue
		}
		if !offlineCapacityDay(sample.Day) {
			return OfflineSizingReport{}, errors.New("invalid offline sizing sample day")
		}
		if sample.Day.Before(first) || sample.Day.After(through) {
			continue
		}
		i := int(sample.Day.Sub(first) / (24 * time.Hour))
		if _, duplicate := entry.days[i]; duplicate {
			return OfflineSizingReport{}, errors.New("duplicate offline sizing sample day")
		}
		entry.days[i] = sample
	}
	out := OfflineSizingReport{Scope: scope, ThroughDay: through, WindowDays: windowDays, SyntheticOnly: true,
		Policy:    "daily CPU P95 / memory P99, conservative risk floors, explicit ceilings; gross reclaim at declared replicas",
		Decisions: make([]OfflineSizingDecision, 0, len(byTarget))}
	var cpu, memory uint64
	for _, entry := range byTarget {
		d := capacitySizingDecision(entry.target, entry.days, windowDays)
		out.Decisions = append(out.Decisions, d)
		if d.Spec != nil {
			var carryCPU, carryMemory uint64
			cpu, carryCPU = bits.Add64(cpu, *d.ReclaimCPUMillicores, 0)
			memory, carryMemory = bits.Add64(memory, *d.ReclaimMemoryBytes, 0)
			if carryCPU != 0 || carryMemory != 0 {
				return OfflineSizingReport{}, errors.New("offline sizing reclaim total exceeds integer range")
			}
			out.RecommendedContainers++
		}
	}
	slices.SortFunc(out.Decisions, func(a, b OfflineSizingDecision) int {
		if c := cmp.Compare(a.Workload, b.Workload); c != 0 {
			return c
		}
		return cmp.Compare(a.Container, b.Container)
	})
	out.ReclaimCompleteForTargets = len(byTarget) > 0 && out.RecommendedContainers == len(byTarget)
	if out.RecommendedContainers > 0 {
		out.KnownReclaimCPUMillicores, out.KnownReclaimMemoryBytes = &cpu, &memory
	}
	return out, nil
}

func capacitySizingDecision(t OfflineSizingTarget, days map[int]OfflineSizingDay, windowDays int) OfflineSizingDecision {
	d := OfflineSizingDecision{Workload: t.Workload, Container: t.Container, ReplicaCount: t.ReplicaCount, Reasons: []string{}}
	var cpu, memory []uint64
	var cpuP99, memoryP99, memoryPeak, oomPeak uint64
	var throttled, oom, invalid bool
	for _, s := range days {
		if s.CPUP95Millicores != nil && s.CPUP99Millicores != nil && *s.CPUP95Millicores > *s.CPUP99Millicores ||
			s.MemoryP99Bytes != nil && s.MemoryPeakBytes != nil && *s.MemoryP99Bytes > *s.MemoryPeakBytes ||
			s.CPUThrottleBasisPoints != nil && *s.CPUThrottleBasisPoints > 10000 {
			invalid = true
			continue
		}
		if s.CPUP99Millicores != nil {
			cpuP99 = max(cpuP99, *s.CPUP99Millicores)
		}
		if s.MemoryP99Bytes != nil {
			memoryP99 = max(memoryP99, *s.MemoryP99Bytes)
		}
		if s.MemoryPeakBytes != nil {
			memoryPeak = max(memoryPeak, *s.MemoryPeakBytes)
		}
		if s.CPUThrottleBasisPoints != nil && *s.CPUThrottleBasisPoints >= capacitySevereThrottleBPS {
			throttled = true
		}
		if s.OOMKilled != nil && *s.OOMKilled {
			oom = true
			if s.PreOOMMemoryPeakBytes == nil || *s.PreOOMMemoryPeakBytes == 0 {
				invalid = true
			} else {
				oomPeak = max(oomPeak, *s.PreOOMMemoryPeakBytes)
			}
		}
		if capacitySizingDayComplete(s) {
			cpu = append(cpu, *s.CPUP95Millicores)
			memory = append(memory, *s.MemoryP99Bytes)
		}
	}
	d.Coverage = capacityCoverage(len(cpu), windowDays)
	switch {
	case invalid:
		d.Status, d.Reasons = "invalid_evidence", []string{"inconsistent_measurement_or_missing_oom_peak"}
		return d
	case t.CurrentCPUMillicores == nil || t.CurrentMemoryBytes == nil || t.ReplicaCount == 0 || t.MaxCPURequestMillicores == 0 || t.MaxMemoryRequestBytes == 0 || t.MaxCPULimitMillicores < t.MaxCPURequestMillicores || t.MaxMemoryLimitBytes < t.MaxMemoryRequestBytes:
		d.Status, d.Reasons = "missing_or_invalid_constraints", []string{"current_requests_positive_replicas_and_consistent_ceilings_required"}
		return d
	case len(cpu) < capacitySizingMinDays || !capacitySizingDayComplete(days[windowDays-1]):
		d.Status, d.Reasons = "insufficient_evidence", []string{"three_complete_days_and_current_day_required"}
		return d
	}
	cpuRequest := max(10, capacityNearestRank(cpu, 95))
	memoryRequest, ok := capacityRoundUp(capacityNearestRank(memory, 99), 115, 100)
	d.Reasons = append(d.Reasons, "cpu_p95_minimum_10m", "memory_p99_with_15_percent_margin", "cpu_limit_four_times_request", "memory_limit_max_of_request_margin_and_peak_margin")
	if !ok || memoryRequest == 0 {
		d.Status, d.Reasons = "demand_outside_constraints", append(d.Reasons, "memory_request_zero_or_out_of_range")
		return d
	}
	if cpuP99 > *t.CurrentCPUMillicores || throttled {
		cpuRequest = max(cpuRequest, cpuP99, *t.CurrentCPUMillicores)
		d.Reasons = append(d.Reasons, "cpu_underallocated_or_severely_throttled")
	}
	if memoryP99 > *t.CurrentMemoryBytes || oom {
		floor, ok := capacityRoundUp(memoryP99, 115, 100)
		if !ok {
			d.Status, d.Reasons = "demand_outside_constraints", append(d.Reasons, "memory_p99_floor_out_of_range")
			return d
		}
		memoryRequest = max(memoryRequest, *t.CurrentMemoryBytes, floor)
		d.Reasons = append(d.Reasons, "memory_underallocated_or_oom")
	}
	if oom {
		floor, ok := capacityRoundUp(oomPeak, 13, 10)
		if !ok {
			d.Status, d.Reasons = "demand_outside_constraints", append(d.Reasons, "oom_floor_out_of_range")
			return d
		}
		memoryRequest = max(memoryRequest, floor)
	}
	cpuLimit, cpuOK := capacityRoundUp(cpuRequest, 4, 1)
	cpuLimit = max(cpuLimit, cpuP99)
	memoryLimit, memoryOK := capacityRoundUp(memoryRequest, 3, 2)
	peakLimit, peakOK := capacityRoundUp(memoryPeak, 11, 10)
	memoryLimit = max(memoryLimit, peakLimit)
	if !cpuOK || !memoryOK || !peakOK || cpuRequest > t.MaxCPURequestMillicores || cpuLimit > t.MaxCPULimitMillicores || memoryRequest > t.MaxMemoryRequestBytes || memoryLimit > t.MaxMemoryLimitBytes {
		d.Status, d.Reasons = "demand_outside_constraints", append(d.Reasons, "policy_demand_exceeds_explicit_ceiling")
		return d
	}
	if cpuRequest < *t.CurrentCPUMillicores && cpuRequest < *t.CurrentCPUMillicores-cpuRequest {
		d.Reasons = append(d.Reasons, "cpu_overallocated")
	}
	if memoryRequest < *t.CurrentMemoryBytes && memoryRequest < *t.CurrentMemoryBytes-memoryRequest {
		d.Reasons = append(d.Reasons, "memory_overallocated")
	}
	reclaimCPU, cpuOK := capacityReclaim(*t.CurrentCPUMillicores, cpuRequest, t.ReplicaCount)
	reclaimMemory, memoryOK := capacityReclaim(*t.CurrentMemoryBytes, memoryRequest, t.ReplicaCount)
	if !cpuOK || !memoryOK {
		d.Status, d.Reasons = "reclaim_out_of_range", append(d.Reasons, "replica_adjusted_reclaim_exceeds_integer_range")
		return d
	}
	d.Status = "recommended"
	d.Spec = &OfflineSizingSpec{cpuRequest, cpuLimit, memoryRequest, memoryLimit}
	d.ReclaimCPUMillicores, d.ReclaimMemoryBytes = &reclaimCPU, &reclaimMemory
	return d
}

func capacitySizingDayComplete(s OfflineSizingDay) bool {
	return s.CPUP95Millicores != nil && s.CPUP99Millicores != nil && s.MemoryP99Bytes != nil && s.MemoryPeakBytes != nil && s.CPUThrottleBasisPoints != nil && s.OOMKilled != nil && (!*s.OOMKilled || s.PreOOMMemoryPeakBytes != nil && *s.PreOOMMemoryPeakBytes > 0)
}

func capacityNearestRank(values []uint64, percentile int) uint64 {
	slices.Sort(values)
	return values[(len(values)*percentile+99)/100-1]
}

func capacityRoundUp(n, factor, denominator uint64) (uint64, bool) {
	hi, lo := bits.Mul64(n, factor)
	if hi >= denominator {
		return 0, false
	}
	q, remainder := bits.Div64(hi, lo, denominator)
	if remainder == 0 {
		return q, true
	}
	q, carry := bits.Add64(q, 1, 0)
	return q, carry == 0
}

func capacityReclaim(current, suggested, replicas uint64) (uint64, bool) {
	if suggested >= current {
		return 0, true
	}
	hi, lo := bits.Mul64(current-suggested, replicas)
	return lo, hi == 0
}
