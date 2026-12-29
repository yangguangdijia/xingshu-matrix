package observability

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

const maxOfflineTraceBytes = 8 << 20
const maxOfflineTraceSpans = 20000

// OfflineTraceScope is bound by the trusted fixture caller, never by telemetry.
// The caller must resolve current trace and CMDB permissions before providing
// visible scopes or CMDB mappings. No HTTP or production caller is registered.
type OfflineTraceScope struct{ Tenant, Environment, Cluster, Namespace string }

type OfflineTraceInput struct {
	Tenant  string
	Format  string // jaeger, tempo, or otlp; the latter two use the existing trace-detail JSON shape.
	TraceID string // For tempo and otlp, identifies the single trace in Payload.
	Payload []byte
}

type OfflineTraceWindow struct{ Start, End time.Time }

type ProjectedService struct {
	Environment string `json:"env"`
	Cluster     string `json:"cluster"`
	Namespace   string `json:"namespace"`
	Name        string `json:"service"`
}

type offlineSpanMetadata struct {
	kind, traceID, parentID, parentTraceID                     string
	invalidParent, invalidTime, invalidResource, scopeOverride bool
	resource                                                   map[string]string
}

func (m *offlineSpanMetadata) checkSpanTag(key, value string) {
	switch key {
	case "deployment.environment.name", "deployment.environment", "k8s.cluster.name", "k8s.namespace.name":
		if m.resource[key] != value {
			m.scopeOverride = true
		}
	}
}

func (m *offlineSpanMetadata) setResourceTag(key string, raw any) {
	switch key {
	case "deployment.environment.name", "deployment.environment", "k8s.cluster.name", "k8s.namespace.name", "service.name":
	default:
		return
	}
	value, ok := raw.(string)
	if m.resource == nil {
		m.resource = make(map[string]string)
	}
	if old, exists := m.resource[key]; !ok || (exists && old != value) {
		m.invalidResource = true
	}
	m.resource[key] = value
}

func (m *offlineSpanMetadata) setParent(id, traceID string) {
	if id == "" || (m.parentID != "" && (m.parentID != id || m.parentTraceID != traceID)) {
		m.invalidParent = true
		return
	}
	m.parentID, m.parentTraceID = id, traceID
}

type projectionSpan struct {
	service                         ProjectedService
	traceID, spanID, parentID, kind string
	start                           time.Time
	durationUs                      int64
	failed, invalidParent           bool
}

type projectionSpanID struct{ trace, span string }

type projectionEntry struct {
	span                 projectionSpan
	conflicted, inWindow bool
}

// ProjectOfflineTraces reduces only already authorized synthetic spans. Hidden
// spans are excluded before deduplication, graph construction and metrics.
func ProjectOfflineTraces(visible []OfflineTraceScope, window OfflineTraceWindow, inputs []OfflineTraceInput, bindings []OfflineCMDBBinding) (OfflineTraceProjection, error) {
	if window.Start.IsZero() || window.End.IsZero() || !window.End.After(window.Start) {
		return OfflineTraceProjection{}, errors.New("invalid offline trace window")
	}
	if len(visible) == 0 || len(visible) > 4096 || len(inputs) > 4096 || len(bindings) > 20000 {
		return OfflineTraceProjection{}, errors.New("invalid offline trace projection size")
	}
	tenant := visible[0].Tenant
	scopes := make(map[OfflineTraceScope]bool, len(visible))
	for _, s := range visible {
		if s.Tenant != tenant || !projectionToken(s.Tenant) || !projectionToken(s.Environment) || !projectionToken(s.Cluster) || !projectionToken(s.Namespace) {
			return OfflineTraceProjection{}, errors.New("invalid or mixed tenant scope")
		}
		scopes[s] = true
	}
	entries := make(map[projectionSpanID]projectionEntry)
	size, n := 0, 0
	for _, in := range inputs {
		if in.Tenant != tenant {
			continue
		}
		size += len(in.Payload)
		if size > maxOfflineTraceBytes {
			return OfflineTraceProjection{}, errors.New("offline trace payload limit exceeded")
		}
		traces, err := decodeOfflineTraces(in)
		if err != nil {
			return OfflineTraceProjection{}, err
		}
		for _, trace := range traces {
			traceID := canonicalProjectionID(trace.TraceID, 32)
			if traceID == "" {
				continue
			}
			for _, span := range trace.Spans {
				n++
				if n > maxOfflineTraceSpans {
					return OfflineTraceProjection{}, errors.New("offline span limit exceeded")
				}
				normalized, ok := visibleProjectionSpan(tenant, traceID, span, scopes)
				if !ok {
					continue
				}
				k := projectionSpanID{traceID, normalized.spanID}
				inWindow := inOfflineWindow(normalized.start, window)
				if old, exists := entries[k]; exists {
					old.conflicted = old.conflicted || old.span != normalized
					old.inWindow = old.inWindow || inWindow
					entries[k] = old
				} else {
					entries[k] = projectionEntry{span: normalized, inWindow: inWindow}
				}
			}
		}
	}
	return aggregateTraceProjection(tenant, window, entries, bindings), nil
}

