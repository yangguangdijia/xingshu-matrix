package observability

import (
	"cmp"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const (
	maxOfflineMetricPartitions = 64
	maxOfflineMetricPoints     = 11000
	maxOfflineMetricQuery      = 8192
)

var offlineMetricName = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]{0,127}$`)
var offlineLabelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]{0,63}$`)
var offlineMetricReserved = map[string]bool{"tenant": true, "environment": true, "cluster": true, "namespace": true, "instance": true, "pod": true}

// OfflineMetricAccess is supplied by the caller's trusted, resolved grant and
// datasource bindings, never by query labels. No request routes consume it.
// A binding grants one backend partition; duplicate or aliased partitions fail closed.
type OfflineMetricAccess struct {
	Tenant   string
	Bindings []OfflineMetricBinding
	Anchors  []OfflineMetricAnchor
}

type OfflineMetricBinding struct {
	SourceID    string
	Backend     string // prometheus or victoriametrics
	Environment string
	ClusterID   int64
	// ClusterWide means the caller independently verified a cluster-wide metrics grant.
	// An anchor under a namespace-only grant must not widen access to host or other series.
	ClusterWide                                 bool
	TenantValue, EnvironmentValue, ClusterValue string
	Namespaces                                  []string // exact grants when ClusterWide is false
}

type OfflineMetricAnchor struct {
	Tenant, Environment string
	ClusterID           int64
	UID, Kind           string // host or pod; only confirmed CMDB identities may be supplied
	IP, Namespace, Pod  string
	Port                uint16
}

type OfflineMetricRequest struct {
	Environment   string
	ClusterIDs    []int64
	ResourceUID   string
	Metric        string
	Function      string // empty, rate, increase, or avg_over_time
	WindowSeconds int
	Labels        map[string]string // exact, non-owned matchers only
	Start, End    time.Time
	Step          time.Duration
}

type OfflineMetricPlan struct {
	SourceID    string    `json:"source_id"`
	Backend     string    `json:"backend"`
	Environment string    `json:"env"`
	ClusterID   int64     `json:"cluster_id"`
	Query       string    `json:"query"`
	Start       time.Time `json:"start"`
	End         time.Time `json:"end"`
	StepSeconds int64     `json:"step_seconds"`
}

// PlanOfflineMetrics renders a deliberately small common PromQL subset. Plans
// are evaluated separately per authorized partition; there is no global union.
func PlanOfflineMetrics(access OfflineMetricAccess, req OfflineMetricRequest) ([]OfflineMetricPlan, error) {
	if !offlineLabelValue(access.Tenant) || !offlineLabelValue(req.Environment) || len(req.ClusterIDs) == 0 || len(req.ClusterIDs) > maxOfflineMetricPartitions || len(access.Bindings) > 4096 || len(access.Anchors) > 20000 {
		return nil, errors.New("invalid offline metrics scope")
	}
	if req.Start.IsZero() || req.End.IsZero() || !req.End.After(req.Start) || req.End.Sub(req.Start) > 31*24*time.Hour || req.Start.Nanosecond() != 0 || req.End.Nanosecond() != 0 || req.Step < time.Second || req.Step%time.Second != 0 || req.End.Sub(req.Start)/req.Step+1 > maxOfflineMetricPoints {
		return nil, errors.New("invalid offline metrics range or point budget")
	}
	byCluster := make(map[int64]map[string]OfflineMetricBinding)
	type partition struct{ source, tenant, env, cluster string }
	type sourceLabels struct{ backend, tenant string }
	owner := make(map[partition]OfflineMetricBinding)
	sources := make(map[string]sourceLabels)
	for _, b := range access.Bindings {
		if !validOfflineBinding(b) {
			return nil, errors.New("invalid offline metrics binding")
		}
		oldSource, exists := sources[b.SourceID]
		identity := sourceLabels{b.Backend, b.TenantValue}
		if exists && oldSource != identity {
			return nil, errors.New("inconsistent offline metrics source binding")
		}
		sources[b.SourceID] = identity
		p := partition{b.SourceID, b.TenantValue, b.EnvironmentValue, b.ClusterValue}
		if _, exists := owner[p]; exists {
			return nil, errors.New("duplicate or aliased offline metrics partition")
		}
		owner[p] = b
		if b.Environment != req.Environment {
			continue
		}
		if byCluster[b.ClusterID] == nil {
			byCluster[b.ClusterID] = map[string]OfflineMetricBinding{}
		}
		if _, ok := byCluster[b.ClusterID][b.Backend]; ok {
			return nil, errors.New("ambiguous metrics backend for cluster")
		}
		byCluster[b.ClusterID][b.Backend] = b
	}
	var anchor *OfflineMetricAnchor
	if req.ResourceUID != "" {
		if len(req.ClusterIDs) != 1 {
			return nil, errors.New("resource anchor requires one cluster")
		}
		var err error
		anchor, err = resolveOfflineAnchor(access, req)
		if err != nil {
			return nil, err
		}
	}
	plans := make([]OfflineMetricPlan, 0, len(req.ClusterIDs))
	seen := make(map[int64]bool)
	for _, id := range req.ClusterIDs {
		if id < 1 || seen[id] {
			return nil, errors.New("invalid or duplicate metrics cluster")
		}
		seen[id] = true
		b, ok := byCluster[id]["prometheus"]
		if !ok {
			b, ok = byCluster[id]["victoriametrics"]
		}
		if len(req.ClusterIDs) > 1 {
			b, ok = byCluster[id]["victoriametrics"]
		}
		if !ok || (!b.ClusterWide && (anchor == nil || anchor.Kind != "pod" || !slices.Contains(b.Namespaces, anchor.Namespace))) {
			return nil, errors.New("metrics partition is not authorized or unavailable")
		}
		labels := scopeMetricsLabels(b)
		if anchor != nil {
			switch anchor.Kind {
			case "host":
				addr, err := netip.ParseAddr(anchor.IP)
				if err != nil || addr.Zone() != "" || anchor.Port == 0 {
					return nil, errors.New("invalid metrics host anchor")
				}
				labels["instance"] = net.JoinHostPort(addr.Unmap().String(), strconv.Itoa(int(anchor.Port)))
			case "pod":
				if !rbac.ValidNamespace(anchor.Namespace) || len(anchor.Pod) > 253 || !offlinePodName(anchor.Pod) {
					return nil, errors.New("invalid metrics pod anchor")
				}
				labels["namespace"], labels["pod"] = anchor.Namespace, anchor.Pod
			default:
				return nil, errors.New("unsupported offline metrics resource anchor")
			}
		}
		q, err := offlineMetricExpression(req.Metric, req.Function, req.WindowSeconds, labels, req.Labels)
		if err != nil {
			return nil, err
		}
		plans = append(plans, OfflineMetricPlan{b.SourceID, b.Backend, b.Environment, b.ClusterID, q, req.Start.UTC(), req.End.UTC(), int64(req.Step / time.Second)})
	}
	slices.SortFunc(plans, func(a, b OfflineMetricPlan) int { return cmp.Compare(a.ClusterID, b.ClusterID) })
	return plans, nil
}

