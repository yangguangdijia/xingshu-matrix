package investigationhandoff

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	ai "github.com/yangguangdijia/xingshu-matrix/server/internal/auditinvestigation"
	am "github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
	iv "github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

var (
	ctx     = context.Background()
	red     = wf.LocalRef{Tenant: "sample-tenant", Scope: "scope-red", WorkID: "work-red"}
	blue    = wf.LocalRef{Tenant: red.Tenant, Scope: "scope-blue", WorkID: "work-blue"}
	green   = wf.LocalRef{Tenant: red.Tenant, Scope: "scope-green", WorkID: "work-green"}
	caseRef = wf.CaseRef{Tenant: red.Tenant, CaseID: "trusted-case"}
	duty    = wf.Actor{Tenant: red.Tenant, Subject: "duty"}
	closer  = wf.Actor{Tenant: red.Tenant, Subject: "closer"}
)

func domain(r wf.LocalRef) ai.Domain {
	return ai.Domain{Origin: am.Origin{Tenant: r.Tenant, Source: "source-" + r.Scope, Cluster: "sample-cluster"}, Namespace: "ns-" + r.Scope}
}
func ref(r wf.LocalRef, id string) ai.Ref {
	return ai.Ref{Domain: domain(r), AuditID: id, Stage: am.ResponseComplete}
}
func corpus(t *testing.T, refs ...ai.Ref) *ai.Dataset {
	t.Helper()
	var mappings []ai.Mapping
	var rows []ai.SourceBatch
	for _, work := range []wf.LocalRef{red, blue, green} {
		d := domain(work)
		mappings = append(mappings, ai.Mapping{Domain: d, ScopeID: work.Scope, Stages: []am.Stage{am.ResponseComplete}})
		batch := ai.SourceBatch{Domain: d}
		for _, r := range refs {
			if r.Domain != d {
				continue
			}
			body, err := json.Marshal(map[string]any{
				"apiVersion": "audit.k8s.io/v1", "kind": "Event", "level": "Metadata", "auditID": r.AuditID, "stage": r.Stage, "verb": "get",
				"requestReceivedTimestamp": "2026-01-02T10:00:00Z", "stageTimestamp": "2026-01-02T10:01:00Z", "responseStatus": map[string]int{"code": 200},
				"objectRef": map[string]string{"namespace": d.Namespace, "resource": "pods", "apiVersion": "v1", "name": "example"},
			})
			if err != nil {
				t.Fatal(err)
			}
			batch.Rows = append(batch.Rows, am.Input{Envelope: am.Envelope{Origin: d.Origin, Version: 1}, Shape: am.NamespacedResource, Namespace: d.Namespace, Event: body})
		}
		rows = append(rows, batch)
	}
	data, _, err := ai.Prepare(mappings, rows)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func build(t *testing.T, d *ai.Dataset, e, blueV uint64, blueIDs ...string) Catalog {
	t.Helper()
	selection := Selection{Work: blue, EvidenceVersion: blueV}
	for _, id := range blueIDs {
		selection.Records = append(selection.Records, ref(blue, id))
	}
	c, err := Build(d, caseRef, e, 1, []Selection{{Work: red, EvidenceVersion: 1, Records: []ai.Ref{ref(red, "shared")}}, selection})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The fixture serializes current grants, basis, CAS, and audit. It is not a
// production store, policy epoch protocol, or durability simulation.
type mock struct {
	mu                                                     sync.Mutex
	catalog                                                Catalog
	current                                                wf.GlobalState
	local                                                  map[wf.LocalRef]wf.LocalState
	redGrant, blueGrant, greenGrant, closeGrant, failAudit bool
	localAudit                                             []LocalEvidenceEvent
	globalAudit                                            []wf.GlobalEvent
}

func setup(c Catalog) (*mock, Service) {
	m := &mock{catalog: c, current: wf.GlobalState{Status: wf.Open, Version: 1, Basis: c.Basis()}, local: map[wf.LocalRef]wf.LocalState{red: {Version: 1}, blue: {Version: 1}}, redGrant: true, blueGrant: true, closeGrant: true}
	return m, New(m)
}
func (m *mock) scope(a wf.Actor, r wf.LocalRef) bool { return a == duty && r == red && m.redGrant }
func (m *mock) global(a wf.Actor, r wf.CaseRef, action wf.GlobalAction) bool {
	return a == closer && r == caseRef && m.scopeSet(m.current.Basis.Scopes) && (action == wf.Review || action == wf.UpdateBasis || (action == wf.Close && m.closeGrant))
}
func (m *mock) scopeSet(scopes []string) bool {
	for _, id := range scopes {
		switch id {
		case red.Scope:
			if !m.redGrant {
				return false
			}
		case blue.Scope:
			if !m.blueGrant {
				return false
			}
		case green.Scope:
			if !m.greenGrant {
				return false
			}
		default:
			return false
		}
	}
	return true
}
func (m *mock) ReadLocal(context.Context, wf.Actor, wf.LocalRef) (wf.LocalState, error) {
	return wf.LocalState{}, wf.ErrUnavailable
}
func (m *mock) TransactLocal(context.Context, wf.Actor, wf.LocalRef, wf.LocalAction, func(wf.LocalState) (wf.LocalState, wf.LocalEvent, error)) (wf.LocalState, error) {
	return wf.LocalState{}, wf.ErrUnavailable
}
func (m *mock) ReadEvidenceLocal(_ context.Context, a wf.Actor, r wf.LocalRef) (wf.LocalState, ScopeBasis, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	basis, ok := m.catalog.Local(r)
	if !ok || !m.scope(a, r) {
		return wf.LocalState{}, ScopeBasis{}, wf.ErrUnavailable
	}
	return m.local[r], basis, nil
}
func (m *mock) TransactEvidenceLocal(_ context.Context, a wf.Actor, r wf.LocalRef, action wf.LocalAction, f func(wf.LocalState, ScopeBasis) (wf.LocalState, LocalEvidenceEvent, error)) (wf.LocalState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	basis, ok := m.catalog.Local(r)
	if !ok || !m.scope(a, r) || !slices.Contains([]wf.LocalAction{wf.Claim, wf.Note, wf.Conclude}, action) {
		return wf.LocalState{}, wf.ErrUnavailable
	}
	next, event, err := f(m.local[r], basis)
	if err != nil {
		return wf.LocalState{}, err
	}
	if m.failAudit {
		return wf.LocalState{}, wf.ErrAudit
	}
	m.local[r] = next
	m.localAudit = append(m.localAudit, event)
	return next, nil
}
func (m *mock) ReadGlobal(_ context.Context, a wf.Actor, r wf.CaseRef) (wf.GlobalState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.global(a, r, wf.Review) {
		return wf.GlobalState{}, wf.ErrUnavailable
	}
	return m.current, nil
}
func (m *mock) TransactGlobal(_ context.Context, a wf.Actor, r wf.CaseRef, action wf.GlobalAction, _ []string, f func(wf.GlobalState) (wf.GlobalState, wf.GlobalEvent, error)) (wf.GlobalState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.global(a, r, action) || action == wf.UpdateBasis {
		return wf.GlobalState{}, wf.ErrUnavailable
	}
	return m.commit(f, nil)
}
func (m *mock) TransactCatalog(_ context.Context, a wf.Actor, c Catalog, extra []string, f func(wf.GlobalState) (wf.GlobalState, wf.GlobalEvent, error)) (wf.GlobalState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.global(a, c.Case(), wf.UpdateBasis) || !m.scopeSet(extra) {
		return wf.GlobalState{}, wf.ErrUnavailable
	}
	if err := c.ValidateReplacement(m.catalog); err != nil {
		return wf.GlobalState{}, err
	}
	return m.commit(f, &c)
}
func (m *mock) commit(f func(wf.GlobalState) (wf.GlobalState, wf.GlobalEvent, error), c *Catalog) (wf.GlobalState, error) {
	next, event, err := f(m.current)
	if err != nil {
		return wf.GlobalState{}, err
	}
	if m.failAudit {
		return wf.GlobalState{}, wf.ErrAudit
	}
	m.current = next
	m.globalAudit = append(m.globalAudit, event)
	if c != nil {
		m.catalog = *c
	}
	return next, nil
}

func TestOfflineInvestigationSupportsLocalAndGlobalWork(t *testing.T) {
	a, b := ref(red, "shared"), ref(blue, "shared")
	d := corpus(t, a, b)
	c := build(t, d, 1, 1, "shared")
	allow := func(_ context.Context, _ iv.Reader, scope iv.Scope) (bool, error) { return scope.ID == red.Scope, nil }
	page, err := d.Project(ctx, iv.Reader{Tenant: duty.Tenant, Subject: duty.Subject}, allow, []ai.Relation{{Owner: a.Domain, Verified: true, From: a, To: b, Basis: []ai.Ref{a, b}, RuleVersion: 1, Reason: iv.ReasonSharedObservation}}, iv.PageRequest{})
	if err != nil || page.Total != 1 || len(page.Incidents[0].Relations) != 0 {
		t.Fatalf("unexpected visible projection: %+v %v", page, err)
	}
	m, s := setup(c)
	local, err := s.Local(ctx, duty, red)
	if err != nil || local.Work.Version != 1 || len(local.Basis.Evidence) != 1 {
		t.Fatalf("missing stable local reference: %+v %v", local, err)
	}
	raw, _ := json.Marshal(local)
	if strings.Contains(string(raw), blue.Scope) || strings.Contains(string(raw), caseRef.CaseID) {
		t.Fatalf("local result discloses unrelated metadata: %s", raw)
	}
	if _, err = s.Local(ctx, duty, blue); !errors.Is(err, wf.ErrUnavailable) {
		t.Fatalf("hidden local work: %v", err)
	}
	if _, err = s.Review(ctx, duty, caseRef); !errors.Is(err, wf.ErrUnavailable) {
		t.Fatalf("hidden case: %v", err)
	}
	if _, err = s.ApplyLocal(ctx, duty, red, LocalInput{Command: wf.LocalCommand{Action: wf.Claim, Expected: 1}, EvidenceVersion: 1}); err != nil {
		t.Fatal(err)
	}
	review, err := s.Review(ctx, closer, caseRef)
	if err != nil || len(review.Basis.Evidence) != 2 {
		t.Fatalf("global basis: %+v %v", review, err)
	}
	wrong := []wf.EvidenceRef{{Scope: red.Scope, ID: "1"}, {Scope: blue.Scope, ID: review.Basis.Evidence[0].ID}}
	for _, evidence := range wrong {
		if _, err = s.ApplyLocal(ctx, duty, red, LocalInput{Command: wf.LocalCommand{Action: wf.Conclude, Expected: 2, Reason: "scope handled"}, EvidenceVersion: 1, Evidence: []wf.EvidenceRef{evidence}}); !errors.Is(err, wf.ErrInvalid) {
			t.Fatalf("invalid or hidden citation accepted: %v", err)
		}
	}
	if _, err = s.ApplyLocal(ctx, duty, red, LocalInput{Command: wf.LocalCommand{Action: wf.Conclude, Expected: 2, Reason: "scope handled"}, EvidenceVersion: 1, Evidence: local.Basis.Evidence}); err != nil {
		t.Fatal(err)
	}
	if len(m.localAudit) != 2 || !reflect.DeepEqual(m.localAudit[1].Evidence, local.Basis.Evidence) || len(m.globalAudit) != 0 {
		t.Fatal("local citation not committed separately")
	}
	in := wf.ReviewInput{Expected: review.Revision(), Reason: "all relevant scopes reviewed", Conclusion: "manual closure", Evidence: review.Basis.Evidence}
	m.closeGrant = false
	if _, err = s.Close(ctx, closer, caseRef, in); !errors.Is(err, wf.ErrUnavailable) {
		t.Fatalf("missing independent grant granted close: %v", err)
	}
	m.closeGrant = true
	m.blueGrant = false
	if _, err = s.Close(ctx, closer, caseRef, in); !errors.Is(err, wf.ErrUnavailable) {
		t.Fatalf("revoked scope granted close: %v", err)
	}
	m.blueGrant = true
	closed, err := s.Close(ctx, closer, caseRef, in)
	if err != nil || closed.Status != wf.Closed || closed.Verification != nil || len(m.globalAudit) != 1 {
		t.Fatalf("manual closure failed: %+v %v", closed, err)
	}
}

func TestRefreshInvalidatesGlobalReviewButNotOtherLocalEvidence(t *testing.T) {
	a, b, newBlue := ref(red, "shared"), ref(blue, "shared"), ref(blue, "updated")
	c := build(t, corpus(t, a, b), 1, 1, "shared")
	next := build(t, corpus(t, a, b, newBlue), 2, 2, "shared", "updated")
	m, s := setup(c)
	prior, err := s.Local(ctx, duty, red)
	if err != nil {
		t.Fatal(err)
	}
	seed, err := s.Review(ctx, closer, caseRef)
	if err != nil {
		t.Fatal(err)
	}
	in := wf.ReviewInput{Expected: seed.Revision(), Reason: "reviewed", Conclusion: "closed", Evidence: seed.Basis.Evidence}
	closed, err := s.Close(ctx, closer, caseRef, in)
	if err != nil {
		t.Fatal(err)
	}
	recorded := m.globalAudit[0]
	m.failAudit = true
	if _, err = s.Refresh(ctx, closer, closed.Revision(), next, "new evidence"); !errors.Is(err, wf.ErrAudit) || m.current.Status != wf.Closed || m.catalog.Basis().EvidenceVersion != 1 {
		t.Fatalf("failed audit committed refresh: %v", err)
	}
	m.failAudit = false
	pending, err := s.Refresh(ctx, closer, closed.Revision(), next, "new evidence")
	if err != nil || pending.Status != wf.NeedsReview || len(m.globalAudit) != 2 || !reflect.DeepEqual(recorded, m.globalAudit[0]) {
		t.Fatalf("refresh altered old audit or did not reopen: %+v %v", pending, err)
	}
	if _, err = s.Close(ctx, closer, caseRef, in); !errors.Is(err, wf.ErrConflict) {
		t.Fatalf("stale review closed: %v", err)
	}
	local, err := s.Local(ctx, duty, red)
	if err != nil || !reflect.DeepEqual(prior, local) {
		t.Fatalf("hidden scope refresh observable: %+v %v", local, err)
	}
	if _, err = s.ApplyLocal(ctx, duty, red, LocalInput{Command: wf.LocalCommand{Action: wf.Claim, Expected: 1}, EvidenceVersion: prior.Basis.Version}); err != nil {
		t.Fatalf("hidden refresh invalidated local command: %v", err)
	}
	changed := next
	changed.scopes = map[wf.LocalRef]ScopeBasis{red: {Version: 2, Evidence: local.Basis.Evidence}, blue: next.scopes[blue]}
	changed.basis.EvidenceVersion = 3
	if _, err = s.Refresh(ctx, closer, pending.Revision(), changed, "updated red observation"); err != nil {
		t.Fatal(err)
	}
	cmd := LocalInput{Command: wf.LocalCommand{Action: wf.Conclude, Expected: 2, Reason: "local evidence checked"}, EvidenceVersion: 1, Evidence: local.Basis.Evidence}
	if _, err = s.ApplyLocal(ctx, duty, red, cmd); !errors.Is(err, wf.ErrConflict) {
		t.Fatalf("outdated local evidence accepted: %v", err)
	}
	m.redGrant = false
	if _, err = s.ApplyLocal(ctx, duty, red, cmd); !errors.Is(err, wf.ErrUnavailable) {
		t.Fatalf("revoked local access exposed version check: %v", err)
	}
}

func TestRefreshRequiresNewScopeGrantAndRejectsStaleClose(t *testing.T) {
	a, b := ref(red, "shared"), ref(blue, "shared")
	data := corpus(t, a, b)
	before := build(t, data, 1, 1, "shared")
	m, service := setup(before)
	prior := m.current.Revision()
	next, err := Build(data, caseRef, 1, 2, []Selection{
		{Work: red, EvidenceVersion: 1, Records: []ai.Ref{a}},
		{Work: blue, EvidenceVersion: 1, Records: []ai.Ref{b}},
		{Work: green, EvidenceVersion: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Refresh(ctx, closer, prior, next, "include newly mapped scope"); !errors.Is(err, wf.ErrUnavailable) || m.current.Revision() != prior || len(m.globalAudit) != 0 {
		t.Fatalf("unauthorized scope replacement committed: %v", err)
	}
	m.greenGrant = true
	updated, err := service.Refresh(ctx, closer, prior, next, "include newly mapped scope")
	if err != nil || updated.Basis.ScopeVersion != 2 {
		t.Fatalf("authorized scope replacement failed: %+v %v", updated, err)
	}
	if _, err := service.Close(ctx, closer, caseRef, wf.ReviewInput{Expected: prior, Reason: "reviewed", Conclusion: "close", Evidence: before.Basis().Evidence}); !errors.Is(err, wf.ErrConflict) {
		t.Fatalf("old scope review could close: %v", err)
	}
	m.greenGrant = false
	if _, err := service.Review(ctx, closer, caseRef); !errors.Is(err, wf.ErrUnavailable) {
		t.Fatalf("expanded review without scope grant: %v", err)
	}
}

func TestCatalogCannotInventOrMoveEvidence(t *testing.T) {
	a, b := ref(red, "shared"), ref(blue, "shared")
	d := corpus(t, a, b)
	foreign := a
	foreign.Domain.Origin.Tenant = "other-tenant"
	for _, bad := range []ai.Ref{b, foreign, ref(red, "missing")} {
		if _, err := Build(d, caseRef, 1, 1, []Selection{{Work: red, EvidenceVersion: 1, Records: []ai.Ref{bad}}}); !errors.Is(err, wf.ErrInvalid) {
			t.Fatalf("invented or cross-scope ref accepted: %v", err)
		}
	}
	unknown := red
	unknown.Scope = "not-mapped"
	if _, err := Build(d, caseRef, 1, 1, []Selection{{Work: unknown, EvidenceVersion: 1}}); !errors.Is(err, wf.ErrInvalid) {
		t.Fatalf("empty unknown scope accepted: %v", err)
	}
	c := build(t, d, 1, 1, "shared")
	local, ok := c.Local(red)
	if !ok || len(local.Evidence) != 1 {
		t.Fatal("missing local basis")
	}
	local.Evidence[0].ID = "changed"
	again, _ := c.Local(red)
	if again.Evidence[0].ID == "changed" {
		t.Fatal("local caller mutated catalog")
	}
}
