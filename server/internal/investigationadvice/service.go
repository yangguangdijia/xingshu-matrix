// Package investigationadvice builds and checks offline, read-only advice.
package investigationadvice

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	ai "github.com/yangguangdijia/xingshu-matrix/server/internal/auditinvestigation"
	iv "github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
)

var ErrUnavailable = errors.New("investigation advice unavailable")

// Versions must not be reused after a change. Projection is the version of
// this reader's policy-permitted view, not a tenant-wide change counter.
// The source must advance it even if changed visible identities happen to
// produce the same display fields.
type Versions struct{ Permission, Policy, Projection, Model, Rules uint64 }

// Snapshot is trusted immutable state for one authenticated Reader. A source
// must resolve coherent current grants, policy and data in one read.
type Snapshot struct {
	Reader                   iv.Reader
	Versions                 Versions
	Dataset                  *ai.Dataset
	Relations                []ai.Relation
	ReadScopes, AdviceScopes []iv.Scope
}

type Source func(context.Context, iv.Reader) (Snapshot, error)

type Ref string
type Evidence struct {
	Ref    Ref
	Minute time.Time
	Signal iv.Signal
}
type Relation struct {
	Ref, Left, Right Ref
	Basis            []Ref
}
type Input struct {
	Evidence  []Evidence
	Relations []Relation
}
type Kind string
type Code string

const (
	Fact              Kind = "fact"
	Inference         Kind = "inference"
	Suggestion        Kind = "suggestion"
	Unknown           Kind = "unknown"
	Recorded          Code = "recorded"
	ReviewSignal      Code = "review_signal"
	SupportedRelation Code = "supported_relation"
	PossibleFollowUp  Code = "possible_follow_up"
	ManualReview      Code = "manual_review"
	CauseUnconfirmed  Code = "cause_unconfirmed"
)

type Item struct {
	Kind       Kind
	Code       Code
	References []Ref
}
type Adapter func(context.Context, Input) ([]Item, error)
type Result struct {
	Evidence Input
	Items    []Item
}
type Handle string

// Resolution is available only to trusted review code and is never a wire result.
type Resolution struct {
	Record    *ai.Ref       `json:"-"`
	Relations []ai.Relation `json:"-"`
}

// Resolve is for trusted human review code, never the advice adapter. The
// supplied reader must be authenticated by the same trusted source as Get.
func (s *Service) Resolve(ctx context.Context, who iv.Reader, handle Handle, ref Ref) (Resolution, error) {
	current, _, err := s.revalidate(ctx, who, handle)
	if err != nil || len(ref) < 2 || len(ref) > 4 {
		return Resolution{}, ErrUnavailable
	}
	index, err := strconv.Atoi(string(ref[1:]))
	if err != nil || index <= 0 || strconv.Itoa(index) != string(ref[1:]) {
		return Resolution{}, ErrUnavailable
	}
	switch ref[0] {
	case 'e':
		if index <= len(current.records) {
			record := current.records[index-1]
			return Resolution{Record: &record}, nil
		}
	case 'r':
		if index <= len(current.relations) {
			return Resolution{Relations: current.relations[index-1]}, nil
		}
	}
	return Resolution{}, ErrUnavailable
}

const (
	maxEvidence   = 128
	maxRelations  = 64
	maxScopes     = 128
	maxItems      = 24
	maxReferences = 8
	// Raw budgets apply only to already visible provenance. Business limits
	// below count distinct assertions and distinct basis references instead.
	maxRawClaimsPerEdge = 512
	maxRawBasisPerClaim = 256
	maxResults          = 64
	maxGenerators       = 4
	resultLifetime      = 15 * time.Minute
	adapterTimeout      = 5 * time.Second
)

type checkedView struct {
	input     Input
	records   []ai.Ref
	relations [][]ai.Relation
}

type stamp struct {
	versions Versions
	payload  [32]byte
}
type entry struct {
	reader  iv.Reader
	stamp   stamp
	items   []Item
	expires time.Time
}

// Service keeps short-lived, in-process results. A successful read represents
// the last coherent source read, not an atomic authorization-and-delivery
// transaction. The adapter is trusted local code: it must honor cancellation,
// never retain input, and relinquish ownership of output on return.
type Service struct {
	source  Source
	adapter Adapter
	slots   chan struct{}
	mu      sync.Mutex
	results map[Handle]*entry
}

func New(source Source, adapter Adapter) *Service {
	return &Service{source: source, adapter: adapter, slots: make(chan struct{}, maxGenerators), results: make(map[Handle]*entry)}
}

