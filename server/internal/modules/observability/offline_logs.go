package observability

import (
	"errors"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/modules/cmdb"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const (
	maxOfflineLogRows     = 5000
	maxVisibleLogFixtures = 10000
	maxOfflineLogRange    = 24 * time.Hour
)

var (
	logScopeToken            = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)
	logFixtureIndex          = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,127}$`)
	errOfflineLogScope       = errors.New("offline log scope or resource unavailable")
	ErrOfflineLogUnsupported = errors.New("unsupported offline log backend or operation")
)

// OfflineLogAccess is one trusted, previously authorized synthetic source binding.
// It is not populated from a request or from log labels. Resources are trusted
// CMDB records available to the caller, not a grant to their namespaces.
type OfflineLogAccess struct {
	Tenant, SourceID, Environment string
	ClusterID                     int64
	Backend, Index                string
	ClusterWide                   bool
	Namespaces                    []string
	Resources                     []cmdb.Resource
}

type OfflineLogRequest struct {
	Namespace, ResourceUID string
	From, To               time.Time
	Limit                  int
}

// OfflineLogFixture carries provenance apart from untrusted log contents.
type OfflineLogFixture struct {
	Tenant, SourceID, Environment string
	ClusterID                     int64
	Namespace                     string
	Timestamp                     time.Time
	Level, Service, Host, Message string
}

type OfflineLogPlan struct {
	tenant, sourceID, environment          string
	clusterID                              int64
	backend, index, namespace, resourceUID string
	from, to                               time.Time
	limit                                  int
}

// OfflineLogParameters is an offline-only description, without a host,
// credentials or a transport. Projection does not execute these parameters.
type OfflineLogParameters struct {
	Engine, SourceID, Namespace, ResourceUID string
	Method, Path                             string
	Params                                   url.Values
	Body                                     map[string]any
}

func PlanOfflineLogs(access OfflineLogAccess, req OfflineLogRequest) (OfflineLogPlan, error) {
	if !logScopeToken.MatchString(access.Tenant) || !logScopeToken.MatchString(access.SourceID) ||
		!logScopeToken.MatchString(access.Environment) || access.ClusterID <= 0 {
		return OfflineLogPlan{}, errOfflineLogScope
	}
	switch access.Backend {
	case "loki", "victorialogs":
		if access.Index != "" {
			return OfflineLogPlan{}, errors.New("offline stream backend does not accept an index")
		}
	case "elasticsearch", "opensearch":
		if !logFixtureIndex.MatchString(access.Index) {
			return OfflineLogPlan{}, errors.New("offline search backend requires one concrete synthetic index")
		}
	default:
		return OfflineLogPlan{}, ErrOfflineLogUnsupported
	}
	if req.From.Before(time.Unix(0, 0)) || req.To.After(time.Date(2262, 1, 1, 0, 0, 0, 0, time.UTC)) ||
		!req.From.Before(req.To) || req.To.Sub(req.From) > maxOfflineLogRange {
		return OfflineLogPlan{}, errors.New("invalid offline log time range")
	}
	limit := req.Limit
	if limit == 0 {
		limit = 100
	}
	if limit < 1 || limit > maxOfflineLogRows {
		return OfflineLogPlan{}, errors.New("invalid offline log row limit")
	}
	if req.Namespace != "" && (!rbac.ValidNamespace(req.Namespace) || !offlineLogNamespaceAllowed(access, req.Namespace)) {
		return OfflineLogPlan{}, errOfflineLogScope
	}
	namespace, resourceUID := req.Namespace, ""
	if req.ResourceUID != "" {
		uid, err := uuid.Parse(req.ResourceUID)
		if err != nil || uid == uuid.Nil || uid.String() != req.ResourceUID {
			return OfflineLogPlan{}, errOfflineLogScope
		}
		for _, resource := range access.Resources {
			if resource.UID != req.ResourceUID {
				continue
			}
			ns, ok := resource.ConfirmedLogNamespace(access.Environment, access.ClusterID)
			if !ok || !offlineLogNamespaceAllowed(access, ns) || (req.Namespace != "" && ns != req.Namespace) {
				continue
			}
			if resourceUID != "" {
				return OfflineLogPlan{}, errOfflineLogScope
			}
			namespace, resourceUID = ns, resource.UID
		}
		if resourceUID == "" {
			return OfflineLogPlan{}, errOfflineLogScope
		}
	}
	if namespace == "" && !access.ClusterWide {
		return OfflineLogPlan{}, errOfflineLogScope
	}
	return OfflineLogPlan{
		tenant: access.Tenant, sourceID: access.SourceID, environment: access.Environment, clusterID: access.ClusterID,
		backend: access.Backend, index: access.Index, namespace: namespace, resourceUID: resourceUID,
		from: req.From.UTC(), to: req.To.UTC(), limit: limit,
	}, nil
}

func offlineLogNamespaceAllowed(access OfflineLogAccess, namespace string) bool {
	return access.ClusterWide || slices.Contains(access.Namespaces, namespace)
}

type offlineLogField struct{ key, value string }

func (p OfflineLogPlan) fields() []offlineLogField {
	fields := []offlineLogField{{"tenant", p.tenant}, {"environment", p.environment}, {"cluster_id", strconv.FormatInt(p.clusterID, 10)}}
	if p.namespace != "" {
		fields = append(fields, offlineLogField{"namespace", p.namespace})
	}
	return fields
}

func (p OfflineLogPlan) Parameters() (OfflineLogParameters, error) {
	params := OfflineLogParameters{Engine: p.backend, SourceID: p.sourceID, Namespace: p.namespace, ResourceUID: p.resourceUID}
	switch p.backend {
	case "loki":
		params.Method, params.Path = "GET", "/loki/api/v1/query_range"
		params.Params = url.Values{
			"query": {p.streamSelector()}, "start": {strconv.FormatInt(p.from.UnixNano(), 10)},
			"end": {strconv.FormatInt(p.to.UnixNano(), 10)}, "limit": {strconv.Itoa(p.limit)}, "direction": {"backward"},
		}
	case "victorialogs":
		params.Method, params.Path = "GET", "/select/logsql/query"
		params.Params = url.Values{
			"query": {p.streamSelector()}, "start": {p.from.Format(time.RFC3339Nano)}, "end": {p.to.Format(time.RFC3339Nano)},
			"limit": {strconv.Itoa(p.limit)},
		}
	case "elasticsearch", "opensearch":
		params.Method, params.Path = "POST", "/"+p.index+"/_search"
		params.Body = p.searchBody()
	default:
		return OfflineLogParameters{}, ErrOfflineLogUnsupported
	}
	return params, nil
}

func (p OfflineLogPlan) streamSelector() string {
	selector := "{"
	for i, field := range p.fields() {
		if i > 0 {
			selector += ","
		}
		selector += field.key + "=" + strconv.Quote(field.value)
	}
	return selector + "}"
}

func (p OfflineLogPlan) searchBody() map[string]any {
	const timestamp = "@timestamp"
	filters := []any{map[string]any{"range": map[string]any{timestamp: map[string]any{
		"gte": p.from.Format(time.RFC3339Nano), "lt": p.to.Format(time.RFC3339Nano), "format": "strict_date_optional_time",
	}}}}
	for _, field := range p.fields() {
		filters = append(filters, map[string]any{"term": map[string]string{field.key: field.value}})
	}
	return map[string]any{
		"size": p.limit, "track_total_hits": false,
		"sort":  []any{map[string]any{timestamp: map[string]string{"order": "desc"}}},
		"query": map[string]any{"bool": map[string]any{"filter": filters}},
	}
}

// Project returns a bounded, newest-first slice of visible synthetic rows.
// It never derives totals or ordering from rows outside the selected scope.
func (p OfflineLogPlan) Project(fixtures []OfflineLogFixture) ([]LogRow, error) {
	visible, err := p.visibleIndices(fixtures)
	if err != nil {
		return nil, err
	}
	slices.SortStableFunc(visible, func(i, j int) int {
		return fixtures[j].Timestamp.Compare(fixtures[i].Timestamp)
	})
	rows := make([]LogRow, 0, min(len(visible), p.limit))
	for _, i := range visible[:min(len(visible), p.limit)] {
		row, err := fixtures[i].logRow()
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (p OfflineLogPlan) visibleIndices(fixtures []OfflineLogFixture) ([]int, error) {
	if p.limit == 0 {
		return nil, errOfflineLogScope
	}
	visible := make([]int, 0, min(len(fixtures), p.limit))
	for i, row := range fixtures {
		if !p.visible(row) {
			continue
		}
		if len(visible) >= maxVisibleLogFixtures {
			return nil, errors.New("too many visible synthetic log fixtures")
		}
		visible = append(visible, i)
	}
	return visible, nil
}

func (p OfflineLogPlan) visible(row OfflineLogFixture) bool {
	return row.Tenant == p.tenant && row.SourceID == p.sourceID && row.Environment == p.environment && row.ClusterID == p.clusterID &&
		rbac.ValidNamespace(row.Namespace) && (p.namespace == "" || p.namespace == row.Namespace) &&
		!row.Timestamp.Before(p.from) && row.Timestamp.Before(p.to)
}

func (f OfflineLogFixture) logRow() (LogRow, error) {
	if len(f.Message) > 4096 || len(f.Level) > 256 || len(f.Service) > 256 || len(f.Host) > 256 {
		return LogRow{}, errors.New("synthetic log row exceeds field size limit")
	}
	row := LogRow{TS: f.Timestamp.UTC(), Level: f.Level, Service: f.Service, Host: f.Host, Message: f.Message,
		Labels: map[string]string{"namespace": f.Namespace}}
	fillRow(&row)
	return row, nil
}
