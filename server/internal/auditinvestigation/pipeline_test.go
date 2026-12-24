package auditinvestigation

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
)

var (
	north      = domain("tenant-private", "source-private-a", "cluster-private-a", "red")
	south      = domain("tenant-private", "source-private-b", "cluster-private-b", "red")
	northAlias = domain("tenant-private", "source-private-alias", "cluster-private-a", "red")
	foreign    = domain("tenant-outside", "source-private-a", "cluster-private-a", "red")
	reader     = investigation.Reader{Tenant: north.Origin.Tenant, Subject: "fixture-investigator"}
)

func domain(tenant, source, cluster, ns string) Domain {
	return Domain{Origin: auditmetadata.Origin{Tenant: tenant, Source: source, Cluster: cluster}, Namespace: ns}
}

func mapping(by Domain, id string) Mapping {
	return Mapping{Domain: by, ScopeID: id, Stages: []auditmetadata.Stage{auditmetadata.RequestReceived, auditmetadata.ResponseComplete}}
}

func routes() []Mapping {
	return []Mapping{mapping(north, "scope-private-north"), mapping(south, "scope-private-south"),
		mapping(northAlias, "scope-private-north"), mapping(foreign, "scope-private-north")}
}

func row(t *testing.T, by Domain, id string, stage auditmetadata.Stage, at string, code int) auditmetadata.Input {
	t.Helper()
	m := map[string]any{
		"apiVersion": "audit.k8s.io/v1", "kind": "Event", "level": "Metadata", "auditID": id, "stage": stage, "verb": "get",
		"requestReceivedTimestamp": "2026-01-02T10:00:00Z", "stageTimestamp": "2026-01-02T10:" + at + ":00Z",
		"requestURI": "/api/v1/namespaces/" + by.Namespace + "/pods/example", "user": map[string]string{"username": "synthetic-reader"},
		"objectRef": map[string]string{"namespace": by.Namespace, "resource": "pods", "apiVersion": "v1", "name": "example"},
	}
	if stage != auditmetadata.RequestReceived {
		m["responseStatus"] = map[string]int{"code": code}
	}
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return auditmetadata.Input{
		Envelope: auditmetadata.Envelope{Origin: by.Origin, Version: 1}, Shape: auditmetadata.NamespacedResource,
		Namespace: by.Namespace, Event: body,
	}
}

func ref(by Domain, id string, stage auditmetadata.Stage) Ref {
	return Ref{Domain: by, AuditID: id, Stage: stage}
}

func link(owner Domain, a, b Ref, basis ...Ref) Relation {
	return Relation{Owner: owner, Verified: true, From: a, To: b, Basis: basis, RuleVersion: 1, Reason: investigation.ReasonSharedObservation}
}

func prepare(t *testing.T, batches ...SourceBatch) (*Dataset, IntakeStats) {
	t.Helper()
	dataset, stats, err := Prepare(routes(), batches)
	if err != nil {
		t.Fatal(err)
	}
	return dataset, stats
}

func allow(scopes ...string) investigation.ReadAuthorizer {
	return func(_ context.Context, who investigation.Reader, scope investigation.Scope) (bool, error) {
		return who == reader && scope.Tenant == reader.Tenant && slices.Contains(scopes, scope.ID), nil
	}
}

