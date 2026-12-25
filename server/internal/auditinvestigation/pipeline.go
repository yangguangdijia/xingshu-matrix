// Package auditinvestigation composes the offline audit and investigation packages.
package auditinvestigation

import (
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
)

// Domain is an independently authenticated intake lane, not a claim parsed
// from an event or a name supplied by an investigation reader.
type Domain struct {
	Origin    auditmetadata.Origin
	Namespace string
}

// Mapping binds a trusted domain to the exact canonical investigation scope.
// One origin must be confined to one namespace, including its non-admitted
// records. A raw audit stream shared between scopes is not a supported domain.
type Mapping struct {
	Domain  Domain
	ScopeID string
	Stages  []auditmetadata.Stage
}

// SourceBatch must be attributed to its Domain outside the event payload by a
// trusted router. Each input's Namespace must be that attribution even for an
// unsupported shape, not a namespace guessed from objectRef. Rows without a
// proven lane must not be assigned to one. This package does not authenticate.
type SourceBatch struct {
	Domain Domain
	Rows   []auditmetadata.Input
}

// IntakeStats is an operator-only import summary, never an investigation result.
type IntakeStats struct {
	Sources                       map[Domain]auditmetadata.Counts
	RejectedBatches, RejectedRows int
}

// Ref addresses an admitted stage of one request from one exact domain.
type Ref struct {
	Domain  Domain
	AuditID string
	Stage   auditmetadata.Stage
}

// Relation is a trusted, explicitly verified assertion, not a correlation
// inferred from request IDs. The verifier must supply every required record.
type Relation struct {
	Owner       Domain
	Verified    bool
	From, To    Ref
	Basis       []Ref
	RuleVersion uint16
	Reason      investigation.RelationReason
}

// Dataset contains no source payloads or operator statistics. It needs a fresh
// positive authorization decision before each projection.
type Dataset struct {
	scopes   map[Domain]investigation.Scope
	keys     map[Ref]investigation.EvidenceKey
	refs     map[investigation.EvidenceKey]Ref
	evidence []investigation.Evidence
}

var ErrInvalidMapping = errors.New("invalid audit investigation mapping")

type namespaceIdentity struct {
	tenant, cluster, namespace string
}

func bind(mappings []Mapping) (map[Domain]auditmetadata.Binding, map[Domain]investigation.Scope, error) {
	bindings := make(map[Domain]auditmetadata.Binding, len(mappings))
	scopes := make(map[Domain]investigation.Scope, len(mappings))
	originNamespaces := make(map[auditmetadata.Origin]string)
	namespaceScopes := make(map[namespaceIdentity]investigation.Scope)
	scopeNamespaces := make(map[investigation.Scope]namespaceIdentity)
	for _, spec := range mappings {
		domain := spec.Domain
		if spec.ScopeID == "" || spec.ScopeID == "*" || strings.TrimSpace(spec.ScopeID) != spec.ScopeID ||
			strings.IndexFunc(spec.ScopeID, unicode.IsControl) >= 0 {
			return nil, nil, ErrInvalidMapping
		}
		policy := auditmetadata.Binding{Origin: domain.Origin, Namespaces: []string{domain.Namespace}, Stages: spec.Stages}
		if _, err := auditmetadata.Normalize(policy, nil); err != nil {
			return nil, nil, ErrInvalidMapping
		}
		if _, ok := bindings[domain]; ok {
			return nil, nil, ErrInvalidMapping
		}
		if prior, ok := originNamespaces[domain.Origin]; ok && prior != domain.Namespace {
			return nil, nil, ErrInvalidMapping
		}
		scope := investigation.Scope{Tenant: domain.Origin.Tenant, ID: spec.ScopeID}
		ns := namespaceIdentity{domain.Origin.Tenant, domain.Origin.Cluster, domain.Namespace}
		if prior, ok := namespaceScopes[ns]; ok && prior != scope {
			return nil, nil, ErrInvalidMapping
		}
		if prior, ok := scopeNamespaces[scope]; ok && prior != ns {
			return nil, nil, ErrInvalidMapping
		}
		bindings[domain], scopes[domain] = policy, scope
		originNamespaces[domain.Origin] = domain.Namespace
		namespaceScopes[ns], scopeNamespaces[scope] = scope, ns
	}
	return bindings, scopes, nil
}

