package investigation

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var (
	scopeA = Scope{Tenant: "tenant-private-north", ID: "scope-private-red"}
	scopeB = Scope{Tenant: scopeA.Tenant, ID: "scope-private-blue"}
	scopeX = Scope{Tenant: "tenant-private-south", ID: scopeA.ID}
	reader = Reader{Tenant: scopeA.Tenant, Subject: "subject-private-on-call"}
	epoch  = time.Date(2026, 1, 2, 8, 0, 0, 0, time.UTC)
)

func sample(scope Scope, id string, minute int, signal Signal) Evidence {
	return Evidence{
		Key: EvidenceKey{Scope: scope, ID: id}, Classified: true,
		ObservedAt: epoch.Add(time.Duration(minute) * time.Minute), Signal: signal,
	}
}

func permit(scopes ...Scope) ReadAuthorizer {
	return func(_ context.Context, who Reader, scope Scope) (bool, error) {
		return who == reader && slices.Contains(scopes, scope), nil
	}
}

func relation(scope Scope, from, to Evidence, basis ...EvidenceKey) Relation {
	return Relation{
		Scope: scope, Classified: true, From: from.Key, To: to.Key, Basis: basis,
		RuleVersion: 1, Reason: ReasonSharedObservation,
	}
}

func sharedEdge(left, right int, basis ...int) RelationView {
	return RelationView{Left: left, Right: right, Basis: basis, RuleVersion: 1, Reason: ReasonSharedObservation}
}

