// Package investigationhandoff connects trusted offline evidence to the human workflow.
package investigationhandoff

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"unicode"

	ai "github.com/yangguangdijia/xingshu-matrix/server/internal/auditinvestigation"
	iv "github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

// Selection can only be supplied by the trusted catalog, not by a page reader.
type Selection struct {
	Work            wf.LocalRef
	EvidenceVersion uint64
	Records         []ai.Ref
}

type ScopeBasis struct {
	Version  uint64
	Evidence []wf.EvidenceRef
}

type LocalEvidenceEvent struct {
	Workflow        wf.LocalEvent
	EvidenceVersion uint64
	Evidence        []wf.EvidenceRef
}

// Catalog is an immutable, verified case snapshot; it is not a credential.
type Catalog struct {
	ref    wf.CaseRef
	basis  wf.Basis
	scopes map[wf.LocalRef]ScopeBasis
}

// Build takes the exact case scope set and evidence selection from a trusted
// catalog producer. Versions are monotonic producer versions, including for
// content changes under unchanged record keys. Missing or rejected keys fail
// the build instead of silently shrinking the review basis.
func Build(dataset *ai.Dataset, ref wf.CaseRef, evidenceVersion, scopeVersion uint64, selections []Selection) (Catalog, error) {
	if dataset == nil || !id(ref.Tenant) || !id(ref.CaseID) || evidenceVersion == 0 || scopeVersion == 0 || len(selections) == 0 {
		return Catalog{}, wf.ErrInvalid
	}
	catalog := Catalog{ref: ref, basis: wf.Basis{EvidenceVersion: evidenceVersion, ScopeVersion: scopeVersion}, scopes: make(map[wf.LocalRef]ScopeBasis, len(selections))}
	scopes := make(map[string]bool, len(selections))
	for _, selection := range selections {
		work := selection.Work
		if work.Tenant != ref.Tenant || !id(work.Scope) || !id(work.WorkID) || scopes[work.Scope] || selection.EvidenceVersion == 0 ||
			!dataset.HasScope(iv.Scope{Tenant: work.Tenant, ID: work.Scope}) {
			return Catalog{}, wf.ErrInvalid
		}
		scopes[work.Scope] = true
		local := ScopeBasis{Version: selection.EvidenceVersion}
		seen := make(map[wf.EvidenceRef]bool, len(selection.Records))
		for _, record := range selection.Records {
			key, ok := dataset.AdmittedKey(record)
			if !ok || key.Scope.Tenant != work.Tenant || key.Scope.ID != work.Scope {
				return Catalog{}, wf.ErrInvalid
			}
			evidence := wf.EvidenceRef{Scope: key.Scope.ID, ID: key.ID}
			if seen[evidence] {
				return Catalog{}, wf.ErrInvalid
			}
			seen[evidence] = true
			local.Evidence = append(local.Evidence, evidence)
		}
		slices.SortFunc(local.Evidence, compareEvidence)
		catalog.scopes[work] = local
		catalog.basis.Scopes = append(catalog.basis.Scopes, work.Scope)
		catalog.basis.Evidence = append(catalog.basis.Evidence, local.Evidence...)
	}
	slices.Sort(catalog.basis.Scopes)
	slices.SortFunc(catalog.basis.Evidence, compareEvidence)
	return catalog, nil
}

func compareEvidence(a, b wf.EvidenceRef) int {
	if n := cmp.Compare(a.Scope, b.Scope); n != 0 {
		return n
	}
	return cmp.Compare(a.ID, b.ID)
}

func id(s string) bool {
	return s != "" && s != "*" && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0
}
func (c Catalog) Case() wf.CaseRef { return c.ref }
func (c Catalog) Basis() wf.Basis {
	b := c.basis
	b.Scopes = slices.Clone(b.Scopes)
	b.Evidence = slices.Clone(b.Evidence)
	return b
}
func (c Catalog) Local(work wf.LocalRef) (ScopeBasis, bool) {
	local, ok := c.scopes[work]
	local.Evidence = slices.Clone(local.Evidence)
	return local, ok
}

