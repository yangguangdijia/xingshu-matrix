package observability

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const CapacitySchemaVersion = 1

type CapacityTier string

const (
	CapacitySmall  CapacityTier = "small"
	CapacityMedium CapacityTier = "medium"
	CapacityLarge  CapacityTier = "large"
)

type CapacityLoad struct {
	Hosts                  uint64 `json:"hosts"`
	Clusters               uint64 `json:"clusters"`
	CMDBResources          uint64 `json:"cmdb_resources"`
	LogBytesPerDay         uint64 `json:"log_bytes_per_day"`
	ActiveSeries           uint64 `json:"active_series"`
	IncomingSpansPerSecond uint64 `json:"incoming_spans_per_second"`
}

type CapacityAssumptions struct {
	LogRetentionDays            uint64 `json:"log_retention_days"`
	LogCompressionRatio         uint64 `json:"log_compression_ratio"`
	MetricRetentionDays         uint64 `json:"metric_retention_days"`
	MetricSampleIntervalSeconds uint64 `json:"metric_sample_interval_seconds"`
	MetricBytesPerSample        uint64 `json:"metric_bytes_per_sample"`
	TraceSampleBasisPoints      uint64 `json:"trace_sample_basis_points"`
	CMDBHistoryVersions         uint64 `json:"cmdb_history_versions"`
}

type CapacityConfig struct {
	Version     int                 `json:"version"`
	Tier        CapacityTier        `json:"tier"` // empty selects the smallest fitting tier
	Load        CapacityLoad        `json:"load"`
	Assumptions CapacityAssumptions `json:"assumptions"`
}

type CapacityProfile struct {
	Tier                        CapacityTier `json:"tier"`
	MaxLoad                     CapacityLoad `json:"max_load"`
	DefaultLogRetentionDays     uint64       `json:"default_log_retention_days"`
	MatrixReplicasMin           int          `json:"matrix_replicas_min"`
	MatrixReplicasMax           int          `json:"matrix_replicas_max"`
	MatrixCPUPerReplica         int          `json:"matrix_cpu_per_replica"`
	MatrixMemoryGiBPerReplica   int          `json:"matrix_memory_gib_per_replica"`
	PostgresPlanningShape       string       `json:"postgres_planning_shape"`
	CollectorGatewayReplicasMin int          `json:"collector_gateway_replicas_min"`
}

var capacityProfiles = [...]CapacityProfile{
	{CapacitySmall, CapacityLoad{100, 3, 20_000, 20_000_000_000, 500_000, 1_000}, 7, 2, 2, 2, 4, "single", 0},
	{CapacityMedium, CapacityLoad{1_000, 20, 200_000, 300_000_000_000, 5_000_000, 20_000}, 15, 3, 3, 4, 8, "primary-and-standby", 2},
	{CapacityLarge, CapacityLoad{10_000, 100, 2_000_000, 3_000_000_000_000, 50_000_000, 200_000}, 30, 3, 6, 8, 16, "primary-standby-and-reader", 3},
}

// OfflineCapacityProfiles returns independent planning templates, not a
// deployment manifest or measured throughput guarantee.
func OfflineCapacityProfiles() []CapacityProfile {
	return append([]CapacityProfile(nil), capacityProfiles[:]...)
}

func (limit CapacityLoad) fits(load CapacityLoad) bool {
	return load.Hosts <= limit.Hosts && load.Clusters <= limit.Clusters && load.CMDBResources <= limit.CMDBResources && load.LogBytesPerDay <= limit.LogBytesPerDay && load.ActiveSeries <= limit.ActiveSeries && load.IncomingSpansPerSecond <= limit.IncomingSpansPerSecond
}

