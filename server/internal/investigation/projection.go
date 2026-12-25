// Package investigation builds an internal, read-only view of scoped evidence.
package investigation

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"
)

// Scope is a canonical integration-supplied tenant and an exact scope within it.
// Scope identifiers do not imply hierarchy or wildcard access.
type Scope struct {
	Tenant string
	ID     string
}

// Reader is the identity bound to an authenticated subject and tenant by a
// trusted caller, not by request parameters. This package does not authenticate.
type Reader struct {
	Tenant  string
	Subject string
}

// ReadAuthorizer makes a positive investigation read decision for this reader
// and exact scope. false or any error is a denial. Project reuses one decision
// per checked scope within a call. The callback must use a consistent policy
// view if needed; Project does not acquire or verify a policy snapshot.
type ReadAuthorizer func(ctx context.Context, reader Reader, scope Scope) (bool, error)

// EvidenceKey identifies one record within one scope. It never leaves the
// projection. Callers with multiple sources must namespace IDs within a scope.
type EvidenceKey struct {
	Scope Scope
	ID    string
}

// Signal is a scope-local observation, not a persisted incident lifecycle state.
type Signal string

const (
	SignalObserved    Signal = "observed"
	SignalNeedsReview Signal = "needs_review"
)

// Evidence contains only classified, independently displayable facts about its
// own scope. Producers must not derive these fields from unavailable evidence.
// Classified must default to false when the scope or classification is uncertain.
type Evidence struct {
	Key        EvidenceKey
	Classified bool
	ObservedAt time.Time
	Signal     Signal
}

// RelationReason is a display-safe rationale code, never raw input text.
type RelationReason string

const ReasonSharedObservation RelationReason = "shared_observation"

// Relation asserts an undirected association. Its own scope and all endpoints
// and basis records must be visible. Basis must list all evidence required for
// this assertion; a globally correlated group or incomplete basis is not valid
// input. It must include at least one record, which may also be an endpoint.
// RuleVersion and Reason describe the relation rule, not an incident revision.
type Relation struct {
	Scope       Scope
	Classified  bool
	From        EvidenceKey
	To          EvidenceKey
	Basis       []EvidenceKey
	RuleVersion uint16
	Reason      RelationReason
}

// PageRequest is an offset into the visible, sorted incidents of this call.
// A zero limit means 50. Explicit limits must be 1 through 100.
type PageRequest struct {
	Offset int
	Limit  int
}

// Page describes only the current visible projection. Offsets are not cursors
// or continuity guarantees across data or permission changes.
type Page struct {
	Incidents []IncidentView `json:"incidents"`
	Total     int            `json:"total"`
	HasMore   bool           `json:"has_more"`
}

// IncidentView is a connected component of visible evidence and proved
// relationships, including every visible record used as proof. Status describes
// visible signals only, never a global incident's state.
type IncidentView struct {
	LastObservedAt time.Time      `json:"last_observed_at"`
	Status         Signal         `json:"status"`
	EvidenceCount  int            `json:"evidence_count"`
	ScopeCount     int            `json:"scope_count"`
	Timeline       []EvidenceView `json:"timeline"`
	Relations      []RelationView `json:"relations"`
}

// EvidenceView includes only locally displayable fields. ScopeIndex is assigned
// by first appearance within the visible timeline, not an identifier or token.
type EvidenceView struct {
	ObservedAt time.Time `json:"observed_at"`
	Signal     Signal    `json:"signal"`
	ScopeIndex int       `json:"scope_index"`
}

// RelationView references endpoints and supporting evidence by their one-based
// positions in the visible timeline, never by internal IDs.
type RelationView struct {
	Left        int            `json:"left"`
	Right       int            `json:"right"`
	Basis       []int          `json:"basis"`
	RuleVersion uint16         `json:"rule_version"`
	Reason      RelationReason `json:"reason"`
}

var ErrInvalidPage = errors.New("invalid investigation page")

// Project builds one page from immutable inputs and fresh per-call decisions.
// It does not retain or revalidate a returned view, and an offset must not be
// treated as a durable or permission-bearing reference across calls.
func Project(ctx context.Context, reader Reader, authorize ReadAuthorizer, evidence []Evidence, relations []Relation, request PageRequest) (Page, error) {
	return projectPage(ctx, reader, authorize, evidence, relations, request, nil)
}

// Origin records the exact inputs used to render one authorized incident.
// RelationRows indexes the input slice; duplicate authorized assertions are
// all retained for the trusted caller. This is not a serializable view.
type Origin struct {
	Evidence     []EvidenceKey `json:"-"`
	RelationRows [][]int       `json:"-"`
}

