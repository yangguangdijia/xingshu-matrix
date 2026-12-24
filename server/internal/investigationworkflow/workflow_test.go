package investigationworkflow

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
)

var (
	ctx         = context.Background()
	local       = Actor{"tenant", "duty"}
	reviewer    = Actor{"tenant", "closer"}
	verifier    = Actor{"tenant", "verifier"}
	tenantOther = Actor{"another-tenant", "closer"}
	red         = LocalRef{"tenant", "red", "local-red"}
	blue        = LocalRef{"tenant", "blue", "local-blue"}
	caseRef     = CaseRef{"tenant", "internal-case"}
	eRed        = EvidenceRef{"red", "trusted-red-evidence"}
	eBlue       = EvidenceRef{"blue", "trusted-blue-evidence"}
)

type memoryStore struct {
	mu           sync.Mutex
	localRows    map[LocalRef]LocalState
	global       GlobalState
	localGrants  map[Actor]map[string][]LocalAction
	globalGrants map[Actor][]GlobalAction
	globalScopes map[Actor][]string
	localAudit   []LocalEvent
	globalAudit  []GlobalEvent
	failAudit    bool
}

func fixture() (*memoryStore, Workflow) {
	s := &memoryStore{
		localRows:    map[LocalRef]LocalState{red: {Version: 1}, blue: {Version: 1}},
		global:       GlobalState{Version: 1, Status: Open, Basis: Basis{1, 1, []string{"red", "blue"}, []EvidenceRef{eRed, eBlue}}},
		localGrants:  map[Actor]map[string][]LocalAction{local: {"red": {ReadLocal, Claim, Note, Conclude}}, reviewer: {"blue": {ReadLocal, Claim}}},
		globalGrants: map[Actor][]GlobalAction{reviewer: {Review, Close, Reopen, UpdateBasis}, verifier: {Review, Verify}},
		globalScopes: map[Actor][]string{reviewer: {"red", "blue", "green"}, verifier: {"red", "blue"}},
	}
	return s, New(s)
}

func (s *memoryStore) localAllowed(a Actor, r LocalRef, action LocalAction) bool {
	_, exists := s.localRows[r]
	return exists && a.Tenant == r.Tenant && slices.Contains(s.localGrants[a][r.Scope], action)
}

func (s *memoryStore) globalAllowed(a Actor, r CaseRef, action GlobalAction, extra []string) bool {
	if a.Tenant != r.Tenant || r != caseRef || !slices.Contains(s.globalGrants[a], action) {
		return false
	}
	for _, scopes := range [][]string{s.global.Basis.Scopes, extra} {
		for _, scope := range scopes {
			if !slices.Contains(s.globalScopes[a], scope) {
				return false
			}
		}
	}
	return true
}

func cloneGlobal(s GlobalState) GlobalState {
	s.Basis.Scopes = slices.Clone(s.Basis.Scopes)
	s.Basis.Evidence = slices.Clone(s.Basis.Evidence)
	if s.Verification != nil {
		verification := *s.Verification
		s.Verification = &verification
	}
	return s
}

func (s *memoryStore) ReadLocal(ctx context.Context, a Actor, r LocalRef) (LocalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return LocalState{}, err
	}
	if !s.localAllowed(a, r, ReadLocal) {
		return LocalState{}, ErrUnavailable
	}
	return s.localRows[r], nil
}

func (s *memoryStore) ReadGlobal(ctx context.Context, a Actor, r CaseRef) (GlobalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return GlobalState{}, err
	}
	if !s.globalAllowed(a, r, Review, nil) {
		return GlobalState{}, ErrUnavailable
	}
	return cloneGlobal(s.global), nil
}

func (s *memoryStore) TransactLocal(ctx context.Context, a Actor, r LocalRef, action LocalAction, f func(LocalState) (LocalState, LocalEvent, error)) (LocalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return LocalState{}, err
	}
	if !s.localAllowed(a, r, action) {
		return LocalState{}, ErrUnavailable
	}
	next, event, err := f(s.localRows[r])
	if err != nil {
		return LocalState{}, err
	}
	if s.failAudit {
		return LocalState{}, ErrAudit
	}
	if err := ctx.Err(); err != nil {
		return LocalState{}, err
	}
	s.localRows[r] = next
	s.localAudit = append(s.localAudit, event)
	return next, nil
}

