package observability

import (
	"cmp"
	"slices"

	"github.com/google/uuid"
)

type SampleRED struct {
	Requests                int     `json:"requests"`
	Errors                  int     `json:"errors"`
	DurationSamples         int     `json:"duration_samples"`
	DurationSumUs           uint64  `json:"duration_sum_us"`
	P95Us                   int64   `json:"p95_us"`
	SampleRequestsPerSecond float64 `json:"sample_requests_per_second"`
	ErrorFraction           float64 `json:"error_fraction"`
}

type ProjectedServiceRED struct {
	Service ProjectedService `json:"service"`
	RED     SampleRED        `json:"red"`
}
type ProjectedDependency struct {
	From ProjectedService `json:"from"`
	To   ProjectedService `json:"to"`
	RED  SampleRED        `json:"red"`
}

// OfflineCMDBBinding is a caller-authorized, confirmed app_service identity.
// An explicit binding is required; equal display names alone prove nothing.
type OfflineCMDBBinding struct {
	Tenant  string
	Service ProjectedService
	UID     string
}
type OfflineCMDBCandidate struct {
	FromUID  string `json:"from_uid"`
	ToUID    string `json:"to_uid"`
	Type     string `json:"type"`
	Source   string `json:"source"`
	Inferred bool   `json:"inferred"`
	Samples  int    `json:"samples"`
}
type OfflineTraceProjection struct {
	Window           OfflineTraceWindow     `json:"window"`
	SampleOnly       bool                   `json:"sample_only"`
	ConflictingSpans int                    `json:"conflicting_visible_spans"`
	Services         []ProjectedServiceRED  `json:"services"`
	Dependencies     []ProjectedDependency  `json:"dependencies"`
	CMDBCandidates   []OfflineCMDBCandidate `json:"cmdb_candidates"`
}

type redAccumulator struct {
	errors    int
	durations []int64
	sum       uint64
}

func (r *redAccumulator) add(span projectionSpan) {
	if span.failed {
		r.errors++
	}
	r.durations = append(r.durations, span.durationUs)
	r.sum += uint64(span.durationUs)
}

func (r *redAccumulator) summarize(windowSeconds float64) SampleRED {
	n := len(r.durations)
	slices.Sort(r.durations)
	// Nearest rank over the deduplicated server spans, not averages of percentiles.
	return SampleRED{Requests: n, Errors: r.errors, DurationSamples: n, DurationSumUs: r.sum, P95Us: r.durations[(95*n+99)/100-1], SampleRequestsPerSecond: float64(n) / windowSeconds, ErrorFraction: float64(r.errors) / float64(n)}
}

func accumulator[K comparable](byKey map[K]*redAccumulator, key K) *redAccumulator {
	if byKey[key] == nil {
		byKey[key] = new(redAccumulator)
	}
	return byKey[key]
}

func aggregateTraceProjection(tenant string, window OfflineTraceWindow, entries map[projectionSpanID]projectionEntry, bindings []OfflineCMDBBinding) OfflineTraceProjection {
	out := OfflineTraceProjection{Window: window, SampleOnly: true, Services: []ProjectedServiceRED{}, Dependencies: []ProjectedDependency{}, CMDBCandidates: []OfflineCMDBCandidate{}}
	byService := map[ProjectedService]*redAccumulator{}
	type servicePair struct{ from, to ProjectedService }
	byEdge := map[servicePair]*redAccumulator{}
	for id, entry := range entries {
		child := entry.span
		if !entry.inWindow {
			continue
		}
		if entry.conflicted {
			out.ConflictingSpans++
			continue
		}
		if child.kind != "server" {
			continue
		}
		accumulator(byService, child.service).add(child)
		if child.invalidParent || child.parentID == "" || child.parentID == id.span {
			continue
		}
		parent, found := entries[projectionSpanID{id.trace, child.parentID}]
		if !found || parent.conflicted || parent.span.kind != "client" || parent.span.service == child.service {
			continue
		}
		accumulator(byEdge, servicePair{parent.span.service, child.service}).add(child)
	}
	seconds := window.End.Sub(window.Start).Seconds()
	for s, red := range byService {
		out.Services = append(out.Services, ProjectedServiceRED{s, red.summarize(seconds)})
	}
	for edge, red := range byEdge {
		out.Dependencies = append(out.Dependencies, ProjectedDependency{edge.from, edge.to, red.summarize(seconds)})
	}
	slices.SortFunc(out.Services, func(a, b ProjectedServiceRED) int { return compareProjectedServices(a.Service, b.Service) })
	sortServiceEdges(out.Dependencies)
	out.CMDBCandidates = traceCMDBCandidates(tenant, out.Dependencies, bindings)
	return out
}

func traceCMDBCandidates(tenant string, edges []ProjectedDependency, bindings []OfflineCMDBBinding) []OfflineCMDBCandidate {
	uidByService := map[ProjectedService]string{}
	for _, binding := range bindings {
		if binding.Tenant != tenant {
			continue
		}
		uid, err := uuid.Parse(binding.UID)
		if err != nil || uid == uuid.Nil {
			continue
		}
		normalized := uid.String()
		if previous, ok := uidByService[binding.Service]; ok && previous != normalized {
			uidByService[binding.Service] = ""
			continue
		}
		uidByService[binding.Service] = normalized
	}
	type pair struct{ from, to string }
	samples := map[pair]int{}
	for _, edge := range edges {
		from, to := uidByService[edge.From], uidByService[edge.To]
		if from == "" || to == "" || from == to {
			continue
		}
		samples[pair{from, to}] += edge.RED.Requests
	}
	out := make([]OfflineCMDBCandidate, 0, len(samples))
	for key, n := range samples {
		out = append(out, OfflineCMDBCandidate{key.from, key.to, "depends_on", "trace", true, n})
	}
	slices.SortFunc(out, func(a, b OfflineCMDBCandidate) int {
		return cmp.Or(cmp.Compare(a.FromUID, b.FromUID), cmp.Compare(a.ToUID, b.ToUID))
	})
	return out
}
