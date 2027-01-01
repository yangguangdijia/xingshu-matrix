package investigationadvice

import (
	"context"
	"slices"

	iv "github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
)

// SyntheticAdapter is declarative: the host supplies a bounded typed fixture,
// not an executable callback, command, template or provider endpoint.
// The adapter has no identity, tools, credentials, I/O or state-write API.
type SyntheticAdapter struct {
	model, rules uint64
	items        []Item
}

func NewSyntheticAdapter(model, rules uint64, items []Item) (SyntheticAdapter, error) {
	if model == 0 || rules == 0 || len(items) == 0 || len(items) > maxItems {
		return SyntheticAdapter{}, ErrUnavailable
	}
	for _, item := range items {
		if !validPair(item.Kind, item.Code) || len(item.References) == 0 || len(item.References) > maxReferences {
			return SyntheticAdapter{}, ErrUnavailable
		}
		for n, ref := range item.References {
			if !boundedAlias(ref) || slices.Contains(item.References[:n], ref) {
				return SyntheticAdapter{}, ErrUnavailable
			}
		}
	}
	return SyntheticAdapter{model: model, rules: rules, items: cloneItems(items)}, nil
}

func validPair(kind Kind, code Code) bool {
	switch kind {
	case Fact:
		return code == Recorded || code == ReviewSignal || code == SupportedRelation
	case Inference:
		return code == PossibleFollowUp
	case Suggestion:
		return code == ManualReview
	case Unknown:
		return code == CauseUnconfirmed
	default:
		return false
	}
}

func boundedAlias(ref Ref) bool {
	if len(ref) < 2 || len(ref) > 4 || (ref[0] != 'e' && ref[0] != 'r') || ref[1] < '1' || ref[1] > '9' {
		return false
	}
	for i := 2; i < len(ref); i++ {
		if ref[i] < '0' || ref[i] > '9' {
			return false
		}
	}
	return true
}

// SyntheticSource must return a coherent current snapshot containing only
// synthetic evidence. It runs in the host, not the adapter. Embedded Snapshot
// retains #9's exact reader, policy, and projection checks.
type SyntheticSnapshot struct {
	Snapshot
	SyntheticOnly bool
}

type SyntheticSource func(context.Context, iv.Reader) (SyntheticSnapshot, error)

type OfflineOutcome string

const (
	HumanReviewRequired OfflineOutcome = "human_review_required"
	SyntheticResult     OfflineOutcome = "synthetic_result"
)

// OfflineReview never reports a model pass. An unavailable outcome has no
// evidence, partial items, or backend error details.
type OfflineReview struct {
	Outcome OfflineOutcome
	Result  Result
}

// PreparedOffline is process-local, caller-held and opaque. It stores only
// bounded fixture items, the reader and the sealed version/view marker, not a
// copy of evidence or any retrievable server handle.
type PreparedOffline struct {
	owner  *OfflineService
	reader iv.Reader
	marker stamp
	items  []Item
}

// OfflineService is opt-in and separate from the existing cached advice API.
// Neither stage saves a result to a cache, database, file or remote service.
type OfflineService struct {
	source  Source
	adapter SyntheticAdapter
	slots   chan struct{}
}

func NewOffline(enabled bool, source SyntheticSource, adapter SyntheticAdapter) (*OfflineService, error) {
	if !enabled || source == nil || adapter.model == 0 || adapter.rules == 0 || len(adapter.items) == 0 {
		return nil, ErrUnavailable
	}
	s := &OfflineService{adapter: adapter, slots: make(chan struct{}, maxGenerators)}
	s.source = func(ctx context.Context, who iv.Reader) (Snapshot, error) {
		snap, err := source(ctx, who)
		if err != nil || !snap.SyntheticOnly {
			return Snapshot{}, ErrUnavailable
		}
		return snap.Snapshot, nil
	}
	return s, nil
}

// Prepare checks authorization and versions before invoking the fixture, then
// rechecks the exact permitted view before producing an opaque review object.
// A nil object means use the manual path; it is not a model failure or pass.
func (s *OfflineService) Prepare(ctx context.Context, who iv.Reader) *PreparedOffline {
	if s == nil || ctx.Err() != nil {
		return nil
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return nil
	}
	before, mark, err := loadView(ctx, s.source, who)
	if err != nil || len(before.input.Evidence) == 0 || mark.versions.Model != s.adapter.model || mark.versions.Rules != s.adapter.rules {
		return nil
	}
	// These copies and opaque aliases are the only data the fixture sees.
	items, err := invoke(ctx, s.adapter.reply, cloneInput(before.input))
	if err != nil || !validItems(before.input, items) {
		return nil
	}
	current, check, err := loadView(ctx, s.source, who)
	if err != nil || check != mark || !validItems(current.input, items) || ctx.Err() != nil {
		return nil
	}
	return &PreparedOffline{owner: s, reader: who, marker: mark, items: items}
}

func (a SyntheticAdapter) reply(ctx context.Context, input Input) ([]Item, error) {
	if ctx.Err() != nil || !validItems(input, a.items) {
		return nil, ErrUnavailable
	}
	return cloneItems(a.items), nil
}

// Review checks current grants, policy, projection, model/rules revisions and
// every item reference before each disclosure (including repeated retrieval).
// This is an in-process result, not a downloadable or persisted artifact.
func (s *OfflineService) Review(ctx context.Context, who iv.Reader, prepared *PreparedOffline) OfflineReview {
	manual := OfflineReview{Outcome: HumanReviewRequired}
	if s == nil || prepared == nil || prepared.owner != s || prepared.reader != who || ctx.Err() != nil {
		return manual
	}
	view, mark, err := loadView(ctx, s.source, who)
	if err != nil || mark != prepared.marker || !validItems(view.input, prepared.items) || ctx.Err() != nil {
		return manual
	}
	return OfflineReview{Outcome: SyntheticResult, Result: Result{Evidence: view.input, Items: cloneItems(prepared.items)}}
}
