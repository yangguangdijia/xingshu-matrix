// Package investigationworkflow contains the Matrix-owned human investigation workflow.
package investigationworkflow

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
)

var (
	ErrUnavailable = errors.New("investigation workflow object unavailable")
	ErrConflict    = errors.New("investigation workflow revision conflict")
	ErrInvalid     = errors.New("invalid investigation workflow command")
	ErrAudit       = errors.New("investigation workflow audit commit failed")
)

// Actor is a trusted identity reference. Store must bind it to the caller.
type Actor struct{ Tenant, Subject string }

// LocalRef identifies scope-local work without carrying a global case ID.
type LocalRef struct{ Tenant, Scope, WorkID string }
type CaseRef struct{ Tenant, CaseID string }

type LocalAction string

const (
	ReadLocal LocalAction = "read"
	Claim     LocalAction = "claim"
	Note      LocalAction = "note"
	Conclude  LocalAction = "conclude"
)

type GlobalAction string

const (
	Review      GlobalAction = "review"
	Close       GlobalAction = "close"
	Reopen      GlobalAction = "reopen"
	Verify      GlobalAction = "verify"
	UpdateBasis GlobalAction = "update_basis"
)

type LocalState struct {
	Version    uint64
	Assignee   string
	Conclusion string
}

type LocalCommand struct {
	Expected uint64
	Action   LocalAction
	Reason   string
}

type LocalEvent struct {
	Actor   Actor
	Ref     LocalRef
	Version uint64
	Action  LocalAction
	Reason  string
}

type EvidenceRef struct{ Scope, ID string }
type Basis struct {
	EvidenceVersion, ScopeVersion uint64
	Scopes                        []string
	Evidence                      []EvidenceRef
}

type Revision struct{ State, Evidence, Scope uint64 }
type CaseStatus string

const (
	Open        CaseStatus = "open"
	Closed      CaseStatus = "closed"
	NeedsReview CaseStatus = "needs_review"
)

type GlobalState struct {
	Version              uint64
	Status               CaseStatus
	Basis                Basis
	ClosedBy, Conclusion string
	Verification         *Verification
}

type Verification struct{ Subject, Result string }

func (s GlobalState) Revision() Revision {
	return Revision{s.Version, s.Basis.EvidenceVersion, s.Basis.ScopeVersion}
}

type ReviewInput struct {
	Expected             Revision
	Reason, Conclusion   string
	Evidence             []EvidenceRef
	InsufficientEvidence string
}

type GlobalEvent struct {
	Actor                Actor
	Ref                  CaseRef
	Action               GlobalAction
	Before, After        Revision
	Reason, Conclusion   string
	Evidence             []EvidenceRef
	InsufficientEvidence string
	ReviewRequired       bool
}

// Store is a trusted transaction boundary, not an online RBAC adapter. Each
// method must authenticate Actor, enforce tenant and its exact action grant,
// and report absent or undisclosed objects as ErrUnavailable. Local methods
// authorize the exact local scope without observing other scope/case revisions.
// Local notes and conclusions may only contain authorized scope-local facts;
// trusted callers enforce that requirement before supplying free text.
// Global reads require Review and each current scope read grant. Global writes
// additionally require the exact independent action, plus read access to every
// additional scope the mutation depends on. Deny before invoking the callback.
//
// For writes the callback observes current state within the same linearizable
// fence as policy and relevant state/version checks. Before commit the Store
// must ensure grants and checked scope/basis versions remain valid at that
// linearization point. Durable state and append-only audit (or a durable
// transactional audit outbox) must commit atomically. On any error, including
// audit failure, no mutation or success result is returned. Callbacks are
// deterministic and side-effect free. Store must isolate its stored slices and
// pointers from callbacks, inputs and return values. This contract does not
// prescribe or establish a production transaction or permissions API.
type Store interface {
	ReadLocal(context.Context, Actor, LocalRef) (LocalState, error)
	ReadGlobal(context.Context, Actor, CaseRef) (GlobalState, error)
	TransactLocal(context.Context, Actor, LocalRef, LocalAction, func(LocalState) (LocalState, LocalEvent, error)) (LocalState, error)
	TransactGlobal(context.Context, Actor, CaseRef, GlobalAction, []string, func(GlobalState) (GlobalState, GlobalEvent, error)) (GlobalState, error)
}

type Workflow struct{ store Store }

func New(store Store) Workflow { return Workflow{store: store} }