func decodeOfflineTraces(in OfflineTraceInput) ([]Trace, error) {
	switch in.Format {
	case "jaeger":
		var envelope struct {
			Data []jaegerTrace `json:"data"`
		}
		if err := json.Unmarshal(in.Payload, &envelope); err != nil || envelope.Data == nil {
			return nil, errors.New("invalid Jaeger trace-detail fixture")
		}
		out := make([]Trace, 0, len(envelope.Data))
		for _, trace := range envelope.Data {
			out = append(out, trace.normalize())
		}
		return out, nil
	case "tempo", "otlp":
		if canonicalProjectionID(in.TraceID, 32) == "" {
			return nil, errors.New("offline OTLP trace detail requires a valid trace ID")
		}
		trace, err := parseOTLPTrace(in.TraceID, in.Payload)
		if err != nil {
			return nil, errors.New("invalid OTLP trace-detail fixture")
		}
		return []Trace{*trace}, nil
	default:
		return nil, errors.New("unsupported offline trace format")
	}
}

func projectionToken(s string) bool {
	return s != "" && s != "*" && len(s) <= 256 && strings.TrimSpace(s) == s && !strings.ContainsAny(s, "\x00\r\n\t")
}

func canonicalProjectionID(s string, width int) string {
	if s == "" || len(s) > width || !traceIDRe.MatchString(s) {
		return ""
	}
	s = strings.TrimLeft(strings.ToLower(s), "0")
	if s == "" {
		return ""
	}
	return strings.Repeat("0", width-len(s)) + s
}

func visibleProjectionSpan(tenant, traceID string, s Span, scopes map[OfflineTraceScope]bool) (projectionSpan, bool) {
	resource := s.offline.resource
	env := resource["deployment.environment.name"]
	legacy := resource["deployment.environment"]
	if env == "" {
		env = legacy
	} else if legacy != "" && legacy != env {
		return projectionSpan{}, false
	}
	cluster, ns := resource["k8s.cluster.name"], resource["k8s.namespace.name"]
	if !scopes[OfflineTraceScope{tenant, env, cluster, ns}] || s.offline.invalidResource || !projectionToken(s.Service) || s.offline.invalidTime || s.DurationUs > int64((24*time.Hour)/time.Microsecond) {
		return projectionSpan{}, false
	}
	if s.offline.scopeOverride {
		return projectionSpan{}, false
	}
	if tag := s.Tags["service.name"]; tag != "" && tag != s.Service {
		return projectionSpan{}, false
	}
	if s.offline.traceID != "" && canonicalProjectionID(s.offline.traceID, 32) != traceID {
		return projectionSpan{}, false
	}
	id := canonicalProjectionID(s.SpanID, 16)
	if id == "" {
		return projectionSpan{}, false
	}
	kind := strings.ToLower(s.offline.kind)
	if kind == "" {
		kind = strings.ToLower(s.Tags["span.kind"])
	}
	switch kind {
	case "2", "span_kind_server":
		kind = "server"
	case "3", "span_kind_client":
		kind = "client"
	}
	failed := s.Error || strings.EqualFold(s.Tags["error"], "true") || strings.EqualFold(s.Tags["otel.status_code"], "ERROR") || serverStatusError(s.Tags["http.response.status_code"]) || serverStatusError(s.Tags["http.status_code"])
	parentTrace := s.offline.parentTraceID
	return projectionSpan{service: ProjectedService{env, cluster, ns, s.Service}, traceID: traceID, spanID: id, parentID: canonicalProjectionID(s.offline.parentID, 16), kind: kind, start: s.Start.UTC().Truncate(time.Microsecond), durationUs: s.DurationUs, failed: failed, invalidParent: s.offline.invalidParent || (parentTrace != "" && canonicalProjectionID(parentTrace, 32) != traceID)}, true
}

func serverStatusError(s string) bool {
	return len(s) == 3 && s[0] == '5' && s[1] >= '0' && s[1] <= '9' && s[2] >= '0' && s[2] <= '9'
}

func compareProjectedServices(a, b ProjectedService) int {
	return cmp.Or(cmp.Compare(a.Environment, b.Environment), cmp.Compare(a.Cluster, b.Cluster), cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
}

func inOfflineWindow(start time.Time, w OfflineTraceWindow) bool {
	return !start.Before(w.Start) && start.Before(w.End)
}

func sortServiceEdges(edges []ProjectedDependency) {
	slices.SortFunc(edges, func(a, b ProjectedDependency) int {
		return cmp.Or(compareProjectedServices(a.From, b.From), compareProjectedServices(a.To, b.To))
	})
}