func (s *Service) Generate(ctx context.Context, who iv.Reader) (Handle, Result, error) {
	if s == nil || s.adapter == nil || ctx.Err() != nil {
		return "", Result{}, ErrUnavailable
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return "", Result{}, ErrUnavailable
	}
	before, marker, err := s.load(ctx, who)
	if err != nil || len(before.input.Evidence) == 0 {
		return "", Result{}, ErrUnavailable
	}
	input := cloneInput(before.input)
	raw, err := invoke(ctx, s.adapter, input)
	if err != nil || !validItems(before.input, raw) {
		return "", Result{}, ErrUnavailable
	}
	items := cloneItems(raw)
	after, current, err := s.load(ctx, who)
	if err != nil || len(after.input.Evidence) == 0 || marker != current {
		return "", Result{}, ErrUnavailable
	}
	var nonce [24]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", Result{}, ErrUnavailable
	}
	handle := Handle(hex.EncodeToString(nonce[:]))
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for key, result := range s.results {
		if !now.Before(result.expires) {
			delete(s.results, key)
		}
	}
	if len(s.results) >= maxResults || s.results[handle] != nil || ctx.Err() != nil {
		return "", Result{}, ErrUnavailable
	}
	s.results[handle] = &entry{reader: who, stamp: current, items: items, expires: now.Add(resultLifetime)}
	return handle, Result{Evidence: after.input, Items: cloneItems(items)}, nil
}

func invoke(ctx context.Context, adapter Adapter, input Input) (items []Item, err error) {
	// Only cancellation and an earlier deadline cross into the offline adapter.
	limit := time.Now().Add(adapterTimeout)
	if caller, ok := ctx.Deadline(); ok && caller.Before(limit) {
		limit = caller
	}
	isolated, cancel := context.WithDeadline(context.Background(), limit)
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	defer cancel()
	defer func() {
		if recover() != nil {
			items, err = nil, ErrUnavailable
		}
	}()
	if ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	items, err = adapter(isolated, input)
	if err != nil || isolated.Err() != nil || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	return items, nil
}

func (s *Service) Get(ctx context.Context, who iv.Reader, handle Handle) (Result, error) {
	current, items, err := s.revalidate(ctx, who, handle)
	if err != nil {
		return Result{}, err
	}
	return Result{Evidence: current.input, Items: cloneItems(items)}, nil
}

func (s *Service) revalidate(ctx context.Context, who iv.Reader, handle Handle) (checkedView, []Item, error) {
	if s == nil || len(handle) != 48 || ctx.Err() != nil {
		return checkedView{}, nil, ErrUnavailable
	}
	s.mu.Lock()
	cached := s.results[handle]
	if cached == nil || cached.reader != who {
		s.mu.Unlock()
		return checkedView{}, nil, ErrUnavailable
	}
	if !time.Now().Before(cached.expires) {
		delete(s.results, handle)
		s.mu.Unlock()
		return checkedView{}, nil, ErrUnavailable
	}
	s.mu.Unlock()
	view, marker, err := s.load(ctx, who)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.results[handle] != cached || ctx.Err() != nil {
		return checkedView{}, nil, ErrUnavailable
	}
	if !time.Now().Before(cached.expires) || (err == nil && marker != cached.stamp) {
		delete(s.results, handle)
		return checkedView{}, nil, ErrUnavailable
	}
	// A canceled or failed read proves nothing about the cached snapshot.
	if err != nil || len(view.input.Evidence) == 0 {
		return checkedView{}, nil, ErrUnavailable
	}
	return view, cached.items, nil
}

func (s *Service) load(ctx context.Context, who iv.Reader) (checkedView, stamp, error) {
	return loadView(ctx, s.source, who)
}