func (w Workflow) Local(ctx context.Context, a Actor, r LocalRef) (LocalState, error) {
	if w.store == nil || !localIdentity(a, r) {
		return LocalState{}, ErrUnavailable
	}
	return w.store.ReadLocal(ctx, a, r)
}

func (w Workflow) ApplyLocal(ctx context.Context, a Actor, r LocalRef, cmd LocalCommand) (LocalState, error) {
	if w.store == nil || !localIdentity(a, r) {
		return LocalState{}, ErrUnavailable
	}
	switch cmd.Action {
	case Claim, Note, Conclude:
	default:
		return LocalState{}, ErrInvalid
	}
	return w.store.TransactLocal(ctx, a, r, cmd.Action, func(s LocalState) (LocalState, LocalEvent, error) {
		if cmd.Action != Claim && s.Assignee != a.Subject {
			return LocalState{}, LocalEvent{}, ErrUnavailable
		}
		if cmd.Expected == 0 || s.Version != cmd.Expected || s.Version == math.MaxUint64 {
			return LocalState{}, LocalEvent{}, ErrConflict
		}
		switch cmd.Action {
		case Claim:
			if cmd.Reason != "" && !text(cmd.Reason) {
				return LocalState{}, LocalEvent{}, ErrInvalid
			}
			if s.Assignee != "" {
				return LocalState{}, LocalEvent{}, ErrConflict
			}
			s.Assignee = a.Subject
		case Note, Conclude:
			if !text(cmd.Reason) {
				return LocalState{}, LocalEvent{}, ErrInvalid
			}
			if cmd.Action == Conclude {
				s.Conclusion = cmd.Reason
			}
		}
		s.Version++
		return s, LocalEvent{Actor: a, Ref: r, Version: s.Version, Action: cmd.Action, Reason: cmd.Reason}, nil
	})
}

func (w Workflow) Review(ctx context.Context, a Actor, r CaseRef) (GlobalState, error) {
	if w.store == nil || !caseIdentity(a, r) {
		return GlobalState{}, ErrUnavailable
	}
	return w.store.ReadGlobal(ctx, a, r)
}

func (w Workflow) Close(ctx context.Context, a Actor, r CaseRef, in ReviewInput) (GlobalState, error) {
	return w.submit(ctx, a, r, Close, in)
}

func (w Workflow) Reopen(ctx context.Context, a Actor, r CaseRef, in ReviewInput) (GlobalState, error) {
	return w.submit(ctx, a, r, Reopen, in)
}

func (w Workflow) Verify(ctx context.Context, a Actor, r CaseRef, in ReviewInput) (GlobalState, error) {
	return w.submit(ctx, a, r, Verify, in)
}

func (w Workflow) submit(ctx context.Context, a Actor, r CaseRef, action GlobalAction, in ReviewInput) (GlobalState, error) {
	if w.store == nil || !caseIdentity(a, r) {
		return GlobalState{}, ErrUnavailable
	}
	return w.store.TransactGlobal(ctx, a, r, action, nil, func(s GlobalState) (GlobalState, GlobalEvent, error) {
		if !current(s, in.Expected) {
			return GlobalState{}, GlobalEvent{}, ErrConflict
		}
		if !text(in.Reason) || !validBasis(s.Basis) {
			return GlobalState{}, GlobalEvent{}, ErrInvalid
		}
		event := GlobalEvent{Actor: a, Ref: r, Action: action, Before: s.Revision(), Reason: in.Reason}
		switch action {
		case Close, Verify:
			if !text(in.Conclusion) || !validCitations(s.Basis, in) {
				return GlobalState{}, GlobalEvent{}, ErrInvalid
			}
			event.Conclusion = in.Conclusion
			event.Evidence = slices.Clone(in.Evidence)
			event.InsufficientEvidence = in.InsufficientEvidence
			if action == Close {
				if s.Status != Open && s.Status != NeedsReview {
					return GlobalState{}, GlobalEvent{}, ErrConflict
				}
				s.Status, s.ClosedBy, s.Conclusion, s.Verification = Closed, a.Subject, in.Conclusion, nil
			} else {
				if s.Status != Closed || s.ClosedBy == "" || s.Verification != nil {
					return GlobalState{}, GlobalEvent{}, ErrConflict
				}
				if a.Subject == s.ClosedBy {
					return GlobalState{}, GlobalEvent{}, ErrUnavailable
				}
				s.Verification = &Verification{Subject: a.Subject, Result: in.Conclusion}
			}
		case Reopen:
			if s.Status != Closed {
				return GlobalState{}, GlobalEvent{}, ErrConflict
			}
			if in.Conclusion != "" || len(in.Evidence) > 0 || in.InsufficientEvidence != "" {
				return GlobalState{}, GlobalEvent{}, ErrInvalid
			}
			requireReview(&s)
			event.ReviewRequired = true
		default:
			return GlobalState{}, GlobalEvent{}, ErrInvalid
		}
		s.Version++
		event.After = s.Revision()
		return s, event, nil
	})
}