func resolveCapacityConfig(c CapacityConfig) (CapacityConfig, CapacityProfile, error) {
	if c.Version != CapacitySchemaVersion {
		return CapacityConfig{}, CapacityProfile{}, errors.New("unsupported capacity configuration version")
	}
	if c.Load == (CapacityLoad{}) {
		return CapacityConfig{}, CapacityProfile{}, errors.New("at least one workload dimension is required")
	}
	var selected CapacityProfile
	for _, p := range capacityProfiles {
		if (c.Tier == "" || c.Tier == p.Tier) && p.MaxLoad.fits(c.Load) {
			selected = p
			break
		}
	}
	if selected.Tier == "" {
		return CapacityConfig{}, CapacityProfile{}, errors.New("unsupported tier or workload exceeds its planning envelope")
	}
	a := c.Assumptions
	if a.LogRetentionDays < 1 || a.LogRetentionDays > 3650 || a.LogCompressionRatio < 1 || a.LogCompressionRatio > 1000 || a.MetricRetentionDays < 1 || a.MetricRetentionDays > 3650 || a.MetricSampleIntervalSeconds < 1 || a.MetricSampleIntervalSeconds > 86400 || a.MetricBytesPerSample < 1 || a.MetricBytesPerSample > 1024 || a.TraceSampleBasisPoints > 10000 || a.CMDBHistoryVersions > 1000 {
		return CapacityConfig{}, CapacityProfile{}, errors.New("capacity assumptions are outside supported planning bounds")
	}
	c.Tier = selected.Tier
	return c, selected, nil
}

// DefaultOfflineCapacityConfig supplies explicit assumptions for a workload.
// The 30-day metric assumption is a planning default, not a backend setting.
func DefaultOfflineCapacityConfig(load CapacityLoad, tier CapacityTier) (CapacityConfig, error) {
	for _, p := range capacityProfiles {
		if (tier == "" || tier == p.Tier) && p.MaxLoad.fits(load) {
			c := CapacityConfig{Version: CapacitySchemaVersion, Tier: p.Tier, Load: load, Assumptions: CapacityAssumptions{p.DefaultLogRetentionDays, 10, 30, 15, 1, 10000, 0}}
			normalized, _, err := resolveCapacityConfig(c)
			return normalized, err
		}
	}
	return CapacityConfig{}, errors.New("unsupported tier or workload exceeds its planning envelope")
}

// ParseOfflineCapacityConfig imports only the versioned planning schema. It
// rejects duplicate keys, unknown fields, nulls and extra JSON values.
func ParseOfflineCapacityConfig(data []byte) (CapacityConfig, error) {
	if len(data) == 0 || len(data) > 16<<10 {
		return CapacityConfig{}, errors.New("invalid capacity configuration size")
	}
	check := json.NewDecoder(bytes.NewReader(data))
	if err := checkCapacityObject(check, capacityRootFields); err != nil {
		return CapacityConfig{}, err
	}
	if _, err := check.Token(); err != io.EOF {
		return CapacityConfig{}, errors.New("extra data after capacity configuration")
	}
	var c CapacityConfig
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return CapacityConfig{}, fmt.Errorf("invalid capacity configuration: %w", err)
	}
	normalized, _, err := resolveCapacityConfig(c)
	return normalized, err
}

type capacityFields map[string]capacityFields

var capacityRootFields = capacityFields{
	"version": nil, "tier": nil,
	"load": {
		"hosts": nil, "clusters": nil, "cmdb_resources": nil,
		"log_bytes_per_day": nil, "active_series": nil, "incoming_spans_per_second": nil,
	},
	"assumptions": {
		"log_retention_days": nil, "log_compression_ratio": nil, "metric_retention_days": nil,
		"metric_sample_interval_seconds": nil, "metric_bytes_per_sample": nil,
		"trace_sample_basis_points": nil, "cmdb_history_versions": nil,
	},
}

func checkCapacityObject(dec *json.Decoder, fields capacityFields) error {
	token, err := dec.Token()
	if err != nil {
		return err
	}
	if token != json.Delim('{') {
		return errors.New("invalid capacity configuration shape")
	}
	seen := map[string]bool{}
	for dec.More() {
		token, err := dec.Token()
		if err != nil {
			return err
		}
		key, ok := token.(string)
		nested, known := fields[key]
		if !ok || !known || seen[key] {
			return errors.New("unknown or duplicate capacity configuration key")
		}
		seen[key] = true
		if nested != nil {
			if err := checkCapacityObject(dec, nested); err != nil {
				return err
			}
			continue
		}
		value, err := dec.Token()
		if err != nil {
			return err
		}
		if _, isDelimiter := value.(json.Delim); value == nil || isDelimiter {
			return errors.New("invalid capacity configuration value")
		}
	}
	if _, err := dec.Token(); err != nil {
		return err
	}
	if len(seen) != len(fields) {
		return errors.New("missing capacity configuration key")
	}
	return nil
}
