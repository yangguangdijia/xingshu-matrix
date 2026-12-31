package audit

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

var (
	ErrOfflineComplianceDenied  = errors.New("offline compliance projection is not authorized")
	ErrOfflineComplianceInvalid = errors.New("invalid offline compliance manifest or proof")
)

const OfflineComplianceManifestVersion = "matrix.synthetic-compliance/v1"
const maxComplianceClauses = 8
const maxComplianceEntries = 256

const (
	ComplianceReadAudit       = "sensitive_read_audit"
	ComplianceArchiveReadback = "archive_readback"
)

type OfflineComplianceRequest struct {
	ClusterID    int64
	Namespace    string
	ProjectionID uuid.UUID
	Clauses      []string
	From, To     time.Time // [From, To)
}

type OfflineComplianceAccess struct {
	Request       OfflineComplianceRequest
	DestinationID uuid.UUID // zero for a local manifest only
}

type OfflineComplianceGrant struct {
	TenantID, Version uuid.UUID
	SubjectID         int64
	Environment       string
	Synthetic         bool
}

// OfflineComplianceAuthorizer approves the resolved current caller for this
// exact projection, all requested clauses and every included item, including
// the destination when supplied. A changed authorization or projection must
// change Version; unknown or revoked access must not yield an approval.
type OfflineComplianceAuthorizer func(context.Context, *rbac.Principal, OfflineComplianceAccess) (OfflineComplianceGrant, error)

// OfflineComplianceSource must project only currently authorized immutable
// synthetic items before calling this boundary, without pagination or counts
// derived from hidden items. It must not fetch, read, or pass source bodies,
// identities, credentials, evidence from security investigations, or raw audit rows.
type OfflineComplianceSource func(context.Context, OfflineComplianceRequest, OfflineComplianceGrant) (OfflineComplianceSnapshot, error)

type OfflineComplianceSnapshot struct {
	ProjectionID, TenantID, Version uuid.UUID
	ClusterID                       int64
	Environment, Namespace          string
	Synthetic                       bool
	Items                           []OfflineComplianceItem
}

type OfflineComplianceItem struct {
	Clause     string    `json:"clause"`
	Reference  uuid.UUID `json:"reference"` // opaque, local to this projection
	Revision   uint64    `json:"revision"`
	ObservedAt time.Time `json:"observed_at"`
	State      string    `json:"state"` // fixed status only; not compliance pass/fail
}

type OfflineComplianceManifest struct {
	Schema       string                  `json:"schema"`
	Synthetic    bool                    `json:"synthetic"`
	ProjectionID uuid.UUID               `json:"projection_id"`
	Version      uuid.UUID               `json:"projection_version"`
	From         time.Time               `json:"from"`
	To           time.Time               `json:"to"`
	Clauses      []string                `json:"clauses"`
	Items        []OfflineComplianceItem `json:"items"`
}

// OfflineCompliancePackage stays in memory. Digest is the SHA-256 of the
// canonical manifest, not a digest of original material or credentials.
type OfflineCompliancePackage struct {
	Manifest OfflineComplianceManifest
	SHA256   string
}

type OfflineCompliance struct {
	authorize OfflineComplianceAuthorizer
	load      OfflineComplianceSource
}

func NewOfflineCompliance(authorize OfflineComplianceAuthorizer, load OfflineComplianceSource) (*OfflineCompliance, error) {
	if authorize == nil || load == nil {
		return nil, ErrOfflineComplianceDenied
	}
	return &OfflineCompliance{authorize: authorize, load: load}, nil
}

func complianceTime(t time.Time) bool {
	return t.UTC().Year() >= 1971 && t.UTC().Year() <= 9999 && t.Nanosecond()%1000 == 0
}

func normalizeComplianceRequest(r OfflineComplianceRequest) (OfflineComplianceRequest, error) {
	if r.ClusterID <= 0 || !rbac.ValidNamespace(r.Namespace) || r.ProjectionID == uuid.Nil || len(r.Clauses) < 1 || len(r.Clauses) > maxComplianceClauses ||
		!complianceTime(r.From) || !complianceTime(r.To) || !r.To.After(r.From) || r.To.After(time.Now()) || r.To.Sub(r.From) > 31*24*time.Hour {
		return OfflineComplianceRequest{}, ErrOfflineComplianceInvalid
	}
	r.Clauses = slices.Clone(r.Clauses)
	slices.Sort(r.Clauses)
	for i, c := range r.Clauses {
		if (c != ComplianceReadAudit && c != ComplianceArchiveReadback) || (i > 0 && r.Clauses[i-1] == c) {
			return OfflineComplianceRequest{}, ErrOfflineComplianceInvalid
		}
	}
	r.From, r.To = r.From.UTC(), r.To.UTC()
	return r, nil
}

