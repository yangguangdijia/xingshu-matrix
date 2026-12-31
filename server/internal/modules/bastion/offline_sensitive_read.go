package bastion

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

type OfflineReadProjection string

const (
	OfflineReadRecordingMetadata OfflineReadProjection = "recording_metadata"
	OfflineReadArchiveMetadata   OfflineReadProjection = "archive_metadata"
)

type OfflineEvidenceAccess struct {
	Actor      OfflineBastionActor
	Session    OfflineBastionRef
	Projection OfflineReadProjection
}

type OfflineEvidenceAccessFacts struct {
	Request            OfflineEvidenceAccess
	Scope              OfflineBastionScope
	Principal          *rbac.Principal
	SyntheticOnly      bool
	PermissionRevision uint64
	MetadataRevision   uint64
	CurrentAccess      OfflineCheck
	CheckedAt          time.Time
}

// OfflineEvidenceAuthorizer attests current, exact subject/session/asset and
// projection access from trusted context. Unknown and refusal must not be
// reported as confirmed. It does not access sensitive material or storage.
type OfflineEvidenceAuthorizer func(context.Context, OfflineEvidenceAccess) (OfflineEvidenceAccessFacts, error)

type OfflineSensitiveReadDecision struct {
	Allowed bool
	Reason  string
}

// OfflineSensitiveReadAudit is a standard audit projection, not a durable
// receipt or a reading capability. A trusted caller can append Entry via the
// existing chain; this service neither persists it nor delivers content.
type OfflineSensitiveReadAudit struct {
	Decision OfflineSensitiveReadDecision
	Entry    audit.Entry
}

type OfflineSensitiveEvidence struct {
	authorize OfflineEvidenceAuthorizer
}

func NewOfflineSensitiveEvidence(enabled bool, authorize OfflineEvidenceAuthorizer) (*OfflineSensitiveEvidence, error) {
	if !enabled || authorize == nil {
		return nil, ErrOfflineSessionUnavailable
	}
	return &OfflineSensitiveEvidence{authorize: authorize}, nil
}

func validEvidenceAccess(a OfflineEvidenceAccess) bool {
	return validOfflineRef(a.Actor, a.Session) && (a.Projection == OfflineReadRecordingMetadata || a.Projection == OfflineReadArchiveMetadata)
}

const offlineEvidenceCheckMaxAge = 30 * time.Second

func (s *OfflineSensitiveEvidence) check(ctx context.Context, a OfflineEvidenceAccess) (OfflineEvidenceAccessFacts, OfflineSensitiveReadDecision) {
	unavailable := OfflineSensitiveReadDecision{Reason: "current_access_unavailable"}
	if s == nil || s.authorize == nil || ctx.Err() != nil || !validEvidenceAccess(a) {
		return OfflineEvidenceAccessFacts{}, unavailable
	}
	v, err := s.authorize(ctx, a)
	now := time.Now()
	if err != nil || ctx.Err() != nil || !v.SyntheticOnly || v.Request != a || !validOfflineScope(a.Actor, v.Scope) ||
		v.CheckedAt.IsZero() || v.CheckedAt.After(now) || now.Sub(v.CheckedAt) >= offlineEvidenceCheckMaxAge ||
		v.PermissionRevision == 0 || v.MetadataRevision == 0 {
		return OfflineEvidenceAccessFacts{}, unavailable
	}
	if v.CurrentAccess == OfflineFailed {
		return v, OfflineSensitiveReadDecision{Reason: "scope_read_refused"}
	}
	if v.CurrentAccess != OfflineConfirmed || !offlineBastionCan(a.Actor, v.Scope, v.Principal, PermAudit) {
		return OfflineEvidenceAccessFacts{}, unavailable
	}
	return v, OfflineSensitiveReadDecision{Allowed: true, Reason: "synthetic_metadata_read_authorized"}
}

func (s *OfflineSensitiveEvidence) ReadAudit(ctx context.Context, a OfflineEvidenceAccess) (OfflineSensitiveReadAudit, error) {
	if s == nil || s.authorize == nil || !validEvidenceAccess(a) {
		return OfflineSensitiveReadAudit{}, ErrOfflineSessionUnavailable
	}
	v, d := s.check(ctx, a)
	entry := audit.Entry{Method: http.MethodGet, Resource: "offline_bastion_evidence", Action: "sensitive_metadata_read_decision",
		StatusCode: http.StatusForbidden, Result: audit.ResultFailure}
	if d.Allowed {
		current, again := s.check(ctx, a)
		if !again.Allowed || !sameEvidenceGrant(current, v) {
			d = OfflineSensitiveReadDecision{Reason: "current_access_unavailable"}
		} else {
			entry.StatusCode, entry.Result = http.StatusOK, audit.ResultSuccess
			entry.ResourceID = strconv.FormatInt(a.Session.ID, 10)
		}
	}
	if v.Principal != nil && v.Principal.UserID == a.Actor.Subject && v.Request == a {
		id := a.Actor.Subject
		entry.UserID = &id
	}
	entry.Detail, _ = json.Marshal(struct {
		Synthetic  bool                  `json:"synthetic"`
		Projection OfflineReadProjection `json:"projection"`
		Decision   string                `json:"decision"`
	}{true, a.Projection, d.Reason})
	return OfflineSensitiveReadAudit{Decision: d, Entry: entry}, nil
}

func sameEvidenceGrant(a, b OfflineEvidenceAccessFacts) bool {
	return a.Request == b.Request && a.Scope == b.Scope && a.PermissionRevision == b.PermissionRevision && a.MetadataRevision == b.MetadataRevision
}
