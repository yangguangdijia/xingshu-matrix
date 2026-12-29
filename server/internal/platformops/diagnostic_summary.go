package platformops

import (
	"encoding/json"
	"errors"
	"strings"
)

const DiagnosticSummaryVersion = 1

type DiagnosticBuild struct {
	Major uint16 `json:"major"`
	Minor uint16 `json:"minor"`
	Patch uint16 `json:"patch"`
}

type DiagnosticInput struct {
	Enabled   bool
	Build     *DiagnosticBuild
	Config    *Config
	Readiness *Readiness
}

type DiagnosticProbe struct {
	Name         string `json:"name"`
	Status       string `json:"status"`
	Required     bool   `json:"required"`
	PendingCount *uint8 `json:"reported_pending_migrations,omitempty"`
}

type DiagnosticConfig struct {
	MetricsSeparateListener bool `json:"metrics_separate_listener"`
	MetricsBearerRequired   bool `json:"metrics_bearer_required"`
	RedisRequired           bool `json:"redis_required_for_readiness"`
	RateLimitEnabled        bool `json:"rate_limit_enabled"`
}

type DiagnosticSummary struct {
	Version         int               `json:"schema_version"`
	Enabled         bool              `json:"enabled"`
	PreviewOnly     bool              `json:"preview_only"`
	Build           *DiagnosticBuild  `json:"build,omitempty"`
	Config          *DiagnosticConfig `json:"config,omitempty"`
	ReadinessStatus string            `json:"readiness_status,omitempty"`
	Checks          []DiagnosticProbe `json:"checks,omitempty"`
}

// BuildDiagnosticSummary accepts already available snapshots. It never calls
// Ready, reads environment variables, logs, or accesses the network or filesystem.
// The output is a fresh typed projection, not a serialized copy of input.
func BuildDiagnosticSummary(in DiagnosticInput) DiagnosticSummary {
	out := DiagnosticSummary{Version: DiagnosticSummaryVersion, PreviewOnly: true, Enabled: in.Enabled}
	if !in.Enabled {
		return out
	}
	if in.Build != nil {
		v := *in.Build
		out.Build = &v
	}
	if c := in.Config; c != nil {
		out.Config = &DiagnosticConfig{MetricsSeparateListener: strings.TrimSpace(c.MetricsAddr) != "", MetricsBearerRequired: c.MetricsToken != "", RedisRequired: c.ReadyRequireRedis, RateLimitEnabled: c.APIRatePerMinute > 0 || c.AnonRatePerMinute > 0}
	}
	if r := in.Readiness; r != nil {
		out.ReadinessStatus = diagnosticProbeStatus(r.Status, false)
		for _, name := range []string{"database", "migrations", "redis"} {
			check, ok := r.Checks[name]
			if !ok {
				continue
			}
			item := DiagnosticProbe{Name: name, Status: diagnosticProbeStatus(check.Status, true), Required: check.Required}
			if name == "migrations" && len(check.Pending) > 0 {
				count := uint8(min(20, len(check.Pending)))
				item.PendingCount = &count
			}
			out.Checks = append(out.Checks, item)
		}
	}
	return out
}

func diagnosticProbeStatus(status string, allowDisabled bool) string {
	switch status {
	case "ok", "fail":
		return status
	case "disabled":
		if allowDisabled {
			return status
		}
	}
	return "unknown"
}

// RenderDiagnosticSummary returns local JSON bytes only. Disabled input never
// produces an export, and the caller receives no archive or upload capability.
func RenderDiagnosticSummary(in DiagnosticInput) ([]byte, error) {
	if !in.Enabled {
		return nil, errors.New("offline diagnostic summary disabled")
	}
	return json.MarshalIndent(BuildDiagnosticSummary(in), "", "  ")
}