func project(t *testing.T, evidence []Evidence, relations []Relation, allow ReadAuthorizer, page PageRequest) Page {
	t.Helper()
	got, err := Project(context.Background(), reader, allow, evidence, relations, page)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func wire(t *testing.T, page Page) string {
	t.Helper()
	body, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func TestProjectSameTenantRolesAndNextCallRevocation(t *testing.T) {
	a := sample(scopeA, "source-private-shared", 1, SignalObserved)
	b := sample(scopeB, a.Key.ID, 9, SignalNeedsReview)
	other := sample(scopeA, "source-private-other", 4, SignalObserved)
	foreign := sample(scopeX, a.Key.ID, 30, SignalNeedsReview)
	unknown := sample(scopeA, "source-private-unclassified", 35, SignalNeedsReview)
	unknown.Classified = false
	rows := []Evidence{foreign, unknown, other, b, a}
	links := []Relation{
		relation(scopeA, a, b, a.Key, b.Key),
		relation(scopeA, a, foreign, a.Key, foreign.Key),
		relation(scopeA, a, unknown, a.Key, unknown.Key),
	}
	var checked []Scope
	bAllowed := true
	allow := func(_ context.Context, who Reader, scope Scope) (bool, error) {
		if who != reader || scope.Tenant != reader.Tenant {
			t.Fatalf("wrong authorization input: %#v %#v", who, scope)
		}
		checked = append(checked, scope)
		return scope == scopeA || (scope == scopeB && bAllowed), nil
	}

	full := project(t, rows, links, allow, PageRequest{Limit: 1})
	if len(checked) != 2 || !slices.Contains(checked, scopeA) || !slices.Contains(checked, scopeB) {
		t.Fatalf("expected one check per relevant scope, got %v", checked)
	}
	if full.Total != 2 || !full.HasMore || len(full.Incidents) != 1 {
		t.Fatalf("investigator page: %+v", full)
	}
	chain := full.Incidents[0]
	wantTimeline := []EvidenceView{{ObservedAt: a.ObservedAt, Signal: SignalObserved, ScopeIndex: 1}, {ObservedAt: b.ObservedAt, Signal: SignalNeedsReview, ScopeIndex: 2}}
	if chain.EvidenceCount != 2 || chain.ScopeCount != 2 || chain.Status != SignalNeedsReview ||
		!chain.LastObservedAt.Equal(b.ObservedAt) || !reflect.DeepEqual(chain.Timeline, wantTimeline) ||
		!reflect.DeepEqual(chain.Relations, []RelationView{sharedEdge(1, 2, 1, 2)}) {
		t.Fatalf("investigator chain: %+v", chain)
	}
	local := project(t, rows, links, permit(scopeA), PageRequest{})
	if local.Total != 2 || local.HasMore || len(local.Incidents) != 2 || !local.Incidents[0].LastObservedAt.Equal(other.ObservedAt) {
		t.Fatalf("scope-local ordering: %+v", local)
	}
	item := local.Incidents[1]
	if item.EvidenceCount != 1 || item.ScopeCount != 1 || item.Status != SignalObserved ||
		!item.LastObservedAt.Equal(a.ObservedAt) || len(item.Timeline) != 1 || len(item.Relations) != 0 {
		t.Fatalf("scope-local chain: %+v", item)
	}
	for _, p := range []Page{full, local} {
		for _, hidden := range []string{reader.Tenant, reader.Subject, scopeA.ID, scopeB.ID, scopeX.Tenant, a.Key.ID, other.Key.ID, unknown.Key.ID} {
			if strings.Contains(wire(t, p), hidden) {
				t.Fatalf("serialized private identifier %q: %s", hidden, wire(t, p))
			}
		}
	}
	checked = nil
	bAllowed = false
	revoked := project(t, rows, links, allow, PageRequest{})
	if wire(t, local) != wire(t, revoked) || !slices.Contains(checked, scopeB) {
		t.Fatalf("revoked view did not match a fresh scope-local view: %+v, calls %v", revoked, checked)
	}
}

func TestProjectHiddenChangesDoNotAffectPayloadOrGrouping(t *testing.T) {
	a := sample(scopeA, "a", 1, SignalObserved)
	z := sample(scopeA, "z", 1, SignalNeedsReview)
	y := sample(scopeA, "y", 3, SignalObserved)
	hidden := sample(scopeB, "z", 80, SignalNeedsReview)
	foreign := sample(scopeX, "a", 90, SignalNeedsReview)
	unclassified := sample(scopeA, "local-unknown", 100, SignalNeedsReview)
	unclassified.Classified = false
	visible := []Evidence{a, z, y}
	withHidden := []Evidence{unclassified, z, foreign, y, hidden, a}
	links := []Relation{
		relation(scopeA, a, hidden, a.Key, hidden.Key),
		relation(scopeA, hidden, z, hidden.Key, z.Key),
		relation(scopeA, a, z, a.Key, z.Key, hidden.Key),
		relation(scopeB, a, z, a.Key, z.Key),
		relation(scopeA, a, y, foreign.Key),
		relation(scopeA, z, y, unclassified.Key),
	}
	allow := permit(scopeA)
	changedHidden := hidden
	changedHidden.ObservedAt = epoch
	changedHidden.Signal = SignalObserved
	changedRows := []Evidence{y, changedHidden, a, z}
	changedLinks := []Relation{relation(scopeA, y, z, changedHidden.Key)}
	for _, p := range []PageRequest{{}, {Limit: 1}, {Offset: 1, Limit: 1}, {Offset: 2, Limit: 1}, {Offset: 3, Limit: 1}, {Offset: math.MaxInt, Limit: 1}} {
		before := project(t, visible, nil, allow, p)
		added := project(t, withHidden, links, allow, p)
		changed := project(t, changedRows, changedLinks, allow, p)
		if wire(t, before) != wire(t, added) || wire(t, before) != wire(t, changed) || before.Total != 3 {
			t.Fatalf("hidden changes altered page %v: %s / %s / %s", p, wire(t, before), wire(t, added), wire(t, changed))
		}
	}
	empty := project(t, nil, nil, allow, PageRequest{})
	hiddenOnly := project(t, []Evidence{hidden, foreign, unclassified}, links, allow, PageRequest{})
	if wire(t, empty) != wire(t, hiddenOnly) || wire(t, empty) != `{"incidents":[],"total":0,"has_more":false}` {
		t.Fatalf("different empty state: %s -> %s", wire(t, empty), wire(t, hiddenOnly))
	}
	first := project(t, withHidden, links, allow, PageRequest{Offset: 1, Limit: 1})
	second := project(t, withHidden, links, allow, PageRequest{Offset: 2, Limit: 1})
	if first.Incidents[0].Status != SignalObserved || !first.HasMore || second.Incidents[0].Status != SignalNeedsReview || second.HasMore {
		t.Fatalf("visible tie or page boundary is unstable: %s; %s", wire(t, first), wire(t, second))
	}
	full := project(t, withHidden, links, permit(scopeA, scopeB), PageRequest{})
	wantLinks := []RelationView{sharedEdge(1, 2, 1, 2), sharedEdge(1, 2, 1, 2, 3), sharedEdge(1, 3, 1, 3), sharedEdge(2, 3, 2, 3)}
	if full.Total != 2 || len(full.Incidents) != 2 || full.Incidents[0].EvidenceCount != 3 ||
		!reflect.DeepEqual(full.Incidents[0].Relations, wantLinks) {
		t.Fatalf("authorized shared chain with an authorized proof: %s", wire(t, full))
	}
}

func TestProjectVisibleProofAndSeparateRelationPermission(t *testing.T) {
	a := sample(scopeA, "a", 1, SignalObserved)
	b := sample(scopeA, "b", 2, SignalObserved)
	proof := sample(scopeA, "proof", 3, SignalNeedsReview)
	rows := []Evidence{a, b, proof}
	link := relation(scopeB, a, b, proof.Key)
	local := project(t, rows, nil, permit(scopeA), PageRequest{})
	if got := project(t, rows, []Relation{link}, permit(scopeA), PageRequest{}); wire(t, got) != wire(t, local) || local.Total != 3 {
		t.Fatalf("visible proof substitutes for relation authorization: %s", wire(t, got))
	}
	got := project(t, rows, []Relation{link}, permit(scopeA, scopeB), PageRequest{})
	if got.Total != 1 || got.Incidents[0].EvidenceCount != 3 || got.Incidents[0].ScopeCount != 1 ||
		!reflect.DeepEqual(got.Incidents[0].Relations, []RelationView{sharedEdge(1, 2, 3)}) {
		t.Fatalf("explicit relation grant should reveal proof and not add a non-evidence scope: %s", wire(t, got))
	}
}

func TestProjectDeterministicWithReplaysAndConflicts(t *testing.T) {
	a := sample(scopeA, "a", 12, SignalObserved)
	b := sample(scopeA, "b", 12, SignalNeedsReview)
	collision := sample(scopeA, "conflicted", 7, SignalObserved)
	variant := collision
	variant.Signal = SignalNeedsReview
	replay := a
	replay.ObservedAt = replay.ObservedAt.In(time.FixedZone("fixture", 2*60*60))
	invalid := sample(scopeA, "invalid", 55, "unknown")
	invalidScope := sample(Scope{Tenant: scopeA.Tenant}, "no-scope", 60, SignalNeedsReview)
	invalidTime := sample(scopeA, "bad-time", 5, SignalNeedsReview)
	invalidTime.ObservedAt = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC)
	unclassified := a
	unclassified.Classified = false
	unclassified.Signal = SignalNeedsReview
	rows := []Evidence{invalid, variant, invalidScope, replay, b, collision, a, invalidTime, unclassified, variant}
	unknownRelation := relation(scopeA, a, b, a.Key)
	unknownRelation.Classified = false
	links := []Relation{
		unknownRelation,
		relation(scopeA, a, b),
		relation(scopeA, a, b, invalid.Key),
		relation(scopeA, a, b, collision.Key),
		relation(scopeA, a, collision, a.Key),
		relation(scopeA, a, a, a.Key),
	}
	before := project(t, rows, links, permit(scopeA), PageRequest{})
	if before.Total != 2 {
		t.Fatalf("invalid records, relations or conflicting copies skewed the view: %s", wire(t, before))
	}
	links = append(links, relation(scopeA, a, b, a.Key, b.Key), relation(scopeA, b, a, b.Key, a.Key, b.Key))
	after := project(t, rows, links, permit(scopeA), PageRequest{})
	if after.Total != 1 || after.Incidents[0].EvidenceCount != 2 || after.Incidents[0].ScopeCount != 1 ||
		!reflect.DeepEqual(after.Incidents[0].Relations, []RelationView{sharedEdge(1, 2, 1, 2)}) {
		t.Fatalf("visible replays or duplicate links inflated the chain: %s", wire(t, after))
	}
	slices.Reverse(rows)
	slices.Reverse(links)
	reordered := project(t, rows, links, permit(scopeA), PageRequest{})
	if wire(t, after) != wire(t, reordered) {
		t.Fatalf("input order changed the page: %s -> %s", wire(t, after), wire(t, reordered))
	}
}

func TestProjectAuthorizationErrorsAndCancellationFailClosed(t *testing.T) {
	a := sample(scopeA, "a", 1, SignalObserved)
	b := sample(scopeB, "b", 2, SignalNeedsReview)
	rows := []Evidence{a, b}
	links := []Relation{relation(scopeA, a, b, a.Key, b.Key)}
	failed := func(_ context.Context, _ Reader, scope Scope) (bool, error) {
		if scope == scopeB {
			return true, errors.New("private authorization backend detail")
		}
		return true, nil
	}
	want := project(t, rows, links, permit(scopeA), PageRequest{})
	if got := project(t, rows, links, failed, PageRequest{}); wire(t, got) != wire(t, want) {
		t.Fatalf("authorization error differs from a denial: %s", wire(t, got))
	}
	if got := project(t, rows, links, nil, PageRequest{}); got.Total != 0 || len(got.Incidents) != 0 {
		t.Fatalf("nil authorizer allowed data: %s", wire(t, got))
	}
	invalidReader := Reader{Tenant: reader.Tenant}
	if got, err := Project(context.Background(), invalidReader, func(context.Context, Reader, Scope) (bool, error) {
		t.Fatal("missing subject reached authorizer")
		return true, nil
	}, rows, links, PageRequest{}); err != nil || got.Total != 0 || len(got.Incidents) != 0 {
		t.Fatalf("missing subject failed open: %+v, %v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got, err := Project(ctx, reader, func(_ context.Context, _ Reader, scope Scope) (bool, error) {
		if scope == scopeB {
			cancel()
		}
		return true, nil
	}, rows, links, PageRequest{})
	if !errors.Is(err, context.Canceled) || got.Total != 0 || len(got.Incidents) != 0 || got.HasMore {
		t.Fatalf("canceled call returned data or wrong error: %+v, %v", got, err)
	}
}

func TestProjectPaginationBounds(t *testing.T) {
	rows := make([]Evidence, 105)
	for i := range rows {
		rows[i] = sample(scopeA, fmt.Sprintf("row-%03d", i), i, SignalObserved)
	}
	for _, tc := range []struct {
		request PageRequest
		count   int
		head    int
		more    bool
	}{
		{PageRequest{}, 50, 104, true},
		{PageRequest{Limit: 100}, 100, 104, true},
		{PageRequest{Offset: 100, Limit: 100}, 5, 4, false},
		{PageRequest{Offset: math.MaxInt, Limit: 100}, 0, -1, false},
	} {
		got := project(t, rows, nil, permit(scopeA), tc.request)
		if got.Total != 105 || got.HasMore != tc.more || len(got.Incidents) != tc.count || got.Incidents == nil ||
			(tc.count > 0 && !got.Incidents[0].LastObservedAt.Equal(epoch.Add(time.Duration(tc.head)*time.Minute))) {
			t.Fatalf("page %+v returned wrong boundary: %+v", tc.request, got)
		}
	}
	for _, p := range []PageRequest{{Limit: 101}, {Limit: -1}, {Offset: -1}} {
		got, err := Project(context.Background(), reader, permit(scopeA), rows, nil, p)
		if !errors.Is(err, ErrInvalidPage) || got.Total != 0 || len(got.Incidents) != 0 || got.HasMore {
			t.Fatalf("invalid page %+v returned data or wrong error: %+v, %v", p, got, err)
		}
	}
}