func project(t *testing.T, dataset *Dataset, grant investigation.ReadAuthorizer, links []Relation, p investigation.PageRequest) investigation.Page {
	t.Helper()
	page, err := dataset.Project(context.Background(), reader, grant, links, p)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func wire(t *testing.T, page investigation.Page) string {
	t.Helper()
	body, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestPipelineFullLocalAndNextReadRevocation(t *testing.T) {
	complete, received := auditmetadata.ResponseComplete, auditmetadata.RequestReceived
	a := row(t, north, "request-private", received, "00", 0)
	ac := row(t, north, "request-private", complete, "02", 200)
	b := row(t, south, "request-private", complete, "08", 404)
	alias := row(t, northAlias, "request-private", complete, "04", 200)
	x := row(t, foreign, "request-private", complete, "12", 500)
	dataset, stats := prepare(t, SourceBatch{north, []auditmetadata.Input{a, ac}}, SourceBatch{north, []auditmetadata.Input{ac}},
		SourceBatch{south, []auditmetadata.Input{b}}, SourceBatch{northAlias, []auditmetadata.Input{alias}}, SourceBatch{foreign, []auditmetadata.Input{x}})
	if got := stats.Sources[north]; got.Records != 2 || got.Requests != 1 || got.Replays != 1 {
		t.Fatalf("operator counters should distinguish records and requests: %+v", got)
	}
	all := allow("scope-private-north", "scope-private-south")
	local := allow("scope-private-north")
	noLinks := project(t, dataset, all, nil, investigation.PageRequest{})
	if noLinks.Total != 4 {
		t.Fatalf("same ID, namespace and object cannot imply a relation: %s", wire(t, noLinks))
	}

	left, right := ref(north, "request-private", complete), ref(south, "request-private", complete)
	links := []Relation{
		link(north, left, right, ref(north, "request-private", received), right),
		link(north, left, ref(foreign, "request-private", complete), left),
	}
	unverified := link(north, left, ref(northAlias, "request-private", complete), left)
	unverified.Verified = false
	links = append(links, unverified)
	full := project(t, dataset, all, links, investigation.PageRequest{})
	if full.Total != 2 || full.Incidents[0].EvidenceCount != 3 || full.Incidents[0].ScopeCount != 2 ||
		full.Incidents[0].Status != investigation.SignalNeedsReview ||
		!reflect.DeepEqual(full.Incidents[0].Relations, []investigation.RelationView{{Left: 2, Right: 3, Basis: []int{1, 3}, RuleVersion: 1, Reason: investigation.ReasonSharedObservation}}) {
		t.Fatalf("authorized cross-scope chain: %s", wire(t, full))
	}
	localPage := project(t, dataset, local, links, investigation.PageRequest{})
	if localPage.Total != 3 || localPage.Incidents[0].Status != investigation.SignalObserved || len(localPage.Incidents[0].Relations) != 0 {
		t.Fatalf("local chain or alias identity lost: %s", wire(t, localPage))
	}
	active := all
	grant := func(ctx context.Context, who investigation.Reader, scope investigation.Scope) (bool, error) {
		return active(ctx, who, scope)
	}
	if got := project(t, dataset, grant, links, investigation.PageRequest{}); wire(t, got) != wire(t, full) {
		t.Fatal("initial full view differs")
	}
	active = local
	if got := project(t, dataset, grant, links, investigation.PageRequest{}); wire(t, got) != wire(t, localPage) {
		t.Fatal("next read did not recheck revoked scope")
	}
	disallowed := func(context.Context, investigation.Reader, investigation.Scope) (bool, error) {
		return true, errors.New("private policy error")
	}
	for _, read := range []investigation.ReadAuthorizer{nil, disallowed} {
		if got := project(t, dataset, read, links, investigation.PageRequest{}); wire(t, got) != `{"incidents":[],"total":0,"has_more":false}` {
			t.Fatal("positive authorization not required")
		}
	}
	for _, p := range []investigation.Page{full, localPage} {
		for _, hidden := range []string{"tenant-private", "tenant-outside", "source-private", "cluster-private", "scope-private", "request-private", "synthetic-reader", "replay", "conflict", "unbound"} {
			if strings.Contains(wire(t, p), hidden) {
				t.Fatalf("operator metadata or source identity in investigation result: %q", hidden)
			}
		}
	}
}

func TestPipelineHiddenBridgeAndIntakeConflictsDoNotChangeLocalPage(t *testing.T) {
	stage := auditmetadata.ResponseComplete
	a := row(t, north, "same", stage, "02", 200)
	z := row(t, north, "z", stage, "04", 200)
	b := row(t, south, "same", stage, "12", 404)
	bConflict := row(t, south, "same", stage, "15", 500)
	quiet, _ := prepare(t, SourceBatch{north, []auditmetadata.Input{z, a}})
	withHidden, _ := prepare(t, SourceBatch{north, []auditmetadata.Input{a, z}}, SourceBatch{south, []auditmetadata.Input{b}})
	conflicted, ops := prepare(t, SourceBatch{north, []auditmetadata.Input{z, a}}, SourceBatch{south, []auditmetadata.Input{b, bConflict}})
	unsupported := b
	unsupported.Shape = auditmetadata.ListRequest
	unsupported.Event = []byte(`{"apiVersion":"audit.k8s.io/v1","kind":"Event","level":"Metadata","auditID":"same","stage":"ResponseComplete","verb":"list","requestReceivedTimestamp":"2026-01-02T10:00:00Z","stageTimestamp":"2026-01-02T10:12:00Z","responseStatus":{"code":200}}`)
	shapeConflict, shapeOps := prepare(t, SourceBatch{north, []auditmetadata.Input{z, a}}, SourceBatch{south, []auditmetadata.Input{b, unsupported}})
	if ops.Sources[south].ConflictingKeys != 1 || ops.Sources[south].Records != 0 || ops.Sources[north].Records != 2 ||
		shapeOps.Sources[south].ShapeConflictingKeys != 1 || shapeOps.Sources[south].Records != 0 || shapeOps.Sources[north].Records != 2 {
		t.Fatalf("wrong intake separation: %+v, shape %+v", ops, shapeOps)
	}
	left, other, hidden := ref(north, "same", stage), ref(north, "z", stage), ref(south, "same", stage)
	links := []Relation{link(north, left, hidden, left, hidden), link(north, hidden, other, hidden, other),
		link(north, left, other, hidden), link(south, left, other, left, other), link(north, left, other)}
	for _, p := range []investigation.PageRequest{{}, {Limit: 1}, {Offset: 1, Limit: 1}, {Offset: 2, Limit: 1}} {
		before := wire(t, project(t, quiet, allow("scope-private-north"), nil, p))
		for _, dataset := range []*Dataset{withHidden, conflicted, shapeConflict} {
			after := wire(t, project(t, dataset, allow("scope-private-north"), links, p))
			if after != before {
				t.Fatalf("hidden evidence or basis changed local page %+v: %s vs %s", p, before, after)
			}
		}
	}
	full := project(t, withHidden, allow("scope-private-north", "scope-private-south"), links[:3], investigation.PageRequest{})
	if full.Total != 1 || full.Incidents[0].EvidenceCount != 3 {
		t.Fatalf("explicit visible bridge lost: %s", wire(t, full))
	}
	for _, data := range []*Dataset{conflicted, shapeConflict} {
		broken := project(t, data, allow("scope-private-north", "scope-private-south"), links[:3], investigation.PageRequest{})
		if broken.Total != 2 || len(broken.Incidents[0].Relations)+len(broken.Incidents[1].Relations) != 0 {
			t.Fatalf("conflicted evidence still usable as basis: %s", wire(t, broken))
		}
	}
}

func TestPipelineRejectsMappingAmbiguityAndUnroutedRows(t *testing.T) {
	otherNamespace := north
	otherNamespace.Namespace = "blue"
	for _, ms := range [][]Mapping{
		{mapping(north, "same"), mapping(south, "same")},
		{mapping(north, "left"), mapping(northAlias, "right")},
		{mapping(north, "left"), mapping(otherNamespace, "right")},
		{mapping(north, "*")},
		{mapping(north, "left"), mapping(north, "left")},
		{mapping(domain("tenant-private", "", "cluster-private-a", "red"), "left")},
	} {
		if _, _, err := Prepare(ms, nil); !errors.Is(err, ErrInvalidMapping) {
			t.Fatalf("ambiguous mapping accepted: %+v, %v", ms, err)
		}
	}
	stage := auditmetadata.ResponseComplete
	valid := row(t, north, "same", stage, "02", 200)
	wrongDomain := row(t, south, "same", stage, "10", 500)
	wrongNS := row(t, north, "same", stage, "11", 500)
	wrongNS.Namespace = "blue"
	bogus := SourceBatch{otherNamespace, []auditmetadata.Input{valid}}
	data, stats := prepare(t, bogus, SourceBatch{north, []auditmetadata.Input{valid, wrongDomain, wrongNS}})
	if stats.RejectedBatches != 1 || stats.RejectedRows != 3 || stats.Sources[north].Records != 1 {
		t.Fatalf("trusted mapping did not keep unrouted data away from admitted key: %+v", stats)
	}
	got := project(t, data, allow("scope-private-north", "scope-private-south"), []Relation{
		link(otherNamespace, ref(north, "same", stage), ref(south, "same", stage), ref(north, "same", stage)),
	}, investigation.PageRequest{})
	if got.Total != 1 || got.Incidents[0].Status != investigation.SignalObserved || len(got.Incidents[0].Relations) != 0 {
		t.Fatalf("unrouted rows appeared or suppressed local data: %s", wire(t, got))
	}
}