// RecordBasis takes a trusted replacement view. Every evidence revision change
// conservatively invalidates a prior close; the caller cannot mark it harmless.
func (w Workflow) RecordBasis(ctx context.Context, a Actor, r CaseRef, expected Revision, next Basis, reason string) (GlobalState, error) {
	if w.store == nil || !caseIdentity(a, r) {
		return GlobalState{}, ErrUnavailable
	}
	next.Scopes = slices.Clone(next.Scopes)
	next.Evidence = slices.Clone(next.Evidence)
	return w.store.TransactGlobal(ctx, a, r, UpdateBasis, next.Scopes, func(s GlobalState) (GlobalState, GlobalEvent, error) {
		if !current(s, expected) {
			return GlobalState{}, GlobalEvent{}, ErrConflict
		}
		if !text(reason) || !validBasis(s.Basis) || !validBasis(next) || !advances(s.Basis, next) {
			return GlobalState{}, GlobalEvent{}, ErrInvalid
		}
		event := GlobalEvent{Actor: a, Ref: r, Action: UpdateBasis, Before: s.Revision(), Reason: reason}
		s.Basis = next
		if s.Status == Closed {
			requireReview(&s)
			event.ReviewRequired = true
		}
		s.Version++
		event.After = s.Revision()
		return s, event, nil
	})
}

func localIdentity(a Actor, r LocalRef) bool {
	return a.Tenant == r.Tenant && id(a.Tenant) && id(a.Subject) && id(r.Scope) && id(r.WorkID)
}
func caseIdentity(a Actor, r CaseRef) bool {
	return a.Tenant == r.Tenant && id(a.Tenant) && id(a.Subject) && id(r.CaseID)
}
func id(s string) bool   { return s != "" && s != "*" && strings.TrimSpace(s) == s }
func text(s string) bool { return len(s) <= 4096 && strings.TrimSpace(s) != "" }
func current(s GlobalState, r Revision) bool {
	return r.State > 0 && r.State < math.MaxUint64 && r == s.Revision()
}

func requireReview(s *GlobalState) {
	s.Status, s.ClosedBy, s.Conclusion, s.Verification = NeedsReview, "", "", nil
}

func validCitations(b Basis, in ReviewInput) bool {
	if len(in.Evidence) == 0 {
		return text(in.InsufficientEvidence)
	}
	if in.InsufficientEvidence != "" {
		return false
	}
	for _, ref := range in.Evidence {
		if !slices.Contains(b.Evidence, ref) {
			return false
		}
	}
	return true
}

func validBasis(b Basis) bool {
	if b.ScopeVersion == 0 || b.EvidenceVersion == 0 || len(b.Scopes) == 0 {
		return false
	}
	scopes := make(map[string]bool, len(b.Scopes))
	for _, s := range b.Scopes {
		if !id(s) || scopes[s] {
			return false
		}
		scopes[s] = true
	}
	evidence := make(map[EvidenceRef]bool, len(b.Evidence))
	for _, e := range b.Evidence {
		if !scopes[e.Scope] || !id(e.ID) || evidence[e] {
			return false
		}
		evidence[e] = true
	}
	return true
}

func advances(old, next Basis) bool {
	if next.ScopeVersion < old.ScopeVersion || next.EvidenceVersion < old.EvidenceVersion {
		return false
	}
	if next.ScopeVersion == old.ScopeVersion && !sameSet(old.Scopes, next.Scopes) {
		return false
	}
	if next.EvidenceVersion == old.EvidenceVersion && !sameSet(old.Evidence, next.Evidence) {
		return false
	}
	return next.ScopeVersion > old.ScopeVersion || next.EvidenceVersion > old.EvidenceVersion
}

func sameSet[T comparable](a, b []T) bool {
	if len(a) != len(b) {
		return false
	}
	members := make(map[T]struct{}, len(a))
	for _, item := range a {
		members[item] = struct{}{}
	}
	for _, item := range b {
		if _, ok := members[item]; !ok {
			return false
		}
	}
	return true
}
