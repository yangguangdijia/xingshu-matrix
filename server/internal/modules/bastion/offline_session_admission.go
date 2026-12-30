package bastion

import (
	"context"
	"errors"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

var ErrOfflineSessionUnavailable = errors.New("offline bastion session decision unavailable")

const offlineTicketLifetime = 30 * time.Second

type OfflineBastionActor struct{ Tenant, Subject int64 }
type OfflineBastionRef struct{ Tenant, ID int64 }
type OfflineBastionScope struct {
	Tenant, Asset int64
	Environment   string
}

type OfflineTicketState string

const (
	OfflineTicketRedeemed OfflineTicketState = "redeemed"
	OfflineTicketRevoked  OfflineTicketState = "revoked"
	OfflineTicketExpired  OfflineTicketState = "expired"
)

type OfflineCheck string

const (
	OfflineConfirmed OfflineCheck = "confirmed"
	OfflineFailed    OfflineCheck = "failed"
)

// OfflineTicketFacts represent the outcome of the existing single-use ticket
// boundary, never a token or a capability. Scope is supplied by the trusted
// synthetic source: the current platform ticket itself carries no asset scope.
type OfflineTicketFacts struct {
	State               OfflineTicketState
	Scope               OfflineBastionScope
	Session             OfflineBastionRef
	Subject             int64
	IssuedAt, ExpiresAt time.Time
	OriginSessionLive   OfflineCheck
}

// OfflineAdmissionSource must provide one coherent synthetic snapshot of the
// current subject, asset/account ACL decision, live session and recording
// readiness. It must attest that the redeemed ticket belongs to this current
// login session. No session, ticket or recording contents cross this boundary.
type OfflineAdmissionSource func(context.Context, OfflineBastionActor, OfflineBastionRef) (OfflineAdmissionFacts, error)

type OfflineAdmissionFacts struct {
	SyntheticOnly        bool
	Actor                OfflineBastionActor
	Session              OfflineBastionRef
	Scope                OfflineBastionScope
	Principal            *rbac.Principal
	CheckedAt            time.Time
	AccountAndAssetGrant OfflineCheck
	RecordingReady       OfflineCheck
	Ticket               OfflineTicketFacts
}

type OfflineAdmissionReason string

const (
	OfflineAdmissionSatisfied   OfflineAdmissionReason = "synthetic_conditions_met"
	OfflineAdmissionDenied      OfflineAdmissionReason = "current_access_unavailable"
	OfflineTicketUnavailable    OfflineAdmissionReason = "ticket_unavailable"
	OfflineRecordingUnavailable OfflineAdmissionReason = "recording_unavailable"
)

type OfflineAdmissionDecision struct {
	ConditionsMet bool                   `json:"conditions_met"`
	Reason        OfflineAdmissionReason `json:"reason"`
}

func validOfflineRef(actor OfflineBastionActor, ref OfflineBastionRef) bool {
	return actor.Tenant > 0 && actor.Subject > 0 && actor.Tenant == ref.Tenant && ref.ID > 0
}

func validOfflineScope(actor OfflineBastionActor, scope OfflineBastionScope) bool {
	return scope.Tenant == actor.Tenant && scope.Asset > 0 && scope.Environment != "" && scope.Environment != "*"
}

// Keep this deliberately narrower than the interactive routes. A cached or
// restricted identity cannot become an unrestricted subject through a fixture.
func offlineBastionCan(actor OfflineBastionActor, scope OfflineBastionScope, p *rbac.Principal, permission string) bool {
	return validOfflineScope(actor, scope) && p != nil && p.UserID == actor.Subject && p.AuthMethod == "session" && p.SessionID != "" &&
		p.Scopes != nil && !p.Restricted() && !p.ViaToken() && !p.ServiceAccount && !p.MustChangePassword &&
		p.Can(permission) && p.CanEnv(scope.Environment)
}

// OfflineAdmission is a read-only policy result, never a session lease, token
// redemption or terminal start. The production admission controls are unchanged.
func (s *OfflineSessionPolicy) Admission(ctx context.Context, actor OfflineBastionActor, ref OfflineBastionRef) OfflineAdmissionDecision {
	denied := OfflineAdmissionDecision{Reason: OfflineAdmissionDenied}
	if s == nil || s.admission == nil || ctx.Err() != nil || !validOfflineRef(actor, ref) {
		return denied
	}
	v, err := s.admission(ctx, actor, ref)
	if err != nil || ctx.Err() != nil || !v.SyntheticOnly || v.Actor != actor || v.Session != ref || v.CheckedAt.IsZero() ||
		!offlineBastionCan(actor, v.Scope, v.Principal, PermConnect) || v.AccountAndAssetGrant != OfflineConfirmed {
		return denied
	}
	t := v.Ticket
	if t.State != OfflineTicketRedeemed || t.Scope != v.Scope || t.Subject != actor.Subject || t.Session != ref ||
		t.OriginSessionLive != OfflineConfirmed || t.IssuedAt.IsZero() || !t.ExpiresAt.After(t.IssuedAt) || t.ExpiresAt.Sub(t.IssuedAt) > offlineTicketLifetime ||
		v.CheckedAt.Before(t.IssuedAt) || !v.CheckedAt.Before(t.ExpiresAt) {
		return OfflineAdmissionDecision{Reason: OfflineTicketUnavailable}
	}
	if v.RecordingReady != OfflineConfirmed {
		return OfflineAdmissionDecision{Reason: OfflineRecordingUnavailable}
	}
	return OfflineAdmissionDecision{ConditionsMet: true, Reason: OfflineAdmissionSatisfied}
}
