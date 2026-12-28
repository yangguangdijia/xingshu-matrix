// Package investigationbridge provides Matrix's offline boundary for shared
// evidence references and human review intake. It does not execute requests.
package investigationbridge

import (
	"context"
	"errors"
	"slices"
	"strings"

	ai "github.com/yangguangdijia/xingshu-matrix/server/internal/auditinvestigation"
	ih "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationhandoff"
	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

var (
	ErrInvalid      = errors.New("invalid Matrix bridge request")
	ErrUnauthorized = errors.New("current Matrix item authorization unavailable or denied")
	ErrConflict     = errors.New("Matrix manual request binding conflict")
	ErrUnavailable  = errors.New("Matrix intake outcome unavailable")
)

const Audience = "matrix"
const maxEvidenceRefs = 16

type Projection struct {
	TenantID, SubjectID, ID, Version, PermissionVersion string
}

type EvidenceRef struct {
	ScopeID      string `json:"scope_id"`
	ScopeVersion string `json:"scope_version"`
	ItemID       string `json:"item_id"`
	ItemVersion  string `json:"item_version"`
}

type Purpose string

const (
	ReadAdvice          Purpose = "read_advice"
	RecordManualRequest Purpose = "record_manual_request"
)

type ReviewReason string

const (
	UncertainEvidence   ReviewReason = "uncertain_evidence"
	ConflictingEvidence ReviewReason = "conflicting_evidence"
	UnconfirmedResult   ReviewReason = "unconfirmed_result"
)

type ManualRequest struct {
	ID       string
	ScopeID  string
	Reason   ReviewReason
	Evidence []EvidenceRef
}

type ReceiptState string

const (
	Received ReceiptState = "received"
	NotFound ReceiptState = "not_found"
)

// Received is a durable intake receipt, not approval, resolution or execution.
// NotFound proves absence for the authorized lookup, not permission to resend.
type Receipt struct {
	RequestID string
	State     ReceiptState
}

// Snapshot pins the current authorized view, policy and internal evidence
// catalog. Version binds the projection and its disclosure policy; every
// relevant catalog, disclosure-policy or representation change invalidates the
// old projection. PermissionVersion changes on relevant authorization change.
// The adapter supplies these values from trusted state, never from the request.
type Snapshot struct {
	Projection Projection
	Dataset    *ai.Dataset
	Catalog    ih.Catalog
}

// Binding maps an issued opaque reference to an exact scope-local work item
// and an admitted audit stage. Current scoped/item versions and allowed
// purposes must be resolved by the transaction adapter, not the caller.
type Binding struct {
	Public EvidenceRef
	Work   wf.LocalRef
	Record ai.Ref
}

// RequestKey is scoped to the authenticated tenant and subject. An attempt ID
// is not part of this key or the request binding.
type RequestKey struct {
	TenantID, SubjectID, RequestID string
}

// Registration is the minimal durable intake record. Evidence is normalized
// into canonical order. It contains no raw record or work identifiers.
type Registration struct {
	Key                                                RequestKey
	Audience                                           string
	ProjectionID, ProjectionVersion, PermissionVersion string
	ScopeID                                            string
	Reason                                             ReviewReason
	Evidence                                           []EvidenceRef
}

// IntakeAudit is appended once, atomically with the first registration. The
// adapter supplies its own trusted audit timestamp; there is no client clock.
type IntakeAudit struct {
	Key      RequestKey
	Audience string
	Action   Purpose
}

// Tx belongs to one coherent authorization and storage fence. Snapshot and
// AuthorizeItem must use current data and grants and hold them until finish.
// AuthorizeItem must positively check the verified service delegation, exact
// authenticated subject, current read visibility, scope and item versions, the
// audience, purpose, code and per-item disclosure policy. It resolves only
// aliases issued for the requested projection, never arbitrary external IDs.
// The same scope alias must resolve to the same exact active work in a snapshot.
// An authoritative not-found is represented by found=false and a nil error.
// ReadRegistration must observe committed intake; the Store serializes the key
// (including its absence) across readers and writers when one is supplied.
// InsertRegistration must persist both records or neither, append the audit
// exactly once, and never overwrite or trigger an investigation action.
type Tx interface {
	Actor() wf.Actor
	Snapshot(context.Context, string) (Snapshot, error)
	AuthorizeItem(context.Context, Snapshot, string, Purpose, string, EvidenceRef) (Binding, error)
	ReadRegistration(context.Context, RequestKey) (Registration, bool, error)
	InsertRegistration(context.Context, Registration, IntakeAudit) error
}

// Store authenticates the calling service and its delegated human actor from
// trusted context for the fixed audience. It must keep authorization, catalog
// and registration decisions current through one transaction, including for
// retries and lookups. An unresolved commit is an error, not a receipt. The
// callbacks are synchronous and must not be reused outside that transaction.
// This package supplies no network, identity or default storage adapter.
type Store interface {
	Within(context.Context, string, func(Tx) error) error
	WithinRequest(context.Context, string, string, func(Tx, RequestKey) error) error
}

type Service struct{ store Store }

func New(store Store) (*Service, error) {
	if store == nil {
		return nil, ErrUnavailable
	}
	return &Service{store: store}, nil
}

// AuthorizedItems returns only the requested opaque metadata, all or nothing.
// It is a read-only authority seam compatible with the Warden domain fields.
func (s *Service) AuthorizedItems(ctx context.Context, p Projection, purpose Purpose, code string, items []EvidenceRef) ([]EvidenceRef, error) {
	ordered, err := normalize(p, items)
	if err != nil || !validPurpose(purpose, code) || (purpose == RecordManualRequest && !oneScope(ordered, ordered[0].ScopeID)) {
		return nil, ErrInvalid
	}
	if s == nil || s.store == nil || ctx.Err() != nil {
		return nil, ErrUnauthorized
	}
	granted := false
	err = s.store.Within(ctx, Audience, func(tx Tx) error {
		if err := authorize(ctx, tx, p, purpose, code, ordered); err != nil {
			return err
		}
		granted = true
		return nil
	})
	if err != nil || !granted || ctx.Err() != nil {
		return nil, ErrUnauthorized
	}
	return ordered, nil
}

func authorize(ctx context.Context, tx Tx, p Projection, purpose Purpose, code string, items []EvidenceRef) error {
	if tx == nil || ctx.Err() != nil || tx.Actor() != (wf.Actor{Tenant: p.TenantID, Subject: p.SubjectID}) {
		return ErrUnauthorized
	}
	snapshot, err := tx.Snapshot(ctx, p.ID)
	if err != nil || snapshot.Projection != p || snapshot.Dataset == nil || snapshot.Catalog.Case().Tenant != p.TenantID {
		return ErrUnauthorized
	}
	works := make(map[string]wf.LocalRef)
	for _, item := range items {
		binding, err := tx.AuthorizeItem(ctx, snapshot, Audience, purpose, code, item)
		if err != nil || binding.Public != item || binding.Work.Tenant != p.TenantID ||
			binding.Record.Domain.Origin.Tenant != p.TenantID || item.ScopeID == binding.Work.Scope || item.ItemID == binding.Record.AuditID {
			return ErrUnauthorized
		}
		if prior, ok := works[item.ScopeID]; ok && prior != binding.Work {
			return ErrUnauthorized
		}
		works[item.ScopeID] = binding.Work
		key, admitted := snapshot.Dataset.AdmittedKey(binding.Record)
		if !admitted || key.Scope.Tenant != p.TenantID || key.Scope.ID != binding.Work.Scope || item.ItemID == key.ID {
			return ErrUnauthorized
		}
		basis, active := snapshot.Catalog.Local(binding.Work)
		if !active || !slices.Contains(basis.Evidence, wf.EvidenceRef{Scope: key.Scope.ID, ID: key.ID}) {
			return ErrUnauthorized
		}
	}
	if ctx.Err() != nil {
		return ErrUnauthorized
	}
	return nil
}

func normalize(p Projection, items []EvidenceRef) ([]EvidenceRef, error) {
	if !validRefs(p.TenantID, p.SubjectID, p.ID, p.Version, p.PermissionVersion) || len(items) == 0 || len(items) > maxEvidenceRefs {
		return nil, ErrInvalid
	}
	ordered := slices.Clone(items)
	seen := make(map[[2]string]struct{}, len(items))
	for _, item := range ordered {
		if !validRefs(item.ScopeID, item.ScopeVersion, item.ItemID, item.ItemVersion) {
			return nil, ErrInvalid
		}
		pair := [2]string{item.ScopeID, item.ItemID}
		if _, exists := seen[pair]; exists {
			return nil, ErrInvalid
		}
		seen[pair] = struct{}{}
	}
	slices.SortFunc(ordered, func(a, b EvidenceRef) int {
		if cmp := strings.Compare(a.ScopeID, b.ScopeID); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.ItemID, b.ItemID)
	})
	return ordered, nil
}

func oneScope(items []EvidenceRef, scope string) bool {
	for _, item := range items {
		if item.ScopeID != scope || item.ScopeVersion != items[0].ScopeVersion {
			return false
		}
	}
	return len(items) > 0
}

func validPurpose(purpose Purpose, code string) bool {
	switch purpose {
	case ReadAdvice:
		return code == "verify_evidence" || code == "collect_more_evidence" || code == "seek_human_review"
	case RecordManualRequest:
		return code == string(UncertainEvidence) || code == string(ConflictingEvidence) || code == string(UnconfirmedResult)
	default:
		return false
	}
}

func validRefs(values ...string) bool {
	for _, value := range values {
		if len(value) == 0 || len(value) > 128 {
			return false
		}
		for i := 0; i < len(value); i++ {
			c := value[i]
			if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
				continue
			}
			if i == 0 || (c != '.' && c != '_' && c != ':' && c != '-') {
				return false
			}
		}
	}
	return true
}