// WorkItem is one scope's complete work key and evidence snapshot for the
// trusted Store. It is not a user-facing view or an authorization credential.
type WorkItem struct {
	Work  wf.LocalRef
	Basis ScopeBasis
}

// WorkItems returns the complete catalog for trusted storage adapters, in
// canonical scope order, including scopes with no evidence. The result and
// its evidence slices are independent copies. Do not expose them to readers.
func (c Catalog) WorkItems() []WorkItem {
	items := make([]WorkItem, 0, len(c.scopes))
	for work, basis := range c.scopes {
		basis.Evidence = slices.Clone(basis.Evidence)
		items = append(items, WorkItem{Work: work, Basis: basis})
	}
	slices.SortFunc(items, func(a, b WorkItem) int { return cmp.Compare(a.Work.Scope, b.Work.Scope) })
	return items
}

// ValidateReplacement is called by Store inside the catalog write fence, after
// authorizing both scope sets. It detects rebindings and stale local versions.
// Reappearing work IDs must additionally be checked against retained history
// by the Store; checking two snapshots alone cannot detect an ABA transition.
func (c Catalog) ValidateReplacement(previous Catalog) error {
	if c.ref != previous.ref || len(c.scopes) == 0 || len(previous.scopes) == 0 {
		return wf.ErrConflict
	}
	oldIDs := make(map[string]wf.LocalRef, len(previous.scopes))
	for work := range previous.scopes {
		oldIDs[work.Scope] = work
	}
	for work, local := range c.scopes {
		if prior, ok := oldIDs[work.Scope]; ok && prior != work {
			return wf.ErrConflict
		}
		if before, ok := previous.scopes[work]; ok {
			if local.Version < before.Version || (local.Version == before.Version && !slices.Equal(local.Evidence, before.Evidence)) ||
				(local.Version > before.Version && c.basis.EvidenceVersion <= previous.basis.EvidenceVersion) {
				return wf.ErrConflict
			}
		}
	}
	return nil
}

// Store must bind reads and writes to the exact current trusted catalog.
// Local operations observe only the exact work object and its scope snapshot;
// global operations retain the workflow.Store authorization and audit fence.
// TransactCatalog authorizes every previous and replacement scope, calls
// ValidateReplacement, and commits catalog rows with state and appended audit.
// It preserves work history and must reject recycled work IDs on re-entry.
// TransactEvidenceLocal checks the scope grant, current scope evidence version
// and local CAS under the same fence as the append of LocalEvidenceEvent.
// Report denied, absent, or no-longer-mapped work uniformly as ErrUnavailable.
type Store interface {
	wf.Store
	ReadEvidenceLocal(context.Context, wf.Actor, wf.LocalRef) (wf.LocalState, ScopeBasis, error)
	TransactEvidenceLocal(context.Context, wf.Actor, wf.LocalRef, wf.LocalAction, func(wf.LocalState, ScopeBasis) (wf.LocalState, LocalEvidenceEvent, error)) (wf.LocalState, error)
	TransactCatalog(context.Context, wf.Actor, Catalog, []string, func(wf.GlobalState) (wf.GlobalState, wf.GlobalEvent, error)) (wf.GlobalState, error)
}

type Service struct{ store Store }

func New(store Store) Service { return Service{store} }

type LocalReview struct {
	Work  wf.LocalState
	Basis ScopeBasis
}
type LocalInput struct {
	Command         wf.LocalCommand
	EvidenceVersion uint64
	Evidence        []wf.EvidenceRef
}

func (s Service) Local(ctx context.Context, a wf.Actor, r wf.LocalRef) (LocalReview, error) {
	if s.store == nil || a.Tenant != r.Tenant || !id(a.Tenant) || !id(a.Subject) || !id(r.Scope) || !id(r.WorkID) {
		return LocalReview{}, wf.ErrUnavailable
	}
	work, basis, err := s.store.ReadEvidenceLocal(ctx, a, r)
	if err != nil {
		return LocalReview{}, err
	}
	if work.Version == 0 || basis.Version == 0 {
		return LocalReview{}, wf.ErrUnavailable
	}
	basis.Evidence = slices.Clone(basis.Evidence)
	return LocalReview{Work: work, Basis: basis}, nil
}

