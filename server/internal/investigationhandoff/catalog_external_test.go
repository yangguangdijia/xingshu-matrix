package investigationhandoff_test

import (
	"errors"
	"reflect"
	"testing"

	ai "github.com/yangguangdijia/xingshu-matrix/server/internal/auditinvestigation"
	am "github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
	handoff "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationhandoff"
	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

// snapshotRows models a trusted external Store building rows from the Catalog
// passed to its transaction. retired represents retained complete work keys.
func snapshotRows(c handoff.Catalog, retired map[wf.LocalRef]bool) (map[wf.LocalRef]handoff.ScopeBasis, error) {
	rows := make(map[wf.LocalRef]handoff.ScopeBasis)
	for _, item := range c.WorkItems() {
		if retired[item.Work] {
			return nil, wf.ErrConflict
		}
		rows[item.Work] = item.Basis
	}
	return rows, nil
}

func TestExternalStoreCanEnumerateCatalogWorkItems(t *testing.T) {
	tenant := "fixture-tenant"
	base := wf.LocalRef{Tenant: tenant, Scope: "scope-a", WorkID: "local-a"}
	added := wf.LocalRef{Tenant: tenant, Scope: "scope-z", WorkID: "local-z-with-no-evidence"}
	first := ai.Domain{Origin: am.Origin{Tenant: tenant, Source: "source-a", Cluster: "sample-cluster"}, Namespace: "sample-a"}
	empty := ai.Domain{Origin: am.Origin{Tenant: tenant, Source: "source-z", Cluster: "sample-cluster"}, Namespace: "sample-z"}
	audit := ai.Ref{Domain: first, AuditID: "observation-a", Stage: am.ResponseComplete}
	data, _, err := ai.Prepare([]ai.Mapping{
		{Domain: first, ScopeID: base.Scope, Stages: []am.Stage{am.ResponseComplete}},
		{Domain: empty, ScopeID: added.Scope, Stages: []am.Stage{am.ResponseComplete}},
	}, []ai.SourceBatch{{Domain: first, Rows: []am.Input{{Envelope: am.Envelope{Origin: first.Origin, Version: 1}, Shape: am.NamespacedResource, Namespace: first.Namespace, Event: []byte(`{"apiVersion":"audit.k8s.io/v1","kind":"Event","level":"Metadata","auditID":"observation-a","stage":"ResponseComplete","verb":"get","requestReceivedTimestamp":"2026-01-02T10:00:00Z","stageTimestamp":"2026-01-02T10:01:00Z","responseStatus":{"code":200},"objectRef":{"namespace":"sample-a","resource":"pods","apiVersion":"v1"}}`)}}}})
	if err != nil {
		t.Fatal(err)
	}
	catalog, err := handoff.Build(data, wf.CaseRef{Tenant: tenant, CaseID: "case-a"}, 7, 9, []handoff.Selection{
		{Work: added, EvidenceVersion: 11}, {Work: base, EvidenceVersion: 3, Records: []ai.Ref{audit}},
	})
	if err != nil {
		t.Fatal(err)
	}
	expected := []handoff.WorkItem{
		{Work: base, Basis: handoff.ScopeBasis{Version: 3, Evidence: []wf.EvidenceRef{{Scope: "scope-a", ID: "source-a|sample-cluster|sample-a|observation-a|ResponseComplete"}}}},
		{Work: added, Basis: handoff.ScopeBasis{Version: 11}},
	}
	items := catalog.WorkItems()
	if !reflect.DeepEqual(items, expected) {
		t.Fatalf("wrong deterministic catalog work items: %#v", items)
	}
	rows, err := snapshotRows(catalog, nil)
	if err != nil || len(rows) != 2 || !reflect.DeepEqual(rows[base], expected[0].Basis) || !reflect.DeepEqual(rows[added], expected[1].Basis) {
		t.Fatalf("external store could not derive local rows: %#v %v", rows, err)
	}
	if rows, err = snapshotRows(catalog, map[wf.LocalRef]bool{added: true}); !errors.Is(err, wf.ErrConflict) || rows != nil {
		t.Fatalf("retired full key was not observable: %#v %v", rows, err)
	}
	items[0].Basis.Evidence[0].ID = "other"
	items[0].Work.WorkID = "other"
	items[1] = handoff.WorkItem{}
	if got := catalog.WorkItems(); !reflect.DeepEqual(got, expected) {
		t.Fatalf("caller mutated catalog: %#v", got)
	}
}