// Prepare processes one offline corpus. It merges batches only within an exact
// trusted domain so replays and conflicts can never suppress another domain's
// evidence. Operators, not investigation readers, may receive the second return
// value. No policy, dataset, batches or caller-owned slices are retained across
// calls; inputs must stay immutable during this call.
func Prepare(mappings []Mapping, batches []SourceBatch) (*Dataset, IntakeStats, error) {
	bindings, scopes, err := bind(mappings)
	if err != nil {
		return nil, IntakeStats{}, err
	}
	result := &Dataset{scopes: scopes, keys: make(map[Ref]investigation.EvidenceKey), refs: make(map[investigation.EvidenceKey]Ref)}
	stats := IntakeStats{Sources: make(map[Domain]auditmetadata.Counts)}
	rows := make(map[Domain][]auditmetadata.Input)
	for _, batch := range batches {
		if _, ok := bindings[batch.Domain]; !ok {
			stats.RejectedBatches++
			stats.RejectedRows += len(batch.Rows)
			continue
		}
		for _, input := range batch.Rows {
			// Attribution is supplied separately from objectRef and must agree
			// before a row can affect even the domain's collision accounting.
			if input.Envelope.Origin != batch.Domain.Origin || input.Namespace != batch.Domain.Namespace {
				stats.RejectedRows++
				continue
			}
			rows[batch.Domain] = append(rows[batch.Domain], input)
		}
	}
	for domain, inputs := range rows {
		batch, err := auditmetadata.Normalize(bindings[domain], inputs)
		if err != nil {
			return nil, IntakeStats{}, ErrInvalidMapping
		}
		stats.Sources[domain] = batch.Counts
		for _, record := range batch.Records {
			ref := Ref{Domain: domain, AuditID: record.Key.Request.AuditID, Stage: record.Key.Stage}
			// Upstream validation excludes the delimiter from every key part.
			// Tenant is carried in Scope and never needs to be repeated here.
			key := investigation.EvidenceKey{Scope: scopes[domain], ID: strings.Join([]string{
				domain.Origin.Source, domain.Origin.Cluster, domain.Namespace, ref.AuditID, string(ref.Stage),
			}, "|")}
			signal := investigation.SignalObserved
			if record.ResponseCode >= 400 {
				signal = investigation.SignalNeedsReview
			}
			result.keys[ref] = key
			result.refs[key] = ref
			result.evidence = append(result.evidence, investigation.Evidence{
				Key: key, Classified: true, ObservedAt: record.StageAt, Signal: signal,
			})
		}
	}
	return result, stats, nil
}

// Project returns only B1's visible page. Relations must be supplied by a
// trusted verifier for the same corpus; this method checks reference integrity
// and delegates relation, basis and endpoint visibility to B1.
func (d *Dataset) Project(ctx context.Context, reader investigation.Reader, authorize investigation.ReadAuthorizer, relations []Relation, request investigation.PageRequest) (investigation.Page, error) {
	if d == nil {
		return investigation.Project(ctx, reader, authorize, nil, nil, request)
	}
	translated := d.translate(reader, relations, nil)
	return investigation.Project(ctx, reader, authorize, d.evidence, translated, request)
}

// Origin carries exact stage records and the verified claims underlying each
// rendered edge. Unlike the public page it is for trusted internal use only.
type Origin struct {
	Records   []Ref        `json:"-"`
	Relations [][]Relation `json:"-"`
}

// ProjectWithOrigins returns only provenance for the same authorized page.
func (d *Dataset) ProjectWithOrigins(ctx context.Context, reader investigation.Reader, authorize investigation.ReadAuthorizer, relations []Relation, request investigation.PageRequest) (investigation.Page, []Origin, error) {
	if d == nil {
		page, err := d.Project(ctx, reader, authorize, relations, request)
		return page, nil, err
	}
	var sourceRows []int
	translated := d.translate(reader, relations, &sourceRows)
	page, origins, err := investigation.ProjectWithOrigins(ctx, reader, authorize, d.evidence, translated, request)
	if err != nil {
		return page, nil, err
	}
	out := make([]Origin, 0, len(origins))
	for _, origin := range origins {
		var item Origin
		for _, key := range origin.Evidence {
			ref, ok := d.refs[key]
			if !ok {
				return investigation.Page{}, nil, errors.New("missing projected audit origin")
			}
			item.Records = append(item.Records, ref)
		}
		for _, rows := range origin.RelationRows {
			var claims []Relation
			for _, row := range rows {
				claim := relations[sourceRows[row]]
				claim.Basis = slices.Clone(claim.Basis)
				claims = append(claims, claim)
			}
			item.Relations = append(item.Relations, claims)
		}
		out = append(out, item)
	}
	return page, out, nil
}

func (d *Dataset) translate(reader investigation.Reader, relations []Relation, sourceRows *[]int) []investigation.Relation {
	var translated []investigation.Relation
	for row, relation := range relations {
		if !relation.Verified || len(relation.Basis) == 0 || relation.Owner.Origin.Tenant != reader.Tenant {
			continue
		}
		owner, ownerKnown := d.scopes[relation.Owner]
		from, fromKnown := d.keys[relation.From]
		to, toKnown := d.keys[relation.To]
		if !ownerKnown || !fromKnown || !toKnown || from.Scope.Tenant != owner.Tenant || to.Scope.Tenant != owner.Tenant {
			continue
		}
		basis := make([]investigation.EvidenceKey, 0, len(relation.Basis))
		for _, ref := range relation.Basis {
			key, ok := d.keys[ref]
			if !ok || key.Scope.Tenant != owner.Tenant {
				break
			}
			basis = append(basis, key)
		}
		if len(basis) != len(relation.Basis) {
			continue
		}
		translated = append(translated, investigation.Relation{
			Scope: owner, Classified: true, From: from, To: to, Basis: basis,
			RuleVersion: relation.RuleVersion, Reason: relation.Reason,
		})
		if sourceRows != nil {
			*sourceRows = append(*sourceRows, row)
		}
	}
	return translated
}
