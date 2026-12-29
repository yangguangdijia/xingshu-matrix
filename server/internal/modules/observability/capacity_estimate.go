package observability

import (
	"encoding/json"
	"errors"
	"math/bits"
	"slices"
)

const (
	capacitySpareNumerator   = 13
	capacitySpareDenominator = 10
	capacitySecondsPerDay    = 86400
	capacityBasisPoints      = 10000
	capacityAverageRelations = 2
)

type CapacityEstimate struct {
	EstimateOnly                 bool            `json:"estimate_only"`
	Profile                      CapacityProfile `json:"profile"`
	LogDiskBytes                 uint64          `json:"log_disk_bytes"`
	MetricDiskBytes              uint64          `json:"metric_disk_bytes"`
	MetricSamplesPerSeriesPerDay uint64          `json:"metric_samples_per_series_per_day"`
	SampledSpansPerSecond        uint64          `json:"sampled_spans_per_second"`
	CMDBRows                     uint64          `json:"cmdb_rows"`
}

// EstimateOfflineCapacity returns a planning estimate. Profile checks use raw
// trace ingress, not the sampled rate: tail sampling still receives those spans.
func EstimateOfflineCapacity(c CapacityConfig) (CapacityEstimate, error) {
	c, p, err := resolveCapacityConfig(c)
	if err != nil {
		return CapacityEstimate{}, err
	}
	l, a := c.Load, c.Assumptions
	out := CapacityEstimate{EstimateOnly: true, Profile: p, MetricSamplesPerSeriesPerDay: ceilCapacity(capacitySecondsPerDay, a.MetricSampleIntervalSeconds)}
	log, err := multiplyCapacity(l.LogBytesPerDay, a.LogRetentionDays, capacitySpareNumerator)
	if err != nil {
		return CapacityEstimate{}, err
	}
	out.LogDiskBytes = ceilCapacity(log, a.LogCompressionRatio*capacitySpareDenominator)
	metric, err := multiplyCapacity(l.ActiveSeries, out.MetricSamplesPerSeriesPerDay, a.MetricRetentionDays, a.MetricBytesPerSample, capacitySpareNumerator)
	if err != nil {
		return CapacityEstimate{}, err
	}
	out.MetricDiskBytes = ceilCapacity(metric, capacitySpareDenominator)
	sampled, err := multiplyCapacity(l.IncomingSpansPerSecond, a.TraceSampleBasisPoints)
	if err != nil {
		return CapacityEstimate{}, err
	}
	out.SampledSpansPerSecond = ceilCapacity(sampled, capacityBasisPoints)
	out.CMDBRows, err = multiplyCapacity(l.CMDBResources, 1+capacityAverageRelations+a.CMDBHistoryVersions)
	if err != nil {
		return CapacityEstimate{}, err
	}
	return out, nil
}

func ceilCapacity(n, d uint64) uint64 {
	q := n / d
	if n%d != 0 {
		q++
	}
	return q
}

func multiplyCapacity(values ...uint64) (uint64, error) {
	n := uint64(1)
	for _, v := range values {
		hi, lo := bits.Mul64(n, v)
		if hi != 0 {
			return 0, errors.New("capacity estimate exceeds integer range")
		}
		n = lo
	}
	return n, nil
}

// RenderOfflineCapacityConfig exports only plan inputs, not endpoints, driver
// settings, credentials or commands. Its JSON reimports via ParseOfflineCapacityConfig.
func RenderOfflineCapacityConfig(c CapacityConfig) ([]byte, error) {
	c, _, err := resolveCapacityConfig(c)
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(c, "", "  ")
}

type CapacityTransition struct {
	PreviewOnly        bool             `json:"preview_only"`
	SourceTier         CapacityTier     `json:"source_tier"`
	Target             CapacityEstimate `json:"target"`
	PortableConfig     []byte           `json:"-"`
	ChangedAssumptions []string         `json:"changed_assumptions"`
}

// PreviewOfflineCapacityTransition moves a plan between templates after
// validating the same workload against the target envelope. Sample rate,
// retention and all other explicit assumptions are preserved unless defaults
// are requested; no backend or data is migrated.
func PreviewOfflineCapacityTransition(source CapacityConfig, target CapacityTier, useTargetDefaults bool) (CapacityTransition, error) {
	source, _, err := resolveCapacityConfig(source)
	if err != nil {
		return CapacityTransition{}, err
	}
	if target == "" {
		return CapacityTransition{}, errors.New("a target capacity tier is required")
	}
	next := source
	next.Tier = target
	if useTargetDefaults {
		defaults, err := DefaultOfflineCapacityConfig(source.Load, target)
		if err != nil {
			return CapacityTransition{}, err
		}
		next.Assumptions = defaults.Assumptions
	}
	estimate, err := EstimateOfflineCapacity(next)
	if err != nil {
		return CapacityTransition{}, err
	}
	data, err := RenderOfflineCapacityConfig(next)
	if err != nil {
		return CapacityTransition{}, err
	}
	return CapacityTransition{PreviewOnly: true, SourceTier: source.Tier, Target: estimate, PortableConfig: data, ChangedAssumptions: changedCapacityAssumptions(source.Assumptions, next.Assumptions)}, nil
}

func changedCapacityAssumptions(a, b CapacityAssumptions) []string {
	changed := []string{}
	fields := []struct {
		name      string
		old, next uint64
	}{
		{"log_retention_days", a.LogRetentionDays, b.LogRetentionDays},
		{"log_compression_ratio", a.LogCompressionRatio, b.LogCompressionRatio},
		{"metric_retention_days", a.MetricRetentionDays, b.MetricRetentionDays},
		{"metric_sample_interval_seconds", a.MetricSampleIntervalSeconds, b.MetricSampleIntervalSeconds},
		{"metric_bytes_per_sample", a.MetricBytesPerSample, b.MetricBytesPerSample},
		{"trace_sample_basis_points", a.TraceSampleBasisPoints, b.TraceSampleBasisPoints},
		{"cmdb_history_versions", a.CMDBHistoryVersions, b.CMDBHistoryVersions},
	}
	for _, f := range fields {
		if f.old != f.next {
			changed = append(changed, f.name)
		}
	}
	slices.Sort(changed)
	return changed
}