func (s *memoryStore) TransactGlobal(ctx context.Context, a Actor, r CaseRef, action GlobalAction, extra []string, f func(GlobalState) (GlobalState, GlobalEvent, error)) (GlobalState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return GlobalState{}, err
	}
	if !s.globalAllowed(a, r, action, extra) {
		return GlobalState{}, ErrUnavailable
	}
	next, event, err := f(cloneGlobal(s.global))
	if err != nil {
		return GlobalState{}, err
	}
	if s.failAudit {
		return GlobalState{}, ErrAudit
	}
	if err := ctx.Err(); err != nil {
		return GlobalState{}, err
	}
	event.Evidence = slices.Clone(event.Evidence)
	s.global = cloneGlobal(next)
	s.globalAudit = append(s.globalAudit, event)
	return cloneGlobal(next), nil
}

func closing(s GlobalState) ReviewInput {
	return ReviewInput{Expected: s.Revision(), Reason: "same-scope records checked", Conclusion: "manual follow-up complete", Evidence: []EvidenceRef{eRed, eBlue}}
}

func TestLocalWorkflowIsIndependentAndUnavailableIsUniform(t *testing.T) {
	s, w := fixture()
	if _, err := w.Local(ctx, local, blue); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("hidden scope exposed: %v", err)
	}
	if _, err := w.Local(ctx, local, LocalRef{"tenant", "red", "missing"}); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing work exposed: %v", err)
	}
	if _, err := w.Review(ctx, local, caseRef); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("global case exposed: %v", err)
	}
	if _, err := w.ApplyLocal(ctx, reviewer, blue, LocalCommand{Expected: 1, Action: Claim}); err != nil {
		t.Fatal(err)
	}
	v, err := w.ApplyLocal(ctx, local, red, LocalCommand{Expected: 1, Action: Claim})
	if err != nil || v.Version != 2 || v.Assignee != local.Subject {
		t.Fatalf("other scope changed local CAS: %+v %v", v, err)
	}
	if _, err := w.ApplyLocal(ctx, local, red, LocalCommand{Expected: 2, Action: Note, Reason: "reviewed local observations"}); err != nil {
		t.Fatal(err)
	}
	v, err = w.ApplyLocal(ctx, local, red, LocalCommand{Expected: 3, Action: Conclude, Reason: "locally addressed"})
	if err != nil || v.Version != 4 || v.Conclusion != "locally addressed" || s.global.Version != 1 || len(s.globalAudit) != 0 || len(s.localAudit) != 4 {
		t.Fatalf("local work touched global workflow: %+v %v", v, err)
	}
	if _, err := w.ApplyLocal(ctx, local, red, LocalCommand{Expected: 3, Action: Note, Reason: "late"}); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale local CAS: %v", err)
	}
	s.failAudit = true
	if failed, err := w.ApplyLocal(ctx, local, red, LocalCommand{Expected: 4, Action: Note, Reason: "not committed"}); !errors.Is(err, ErrAudit) || failed != (LocalState{}) || s.localRows[red].Version != 4 || len(s.localAudit) != 4 {
		t.Fatalf("failed audit changed local state: %+v %v", failed, err)
	}
}

func TestCloseRequiresCurrentBasisAllScopesAndIndependentGrant(t *testing.T) {
	s, w := fixture()
	snapshot, err := w.Review(ctx, reviewer, caseRef)
	if err != nil {
		t.Fatal(err)
	}
	invalid := closing(snapshot)
	invalid.Reason = "  "
	if _, err := w.Close(ctx, reviewer, caseRef, invalid); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no reason accepted: %v", err)
	}
	invalid = closing(snapshot)
	invalid.Evidence = []EvidenceRef{{"red", "not-in-basis"}}
	if _, err := w.Close(ctx, reviewer, caseRef, invalid); !errors.Is(err, ErrInvalid) {
		t.Fatalf("invented evidence accepted: %v", err)
	}
	for _, a := range []Actor{local, verifier, tenantOther} {
		if _, err := w.Close(ctx, a, caseRef, closing(snapshot)); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("global close allowed: %v", err)
		}
	}
	s.mu.Lock()
	s.globalScopes[reviewer] = []string{"red"}
	s.mu.Unlock()
	if _, err := w.Close(ctx, reviewer, caseRef, closing(snapshot)); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("revocation after review ignored: %v", err)
	}
	s.mu.Lock()
	s.globalScopes[reviewer] = []string{"red", "blue", "green"}
	s.mu.Unlock()
	revised := cloneGlobal(snapshot).Basis
	revised.EvidenceVersion++
	if _, err := w.RecordBasis(ctx, reviewer, caseRef, snapshot.Revision(), revised, "new evidence version"); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Close(ctx, reviewer, caseRef, closing(snapshot)); !errors.Is(err, ErrConflict) || len(s.globalAudit) != 1 || s.global.Status != Open {
		t.Fatalf("changed evidence allowed stale close: %v", err)
	}
}