// ProjectWithOrigins returns a page and its same-call origins, for trusted
// internal consumers only. It applies exactly the same visibility rules.
func ProjectWithOrigins(ctx context.Context, reader Reader, authorize ReadAuthorizer, evidence []Evidence, relations []Relation, request PageRequest) (Page, []Origin, error) {
	var origins []Origin
	page, err := projectPage(ctx, reader, authorize, evidence, relations, request, &origins)
	if err != nil {
		return page, nil, err
	}
	return page, origins, nil
}

func projectPage(ctx context.Context, reader Reader, authorize ReadAuthorizer, evidence []Evidence, relations []Relation, request PageRequest, origins *[]Origin) (Page, error) {
	empty := Page{Incidents: []IncidentView{}}
	if request.Offset < 0 || request.Limit < 0 || request.Limit > 100 {
		return empty, ErrInvalidPage
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	if authorize == nil || !validID(reader.Tenant) || !validID(reader.Subject) {
		return empty, nil
	}

	decisions := make(map[Scope]bool)
	canRead := func(scope Scope) bool {
		if scope.Tenant != reader.Tenant || !validID(scope.ID) || ctx.Err() != nil {
			return false
		}
		if allowed, ok := decisions[scope]; ok {
			return allowed
		}
		allowed, err := authorize(ctx, reader, scope)
		decisions[scope] = allowed && err == nil
		return decisions[scope]
	}
	visible := visibleEvidence(evidence, canRead)
	index := make(map[EvidenceKey]int, len(visible))
	for i, item := range visible {
		index[item.Key] = i
	}
	links := visibleRelations(relations, index, canRead, origins != nil)
	groups := groupEvidence(len(visible), links)
	// Groups are discovered by the first visible timeline entry. Preserve that
	// visible-only tie-break when the latest observation times are equal.
	slices.SortStableFunc(groups, func(a, b component) int {
		return visible[b.members[len(b.members)-1]].ObservedAt.Compare(visible[a.members[len(a.members)-1]].ObservedAt)
	})

	limit := request.Limit
	if limit == 0 {
		limit = 50
	}
	result := empty
	result.Total = len(groups)
	if request.Offset < result.Total {
		end := request.Offset + min(limit, result.Total-request.Offset)
		result.HasMore = end < result.Total
		result.Incidents = make([]IncidentView, 0, end-request.Offset)
		for _, group := range groups[request.Offset:end] {
			result.Incidents = append(result.Incidents, group.view(visible))
			if origins != nil {
				*origins = append(*origins, group.origin(visible))
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return empty, err
	}
	return result, nil
}

func validID(id string) bool {
	return id != "" && id != "*" && strings.TrimSpace(id) == id
}

func visibleEvidence(evidence []Evidence, canRead func(Scope) bool) []Evidence {
	unique := make(map[EvidenceKey]Evidence)
	conflicts := make(map[EvidenceKey]bool)
	for _, item := range evidence {
		if !item.Classified || !validID(item.Key.ID) ||
			(item.Signal != SignalObserved && item.Signal != SignalNeedsReview) || item.ObservedAt.IsZero() {
			continue
		}
		item.ObservedAt = item.ObservedAt.UTC()
		if year := item.ObservedAt.Year(); year < 1 || year > 9999 || !canRead(item.Key.Scope) {
			continue
		}
		if prior, ok := unique[item.Key]; ok {
			if !item.ObservedAt.Equal(prior.ObservedAt) || item.Signal != prior.Signal {
				conflicts[item.Key] = true
			}
			continue
		}
		unique[item.Key] = item
	}
	visible := make([]Evidence, 0, len(unique))
	for key, item := range unique {
		if !conflicts[key] {
			visible = append(visible, item)
		}
	}
	slices.SortFunc(visible, func(a, b Evidence) int {
		if byTime := a.ObservedAt.Compare(b.ObservedAt); byTime != 0 {
			return byTime
		}
		if byScope := cmp.Compare(a.Key.Scope.ID, b.Key.Scope.ID); byScope != 0 {
			return byScope
		}
		return cmp.Compare(a.Key.ID, b.Key.ID)
	})
	return visible
}

type visibleRelation struct {
	left, right int
	basis       []int
	version     uint16
	reason      RelationReason
	rows        []int
}

func visibleRelations(relations []Relation, index map[EvidenceKey]int, canRead func(Scope) bool, capture bool) []visibleRelation {
	var links []visibleRelation
	for row, relation := range relations {
		if !relation.Classified || len(relation.Basis) == 0 || relation.RuleVersion == 0 || relation.Reason != ReasonSharedObservation {
			continue
		}
		left, leftVisible := index[relation.From]
		right, rightVisible := index[relation.To]
		if !leftVisible || !rightVisible || left == right {
			continue
		}
		basis := visibleBasis(relation.Basis, index)
		if len(basis) == 0 || !canRead(relation.Scope) {
			continue
		}
		link := visibleRelation{left: min(left, right), right: max(left, right), basis: basis, version: relation.RuleVersion, reason: relation.Reason}
		if capture {
			link.rows = []int{row}
		}
		links = append(links, link)
	}
	slices.SortStableFunc(links, compareRelations)
	merged := links[:0]
	for _, link := range links {
		if len(merged) != 0 && compareRelations(merged[len(merged)-1], link) == 0 {
			prior := &merged[len(merged)-1]
			prior.rows = append(prior.rows, link.rows...)
			continue
		}
		merged = append(merged, link)
	}
	return merged
}

func visibleBasis(keys []EvidenceKey, index map[EvidenceKey]int) []int {
	var basis []int
	for _, key := range keys {
		i, ok := index[key]
		if !ok {
			return nil
		}
		basis = append(basis, i)
	}
	slices.Sort(basis)
	return slices.Compact(basis)
}

func compareRelations(a, b visibleRelation) int {
	if byLeft := cmp.Compare(a.left, b.left); byLeft != 0 {
		return byLeft
	}
	if byRight := cmp.Compare(a.right, b.right); byRight != 0 {
		return byRight
	}
	if byVersion := cmp.Compare(a.version, b.version); byVersion != 0 {
		return byVersion
	}
	if byReason := cmp.Compare(a.reason, b.reason); byReason != 0 {
		return byReason
	}
	return slices.Compare(a.basis, b.basis)
}

type component struct {
	members []int
	links   []visibleRelation
}

func groupEvidence(count int, links []visibleRelation) []component {
	parent := make([]int, count)
	size := make([]int, count)
	for i := range parent {
		parent[i], size[i] = i, 1
	}
	root := func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	join := func(left, right int) {
		a, b := root(left), root(right)
		if a == b {
			return
		}
		if size[a] < size[b] {
			a, b = b, a
		}
		parent[b] = a
		size[a] += size[b]
	}
	for _, link := range links {
		join(link.left, link.right)
		for _, proof := range link.basis {
			join(link.left, proof)
		}
	}
	positions := make(map[int]int)
	var groups []component
	for i := range parent {
		r := root(i)
		pos, ok := positions[r]
		if !ok {
			pos = len(groups)
			positions[r] = pos
			groups = append(groups, component{})
		}
		groups[pos].members = append(groups[pos].members, i)
	}
	for _, link := range links {
		pos := positions[root(link.left)]
		groups[pos].links = append(groups[pos].links, link)
	}
	return groups
}

func (c component) view(evidence []Evidence) IncidentView {
	incident := IncidentView{
		LastObservedAt: evidence[c.members[len(c.members)-1]].ObservedAt,
		Status:         SignalObserved, EvidenceCount: len(c.members),
		Timeline: make([]EvidenceView, 0, len(c.members)), Relations: make([]RelationView, 0, len(c.links)),
	}
	scopeOrdinals := make(map[Scope]int)
	for _, member := range c.members {
		item := evidence[member]
		scope, ok := scopeOrdinals[item.Key.Scope]
		if !ok {
			scope = len(scopeOrdinals) + 1
			scopeOrdinals[item.Key.Scope] = scope
		}
		incident.Timeline = append(incident.Timeline, EvidenceView{item.ObservedAt, item.Signal, scope})
		if item.Signal == SignalNeedsReview {
			incident.Status = SignalNeedsReview
		}
	}
	incident.ScopeCount = len(scopeOrdinals)
	position := func(member int) int {
		i, _ := slices.BinarySearch(c.members, member)
		return i + 1
	}
	for _, link := range c.links {
		basis := make([]int, 0, len(link.basis))
		for _, proof := range link.basis {
			basis = append(basis, position(proof))
		}
		incident.Relations = append(incident.Relations, RelationView{
			Left: position(link.left), Right: position(link.right), Basis: basis,
			RuleVersion: link.version, Reason: link.reason,
		})
	}
	return incident
}

func (c component) origin(visible []Evidence) Origin {
	out := Origin{Evidence: make([]EvidenceKey, 0, len(c.members)), RelationRows: make([][]int, 0, len(c.links))}
	for _, i := range c.members {
		out.Evidence = append(out.Evidence, visible[i].Key)
	}
	for _, link := range c.links {
		out.RelationRows = append(out.RelationRows, link.rows)
	}
	return out
}