func loadView(ctx context.Context, source Source, who iv.Reader) (checkedView, stamp, error) {
	if source == nil || ctx.Err() != nil || !validIdentity(who.Tenant) || !validIdentity(who.Subject) {
		return checkedView{}, stamp{}, ErrUnavailable
	}
	snap, err := source(ctx, who)
	v := snap.Versions
	if err != nil || snap.Reader != who || snap.Dataset == nil || v.Permission == 0 || v.Policy == 0 || v.Projection == 0 || v.Model == 0 || v.Rules == 0 ||
		len(snap.ReadScopes) > maxScopes || len(snap.AdviceScopes) > maxScopes {
		return checkedView{}, stamp{}, ErrUnavailable
	}
	// The intersection is applied before grouping, including relation proof.
	allowed := make(map[iv.Scope]bool, len(snap.AdviceScopes))
	for _, scope := range snap.AdviceScopes {
		if scope.Tenant == who.Tenant && slices.Contains(snap.ReadScopes, scope) {
			allowed[scope] = true
		}
	}
	page, origins, err := snap.Dataset.ProjectWithOrigins(ctx, who, func(_ context.Context, reader iv.Reader, scope iv.Scope) (bool, error) {
		return reader == who && allowed[scope], nil
	}, snap.Relations, iv.PageRequest{Limit: 100})
	if err != nil || ctx.Err() != nil || page.HasMore {
		return checkedView{}, stamp{}, ErrUnavailable
	}
	view := checkedView{}
	if len(origins) != len(page.Incidents) {
		return checkedView{}, stamp{}, ErrUnavailable
	}
	for i, origin := range origins {
		group := page.Incidents[i]
		if len(origin.Records) != len(group.Timeline) || len(origin.Relations) != len(group.Relations) ||
			len(origin.Records) > maxEvidence-len(view.records) || len(origin.Relations) > maxRelations-len(view.relations) {
			return checkedView{}, stamp{}, ErrUnavailable
		}
		view.records = append(view.records, origin.Records...)
		for _, claims := range origin.Relations {
			canonical, ok := distinctClaims(claims)
			if !ok {
				return checkedView{}, stamp{}, ErrUnavailable
			}
			view.relations = append(view.relations, canonical)
		}
	}
	// Seal the exact visible identities as well as the rendered page. The
	// digest and provenance are not part of either wire result or model input.
	payload, err := json.Marshal(struct {
		Page      iv.Page
		Records   []ai.Ref
		Relations [][]ai.Relation
	}{page, view.records, view.relations})
	if err != nil || ctx.Err() != nil {
		return checkedView{}, stamp{}, ErrUnavailable
	}
	marker := stamp{versions: v, payload: sha256.Sum256(payload)}
	input, ok := minimize(page)
	if ok {
		view.input = input
	}
	return view, marker, nil
}

func distinctClaims(claims []ai.Relation) ([]ai.Relation, bool) {
	if len(claims) == 0 || len(claims) > maxRawClaimsPerEdge {
		return nil, false
	}
	for i := range claims {
		claim := &claims[i]
		if len(claim.Basis) == 0 || len(claim.Basis) > maxRawBasisPerClaim {
			return nil, false
		}
		// These relations are undirected and their basis is a set. The
		// projection origin owns the basis copies, not the trusted source.
		if compareRef(claim.From, claim.To) > 0 {
			claim.From, claim.To = claim.To, claim.From
		}
		slices.SortFunc(claim.Basis, compareRef)
		claim.Basis = slices.Compact(claim.Basis)
		if len(claim.Basis) > maxReferences {
			return nil, false
		}
	}
	slices.SortFunc(claims, compareClaims)
	claims = slices.CompactFunc(claims, func(a, b ai.Relation) bool { return compareClaims(a, b) == 0 })
	if len(claims) > maxReferences {
		return nil, false
	}
	return claims, true
}

func compareDomain(a, b ai.Domain) int {
	if n := cmp.Compare(a.Origin.Tenant, b.Origin.Tenant); n != 0 {
		return n
	}
	if n := cmp.Compare(a.Origin.Source, b.Origin.Source); n != 0 {
		return n
	}
	if n := cmp.Compare(a.Origin.Cluster, b.Origin.Cluster); n != 0 {
		return n
	}
	return cmp.Compare(a.Namespace, b.Namespace)
}

func compareRef(a, b ai.Ref) int {
	if n := compareDomain(a.Domain, b.Domain); n != 0 {
		return n
	}
	if n := cmp.Compare(a.AuditID, b.AuditID); n != 0 {
		return n
	}
	return cmp.Compare(a.Stage, b.Stage)
}

func compareClaims(a, b ai.Relation) int {
	if n := compareDomain(a.Owner, b.Owner); n != 0 {
		return n
	}
	if n := compareRef(a.From, b.From); n != 0 {
		return n
	}
	if n := compareRef(a.To, b.To); n != 0 {
		return n
	}
	if n := cmp.Compare(a.RuleVersion, b.RuleVersion); n != 0 {
		return n
	}
	if n := cmp.Compare(a.Reason, b.Reason); n != 0 {
		return n
	}
	return slices.CompareFunc(a.Basis, b.Basis, compareRef)
}

func validIdentity(s string) bool {
	return s != "" && s != "*" && len(s) <= 256 && strings.TrimSpace(s) == s
}

func cloneInput(src Input) Input {
	out := Input{Evidence: slices.Clone(src.Evidence), Relations: slices.Clone(src.Relations)}
	for i := range out.Relations {
		out.Relations[i].Basis = slices.Clone(out.Relations[i].Basis)
	}
	return out
}
func cloneItems(src []Item) []Item {
	out := slices.Clone(src)
	for i := range out {
		out[i].References = slices.Clone(out[i].References)
	}
	return out
}