func validOfflineBinding(b OfflineMetricBinding) bool {
	return (b.Backend == "prometheus" || b.Backend == "victoriametrics") && b.ClusterID > 0 && offlineLabelValue(b.SourceID) && offlineLabelValue(b.Environment) && offlineLabelValue(b.TenantValue) && offlineLabelValue(b.EnvironmentValue) && offlineLabelValue(b.ClusterValue)
}

func scopeMetricsLabels(b OfflineMetricBinding) map[string]string {
	return map[string]string{"tenant": b.TenantValue, "environment": b.EnvironmentValue, "cluster": b.ClusterValue}
}

func resolveOfflineAnchor(access OfflineMetricAccess, req OfflineMetricRequest) (*OfflineMetricAnchor, error) {
	uid, err := uuid.Parse(req.ResourceUID)
	if err != nil || uid == uuid.Nil {
		return nil, errors.New("invalid metrics resource uid")
	}
	var match *OfflineMetricAnchor
	for i := range access.Anchors {
		a := &access.Anchors[i]
		candidate, err := uuid.Parse(a.UID)
		if err != nil || candidate != uid || a.Tenant != access.Tenant || a.Environment != req.Environment || a.ClusterID != req.ClusterIDs[0] {
			continue
		}
		if match != nil {
			return nil, errors.New("ambiguous offline metrics resource anchor")
		}
		match = a
	}
	if match == nil {
		return nil, errors.New("metrics resource anchor is not authorized or unavailable")
	}
	return match, nil
}

func offlinePodName(name string) bool {
	for _, part := range strings.Split(name, ".") {
		if !rbac.ValidNamespace(part) {
			return false
		}
	}
	return true
}

func offlineLabelValue(value string) bool {
	return value != "" && value != "*" && len(value) <= 256 && utf8.ValidString(value) && !strings.ContainsFunc(value, unicode.IsControl)
}

func offlineMetricExpression(metric, fn string, window int, owned, user map[string]string) (string, error) {
	if !offlineMetricName.MatchString(metric) || strings.HasPrefix(metric, "__") || len(user) > 16 {
		return "", errors.New("invalid metric or too many filters")
	}
	labels := make(map[string]string, len(owned)+len(user))
	for k, v := range owned {
		labels[k] = v
	}
	for k, v := range user {
		if !offlineLabelName.MatchString(k) || strings.HasPrefix(k, "__") || offlineMetricReserved[k] || !offlineLabelValue(v) {
			return "", errors.New("invalid or protected metrics label filter")
		}
		labels[k] = v
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+strconv.Quote(labels[k]))
	}
	q := `{__name__=` + strconv.Quote(metric) + `,` + strings.Join(parts, ",") + `}`
	switch fn {
	case "":
		if window != 0 {
			return "", errors.New("lookback requires an allowed range function")
		}
	case "rate", "increase", "avg_over_time":
		if window < 1 || window > 86400 {
			return "", errors.New("invalid metrics lookback")
		}
		q = fn + "(" + q + "[" + strconv.Itoa(window) + "s])"
	default:
		return "", errors.New("unsupported offline PromQL function")
	}
	if len(q) > maxOfflineMetricQuery {
		return "", errors.New("offline PromQL length exceeded")
	}
	return q, nil
}