func (s Service) ApplyLocal(ctx context.Context, a wf.Actor, r wf.LocalRef, in LocalInput) (wf.LocalState, error) {
	in.Evidence = slices.Clone(in.Evidence)
	return wf.New(localFence{Store: s.store, input: in}).ApplyLocal(ctx, a, r, in.Command)
}

// The wrapper reuses the frozen workflow's command validation and transition;
// only the storage call is replaced, so evidence checks and audit share its fence.
type localFence struct {
	Store
	input LocalInput
}

func (f localFence) TransactLocal(ctx context.Context, a wf.Actor, r wf.LocalRef, action wf.LocalAction, transition func(wf.LocalState) (wf.LocalState, wf.LocalEvent, error)) (wf.LocalState, error) {
	if f.Store == nil {
		return wf.LocalState{}, wf.ErrUnavailable
	}
	return f.TransactEvidenceLocal(ctx, a, r, action, func(state wf.LocalState, basis ScopeBasis) (wf.LocalState, LocalEvidenceEvent, error) {
		next, event, err := transition(state)
		if err != nil {
			return wf.LocalState{}, LocalEvidenceEvent{}, err
		}
		if basis.Version == 0 {
			return wf.LocalState{}, LocalEvidenceEvent{}, wf.ErrUnavailable
		}
		if f.input.EvidenceVersion != basis.Version {
			return wf.LocalState{}, LocalEvidenceEvent{}, wf.ErrConflict
		}
		if action == wf.Conclude && len(f.input.Evidence) == 0 {
			return wf.LocalState{}, LocalEvidenceEvent{}, wf.ErrInvalid
		}
		seen := make(map[wf.EvidenceRef]bool, len(f.input.Evidence))
		for _, ref := range f.input.Evidence {
			if ref.Scope != r.Scope || seen[ref] || !slices.Contains(basis.Evidence, ref) {
				return wf.LocalState{}, LocalEvidenceEvent{}, wf.ErrInvalid
			}
			seen[ref] = true
		}
		return next, LocalEvidenceEvent{Workflow: event, EvidenceVersion: basis.Version, Evidence: f.input.Evidence}, nil
	})
}
func (s Service) Review(ctx context.Context, a wf.Actor, r wf.CaseRef) (wf.GlobalState, error) {
	return wf.New(s.store).Review(ctx, a, r)
}
func (s Service) Close(ctx context.Context, a wf.Actor, r wf.CaseRef, in wf.ReviewInput) (wf.GlobalState, error) {
	return wf.New(s.store).Close(ctx, a, r, in)
}
func (s Service) Verify(ctx context.Context, a wf.Actor, r wf.CaseRef, in wf.ReviewInput) (wf.GlobalState, error) {
	return wf.New(s.store).Verify(ctx, a, r, in)
}
func (s Service) Reopen(ctx context.Context, a wf.Actor, r wf.CaseRef, in wf.ReviewInput) (wf.GlobalState, error) {
	return wf.New(s.store).Reopen(ctx, a, r, in)
}
func (s Service) Refresh(ctx context.Context, a wf.Actor, expected wf.Revision, catalog Catalog, reason string) (wf.GlobalState, error) {
	if s.store == nil {
		return wf.GlobalState{}, wf.ErrUnavailable
	}
	if len(catalog.scopes) == 0 {
		return wf.GlobalState{}, wf.ErrInvalid
	}
	return wf.New(catalogFence{Store: s.store, catalog: catalog}).RecordBasis(ctx, a, catalog.Case(), expected, catalog.Basis(), reason)
}

type catalogFence struct {
	Store
	catalog Catalog
}

func (f catalogFence) TransactGlobal(ctx context.Context, a wf.Actor, r wf.CaseRef, action wf.GlobalAction, extra []string, transition func(wf.GlobalState) (wf.GlobalState, wf.GlobalEvent, error)) (wf.GlobalState, error) {
	if action != wf.UpdateBasis || r != f.catalog.Case() {
		return wf.GlobalState{}, wf.ErrUnavailable
	}
	return f.TransactCatalog(ctx, a, f.catalog, extra, transition)
}