func TestConcurrentCloseAndAuditFailure(t *testing.T) {
	s, w := fixture()
	proposal := closing(s.global)
	s.failAudit = true
	if got, err := w.Close(ctx, reviewer, caseRef, proposal); !errors.Is(err, ErrAudit) || got.Version != 0 || s.global.Status != Open || len(s.globalAudit) != 0 {
		t.Fatalf("failed global audit reported commit: %+v %v", got, err)
	}
	s.failAudit = false
	start := make(chan struct{})
	result := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { <-start; _, err := w.Close(ctx, reviewer, caseRef, proposal); result <- err }()
	}
	close(start)
	a, b := <-result, <-result
	if !((a == nil && errors.Is(b, ErrConflict)) || (b == nil && errors.Is(a, ErrConflict))) || len(s.globalAudit) != 1 || s.global.Status != Closed || s.global.Verification != nil {
		t.Fatalf("CAS did not yield exactly one manual close: %v %v", a, b)
	}
}

func TestVerificationReopenAndBasisChangesPreserveHistory(t *testing.T) {
	s, w := fixture()
	closed, err := w.Close(ctx, reviewer, caseRef, closing(s.global))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.globalAudit) != 1 {
		t.Fatalf("closure audit missing: %d", len(s.globalAudit))
	}
	original := s.globalAudit[0]
	original.Evidence = slices.Clone(original.Evidence)
	proof := closing(closed)
	proof.Conclusion = "independent verification complete"
	if _, err := w.Verify(ctx, reviewer, caseRef, proof); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("closer unexpectedly verified: %v", err)
	}
	verified, err := w.Verify(ctx, verifier, caseRef, proof)
	if err != nil || verified.Verification == nil || verified.Verification.Subject != verifier.Subject || verified.Status != Closed {
		t.Fatalf("verification not separately recorded: %+v %v", verified, err)
	}
	revised := cloneGlobal(verified).Basis
	revised.ScopeVersion++
	revised.Scopes = append(revised.Scopes, "green")
	s.mu.Lock()
	s.globalScopes[reviewer] = []string{"red", "blue"}
	s.mu.Unlock()
	if got, err := w.RecordBasis(ctx, reviewer, caseRef, verified.Revision(), revised, "new scope requires review"); !errors.Is(err, ErrUnavailable) || got.Version != 0 || len(s.globalAudit) != 2 {
		t.Fatalf("basis change admitted without access to the new scope: %+v %v", got, err)
	}
	s.mu.Lock()
	s.globalScopes[reviewer] = []string{"red", "blue", "green"}
	s.mu.Unlock()
	pending, err := w.RecordBasis(ctx, reviewer, caseRef, verified.Revision(), revised, "new scope requires review")
	if err != nil || pending.Status != NeedsReview || pending.Verification != nil || len(s.globalAudit) != 3 || !s.globalAudit[2].ReviewRequired || !reflect.DeepEqual(original, s.globalAudit[0]) {
		t.Fatalf("basis update or immutable history wrong: %+v %v", pending, err)
	}
	if _, err := w.Review(ctx, verifier, caseRef); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("new required scope ignored: %v", err)
	}
	again := closing(pending)
	again.Evidence = nil
	again.InsufficientEvidence = "new scope currently has no observations"
	closed, err = w.Close(ctx, reviewer, caseRef, again)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := w.Reopen(ctx, reviewer, caseRef, ReviewInput{Expected: closed.Revision(), Reason: "manual follow-up needed"})
	if err != nil || reopened.Status != NeedsReview || s.globalAudit[4].Action != Reopen || !reflect.DeepEqual(original, s.globalAudit[0]) {
		t.Fatalf("manual reopen rewrote history: %+v %v", reopened, err)
	}
}
