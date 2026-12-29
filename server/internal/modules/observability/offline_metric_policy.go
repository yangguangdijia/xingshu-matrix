package observability

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// OfflineMetricBudget and rule membership are trusted policy input, not limits
// supplied by telemetry. The cardinalities are declared per partition, not
// observed from a live store. Generated files are previews, never applied.
type OfflineMetricBudget struct {
	MaxRules, MaxLabels, MaxValuesPerLabel int
	MaxSeriesPerRule, MaxTotalSeries       uint64
}

type OfflineMetricRule struct {
	Output, Metric, Function string
	WindowSeconds            int
	Labels                   map[string]string
	GroupBy                  []string
	Cardinality              map[string]uint64
}

type OfflineMetricPolicyRequest struct {
	Environment     string
	ClusterID       int64
	SourceID        string
	IntervalSeconds int
	Rules           []OfflineMetricRule
}

type OfflineMetricPolicy struct {
	PreviewOnly          bool
	EstimatedTotalSeries uint64
	RecordingRulesYAML   string
	ExternalLabelsYAML   string
}

type offlineRecordingRule struct {
	Record string            `yaml:"record"`
	Expr   string            `yaml:"expr"`
	Labels map[string]string `yaml:"labels"`
}

type offlineRuleGroup struct {
	Name     string                 `yaml:"name"`
	Interval string                 `yaml:"interval"`
	Limit    uint64                 `yaml:"limit"`
	Rules    []offlineRecordingRule `yaml:"rules"`
}

var offlineRuleName = regexp.MustCompile(`^matrix_offline:[a-zA-Z_][a-zA-Z0-9_:]{0,110}$`)
var disallowedRuleDimension = map[string]bool{"user_id": true, "request_id": true, "trace_id": true, "span_id": true, "session_id": true, "uid": true, "url": true, "path": true}

// RenderOfflineMetricPolicy emits a common Prometheus/vmalert recording-rule
// preview and a Prometheus external_labels fragment without endpoints or secrets.
func RenderOfflineMetricPolicy(access OfflineMetricAccess, req OfflineMetricPolicyRequest, budget OfflineMetricBudget) (OfflineMetricPolicy, error) {
	if !offlineLabelValue(access.Tenant) || !offlineLabelValue(req.Environment) || !offlineLabelValue(req.SourceID) || req.ClusterID < 1 || len(access.Bindings) > 4096 || req.IntervalSeconds < 15 || req.IntervalSeconds > 3600 ||
		budget.MaxRules < 1 || budget.MaxRules > 100 || budget.MaxLabels < 0 || budget.MaxLabels > 12 || budget.MaxValuesPerLabel < 1 || budget.MaxSeriesPerRule < 1 || budget.MaxTotalSeries < 1 || len(req.Rules) == 0 || len(req.Rules) > budget.MaxRules {
		return OfflineMetricPolicy{}, errors.New("invalid offline metrics policy or rule budget")
	}
	var bind OfflineMetricBinding
	for _, b := range access.Bindings {
		if b.SourceID != req.SourceID {
			continue
		}
		if !validOfflineBinding(b) {
			return OfflineMetricPolicy{}, errors.New("invalid offline metrics source binding")
		}
		if b.ClusterID == req.ClusterID && b.Environment == req.Environment {
			if bind.SourceID != "" {
				return OfflineMetricPolicy{}, errors.New("ambiguous metrics policy partition")
			}
			bind = b
		}
	}
	if bind.SourceID == "" || !bind.ClusterWide {
		return OfflineMetricPolicy{}, errors.New("metrics policy partition is not authorized or unavailable")
	}
	for _, b := range access.Bindings {
		if b.SourceID != bind.SourceID || (b.Environment == bind.Environment && b.ClusterID == bind.ClusterID) {
			continue
		}
		if b.Backend != bind.Backend || b.TenantValue != bind.TenantValue || (b.EnvironmentValue == bind.EnvironmentValue && b.ClusterValue == bind.ClusterValue) {
			return OfflineMetricPolicy{}, errors.New("inconsistent or aliased metrics policy partition")
		}
	}
	owned := scopeMetricsLabels(bind)
	group := offlineRuleGroup{Name: "matrix_offline_preview", Interval: strconv.Itoa(req.IntervalSeconds) + "s", Limit: budget.MaxSeriesPerRule}
	used := map[string]bool{}
	var estimated uint64
	for _, rule := range req.Rules {
		if !offlineRuleName.MatchString(rule.Output) || strings.HasPrefix(rule.Metric, "matrix_offline:") || used[rule.Output] {
			return OfflineMetricPolicy{}, errors.New("invalid or duplicate recording rule name")
		}
		used[rule.Output] = true
		q, err := offlineMetricExpression(rule.Metric, rule.Function, rule.WindowSeconds, owned, rule.Labels)
		if err != nil {
			return OfflineMetricPolicy{}, err
		}
		dims := slices.Clone(rule.GroupBy)
		slices.Sort(dims)
		if len(dims) > budget.MaxLabels || len(rule.Cardinality) != len(dims) {
			return OfflineMetricPolicy{}, errors.New("invalid recording rule dimensions or cardinality declarations")
		}
		series := uint64(1)
		for i, label := range dims {
			n := rule.Cardinality[label]
			if !offlineLabelName.MatchString(label) || strings.HasPrefix(label, "__") || offlineMetricReserved[label] || disallowedRuleDimension[label] || (i > 0 && dims[i-1] == label) || n < 1 || n > uint64(budget.MaxValuesPerLabel) || series > budget.MaxSeriesPerRule/n {
				return OfflineMetricPolicy{}, errors.New("recording rule label or series budget exceeded")
			}
			series *= n
		}
		if series > budget.MaxTotalSeries-estimated {
			return OfflineMetricPolicy{}, errors.New("total recording rule series budget exceeded")
		}
		estimated += series
		expr := "sum(" + q + ")"
		if len(dims) > 0 {
			expr = "sum by (" + strings.Join(dims, ",") + ") (" + q + ")"
		}
		if len(expr) > maxOfflineMetricQuery {
			return OfflineMetricPolicy{}, errors.New("recording rule expression length exceeded")
		}
		group.Rules = append(group.Rules, offlineRecordingRule{rule.Output, expr, owned})
	}
	slices.SortFunc(group.Rules, func(a, b offlineRecordingRule) int { return strings.Compare(a.Record, b.Record) })
	rules, err := yaml.Marshal(struct {
		Groups []offlineRuleGroup `yaml:"groups"`
	}{[]offlineRuleGroup{group}})
	if err != nil {
		return OfflineMetricPolicy{}, err
	}
	// External labels are safe to preview only for a uniquely bound local source;
	// a synthetic shared store is not itself a scrape configuration.
	var external []byte
	if bind.Backend == "prometheus" {
		for _, b := range access.Bindings {
			if b.SourceID == bind.SourceID && (b.Environment != bind.Environment || b.ClusterID != bind.ClusterID) {
				return OfflineMetricPolicy{}, errors.New("external label preview requires a single local partition")
			}
		}
		external, err = yaml.Marshal(map[string]any{"global": map[string]any{"external_labels": owned}})
		if err != nil {
			return OfflineMetricPolicy{}, err
		}
	}
	return OfflineMetricPolicy{true, estimated, string(rules), string(external)}, nil
}