func (s *OfflineCompliance) grant(ctx context.Context, a OfflineComplianceAccess) (OfflineComplianceGrant, error) {
	p := rbac.FromContext(ctx)
	r := a.Request
	if s == nil || s.authorize == nil || s.load == nil || ctx.Err() != nil || p == nil || p.UserID <= 0 || !p.Can("audit:read") || !p.Can(PermAuditExport) ||
		!p.CanCluster(r.ClusterID) || !p.CanNamespace(r.ClusterID, r.Namespace) {
		return OfflineComplianceGrant{}, ErrOfflineComplianceDenied
	}
	a.Request.Clauses = slices.Clone(r.Clauses)
	g, err := s.authorize(ctx, p, a)
	if err != nil || ctx.Err() != nil || !g.Synthetic || g.SubjectID != p.UserID || g.TenantID == uuid.Nil || g.Version == uuid.Nil ||
		!utf8.ValidString(g.Environment) || len(g.Environment) > 128 || strings.TrimSpace(g.Environment) == "" || g.Environment == "*" ||
		strings.ContainsFunc(g.Environment, unicode.IsControl) || !p.CanEnv(g.Environment) {
		return OfflineComplianceGrant{}, ErrOfflineComplianceDenied
	}
	return g, nil
}

func (s *OfflineCompliance) recheck(ctx context.Context, a OfflineComplianceAccess, g OfflineComplianceGrant) error {
	if current, err := s.grant(ctx, a); err != nil || current != g {
		return ErrOfflineComplianceDenied
	}
	return nil
}

func (s *OfflineCompliance) BuildManifest(ctx context.Context, r OfflineComplianceRequest) (OfflineCompliancePackage, error) {
	r, err := normalizeComplianceRequest(r)
	if err != nil {
		return OfflineCompliancePackage{}, err
	}
	a := OfflineComplianceAccess{Request: r}
	g, err := s.grant(ctx, a)
	if err != nil {
		return OfflineCompliancePackage{}, err
	}
	p, err := s.build(ctx, r, g)
	if err != nil {
		return OfflineCompliancePackage{}, err
	}
	if err := s.recheck(ctx, a, g); err != nil {
		return OfflineCompliancePackage{}, err
	}
	return p, nil
}

func (s *OfflineCompliance) build(ctx context.Context, r OfflineComplianceRequest, g OfflineComplianceGrant) (OfflineCompliancePackage, error) {
	q := r
	q.Clauses = slices.Clone(r.Clauses)
	x, err := s.load(ctx, q, g)
	if err != nil || ctx.Err() != nil || !x.Synthetic || x.ProjectionID != r.ProjectionID || x.TenantID != g.TenantID || x.Version != g.Version ||
		x.ClusterID != r.ClusterID || x.Namespace != r.Namespace || x.Environment != g.Environment {
		return OfflineCompliancePackage{}, ErrOfflineComplianceDenied
	}
	if len(x.Items) > maxComplianceEntries {
		return OfflineCompliancePackage{}, ErrOfflineComplianceInvalid
	}
	m := OfflineComplianceManifest{Schema: OfflineComplianceManifestVersion, Synthetic: true, ProjectionID: r.ProjectionID, Version: g.Version,
		From: r.From, To: r.To, Clauses: slices.Clone(r.Clauses), Items: make([]OfflineComplianceItem, 0, len(x.Items))}
	seen := map[uuid.UUID]bool{}
	for _, item := range x.Items {
		if !slices.Contains(r.Clauses, item.Clause) || item.ObservedAt.Before(r.From) || !item.ObservedAt.Before(r.To) {
			return OfflineCompliancePackage{}, ErrOfflineComplianceDenied
		}
		if item.Reference == uuid.Nil || item.Revision == 0 || !complianceTime(item.ObservedAt) || !complianceItemState(item) || seen[item.Reference] {
			return OfflineCompliancePackage{}, ErrOfflineComplianceInvalid
		}
		seen[item.Reference] = true
		item.ObservedAt = item.ObservedAt.UTC()
		m.Items = append(m.Items, item)
	}
	slices.SortFunc(m.Items, func(a, b OfflineComplianceItem) int {
		return cmp.Or(cmp.Compare(a.Clause, b.Clause), cmp.Compare(a.Reference.String(), b.Reference.String()))
	})
	digest, err := complianceManifestDigest(m)
	if err != nil {
		return OfflineCompliancePackage{}, err
	}
	return OfflineCompliancePackage{Manifest: m, SHA256: digest}, nil
}

func complianceItemState(i OfflineComplianceItem) bool {
	switch i.Clause {
	case ComplianceReadAudit:
		return i.State == "authorized" || i.State == "denied" || i.State == "unknown"
	case ComplianceArchiveReadback:
		return i.State == "confirmed" || i.State == "pending" || i.State == "mismatch"
	default:
		return false
	}
}

func complianceManifestDigest(m OfflineComplianceManifest) (string, error) {
	b, err := json.Marshal(m)
	if err != nil {
		return "", ErrOfflineComplianceInvalid
	}
	digest := sha256.Sum256(b)
	return hex.EncodeToString(digest[:]), nil
}
