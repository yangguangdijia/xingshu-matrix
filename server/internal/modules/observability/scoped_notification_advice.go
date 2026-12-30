package observability

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

var ErrNotificationAdviceUnavailable = errors.New("offline notification advice is unavailable")

// NotificationAdviceRequest identifies only the original synthetic attempt.
// No alternative target or real recipient address can be passed.
type NotificationAdviceRequest struct {
	Scope     OutboxScope
	Target    OutboxTarget
	AttemptID uuid.UUID
}

type NotificationAdviceGrant struct {
	SubjectID int64
	Policy    OutboxGrant
}

// NotificationAdviceAuthorizer may only approve the exact synthetic attempt,
// target, scoped group, and derived budget classifications for the current
// authenticated subject. It must deny if existence or any group item is not
// visible. Policy version must change with authorization or destination policy.
type NotificationAdviceAuthorizer func(context.Context, *rbac.Principal, NotificationAdviceRequest) (NotificationAdviceGrant, error)

type NotificationAdvice struct {
	Delivery       string // delivered, not_sent, rejected, in_flight, unknown
	Receipt        string // recorded_positive, none, unknown
	Quota          string // available, exhausted, unknown
	Channel        string // configured_enabled, configured_disabled, unknown; not network health
	Recommendation string
	Reasons        []string
	CheckedAt      time.Time
}

// ScopedNotificationAdvice only reads the local simulation ledger. It does not
// verify a provider receipt, replace a route or enqueue a notification.
type ScopedNotificationAdvice struct {
	db        store.DB
	outbox    *ScopedNotificationOutbox
	authorize NotificationAdviceAuthorizer
}

func NewScopedNotificationAdvice(db store.DB, outboxAuthorize OutboxAuthorizer, authorize NotificationAdviceAuthorizer) (*ScopedNotificationAdvice, error) {
	if authorize == nil {
		return nil, ErrOutboxDenied
	}
	outbox, err := NewScopedNotificationOutbox(db, outboxAuthorize)
	if err != nil {
		return nil, err
	}
	return &ScopedNotificationAdvice{db: db, outbox: outbox, authorize: authorize}, nil
}

func (s *ScopedNotificationAdvice) grant(ctx context.Context, r NotificationAdviceRequest) (NotificationAdviceGrant, error) {
	p := rbac.FromContext(ctx)
	if s == nil || s.db == nil || s.outbox == nil || s.authorize == nil || ctx.Err() != nil || p == nil || p.UserID <= 0 ||
		!validOutboxDestination(r.Scope, r.Target) || r.AttemptID == uuid.Nil || !p.Can(PermAlertRead) || !p.CanEnv(r.Scope.Environment) ||
		!p.CanCluster(r.Scope.ClusterID) || !p.CanNamespace(r.Scope.ClusterID, r.Scope.Namespace) {
		return NotificationAdviceGrant{}, ErrOutboxDenied
	}
	g, err := s.authorize(ctx, p, r)
	if err != nil || ctx.Err() != nil || g.SubjectID != p.UserID || !g.Policy.Simulation || g.Policy.Version == uuid.Nil ||
		g.Policy.PersonalPerMinute < 1 || g.Policy.PersonalPerMinute > 10000 || g.Policy.ChannelPerMinute < 1 || g.Policy.ChannelPerMinute > 10000 {
		return NotificationAdviceGrant{}, ErrOutboxDenied
	}
	return g, nil
}

type notificationAdviceFacts struct {
	row                       int64
	version                   uuid.UUID
	count                     int
	state, attemptState       string
	attempt, latest           int
	receipt                   bool
	leaseUntil                *time.Time
	observedAt                time.Time
	channelEnabled            *bool
	personalUsed, channelUsed int
}

func readNotificationAdviceFacts(ctx context.Context, tx pgx.Tx, r NotificationAdviceRequest) (notificationAdviceFacts, error) {
	var f notificationAdviceFacts
	// Read only existence of a positive receipt, not its identifier or payload.
	// The minute and lease checks use one database statement timestamp.
	err := tx.QueryRow(ctx, `SELECT o.id,o.policy_version,o.item_count,o.state,o.attempts,o.lease_until,a.attempt,a.state,a.receipt_id IS NOT NULL,
		statement_timestamp(),c.enabled,
		COALESCE((SELECT used FROM obs_scoped_notify_budget WHERE tenant_id=o.tenant_id AND recipient_id=o.recipient_id
		  AND minute_start=date_trunc('minute',statement_timestamp(),'UTC')),0),
		COALESCE((SELECT used FROM obs_scoped_notify_channel_budget WHERE tenant_id=o.tenant_id AND channel_id=o.channel_id
		  AND minute_start=date_trunc('minute',statement_timestamp(),'UTC')),0)
		FROM (SELECT * FROM obs_scoped_notify_outbox WHERE `+outboxDestination+`) o
		JOIN obs_scoped_notify_attempts a ON a.outbox_id=o.id AND a.attempt_id=$8
		LEFT JOIN obs_channels c ON c.id=o.channel_id AND c.type=o.channel_type`, append(outboxDestinationArgs(r.Scope, r.Target), r.AttemptID)...).Scan(
		&f.row, &f.version, &f.count, &f.state, &f.latest, &f.leaseUntil, &f.attempt, &f.attemptState, &f.receipt, &f.observedAt, &f.channelEnabled, &f.personalUsed, &f.channelUsed)
	if errors.Is(err, pgx.ErrNoRows) {
		return f, ErrOutboxDenied
	}
	return f, err
}

// Read normalizes the exact attempt's facts; stale attempts never inherit the
// state of newer ones. Sharing or reusing the result cannot authorize sending.
func (s *ScopedNotificationAdvice) Read(ctx context.Context, r NotificationAdviceRequest) (NotificationAdvice, error) {
	g, err := s.grant(ctx, r)
	if err != nil {
		return NotificationAdvice{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, outboxCallTimeout)
	defer cancel()
	var result NotificationAdvice
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		f, err := readNotificationAdviceFacts(ctx, tx, r)
		if err != nil {
			return err
		}
		if f.version != g.Policy.Version || f.count < 1 || f.count > outboxMaxItems {
			return ErrOutboxDenied
		}
		items, err := readOutboxItems(ctx, tx, f.row, r.Scope, r.Target)
		if err != nil {
			return err
		}
		if len(items) != f.count {
			return ErrOutboxDenied
		}
		checkItems := func() error {
			for _, item := range items {
				if itemGrant, err := s.outbox.grant(ctx, OutboxVerify, item); err != nil || itemGrant != g.Policy {
					return ErrOutboxDenied
				}
			}
			return nil
		}
		if err := checkItems(); err != nil {
			return err
		}
		result = normalizeNotificationAdvice(f, g.Policy)
		if err := checkItems(); err != nil {
			return err
		}
		if current, err := s.grant(ctx, r); err != nil || current != g {
			return ErrOutboxDenied
		}
		return nil
	})
	if errors.Is(err, ErrOutboxDenied) {
		return NotificationAdvice{}, ErrOutboxDenied
	}
	if err != nil {
		return NotificationAdvice{}, ErrNotificationAdviceUnavailable
	}
	return result, nil
}

func normalizeNotificationAdvice(f notificationAdviceFacts, p OutboxGrant) NotificationAdvice {
	a := NotificationAdvice{Delivery: "unknown", Receipt: "unknown", Quota: "unknown", Channel: "unknown", CheckedAt: f.observedAt.UTC()}
	if f.channelEnabled != nil && *f.channelEnabled {
		a.Channel = "configured_enabled"
	} else if f.channelEnabled != nil {
		a.Channel = "configured_disabled"
	}
	if f.personalUsed >= p.PersonalPerMinute || f.channelUsed >= p.ChannelPerMinute {
		a.Quota = "exhausted"
	} else if f.personalUsed >= 0 && f.channelUsed >= 0 {
		a.Quota = "available"
	}
	switch f.attemptState {
	case "delivered":
		if f.receipt {
			a.Delivery, a.Receipt = "delivered", "recorded_positive"
		}
	case "in_flight":
		if f.attempt == f.latest && f.state == "in_flight" && f.leaseUntil != nil && f.leaseUntil.After(f.observedAt) {
			a.Delivery, a.Receipt = "in_flight", "none"
		}
	case "not_sent", "rejected":
		if !f.receipt {
			a.Delivery, a.Receipt = f.attemptState, "none"
		}
	}
	applyNotificationAdvice(&a, f)
	return a
}

func applyNotificationAdvice(a *NotificationAdvice, f notificationAdviceFacts) {
	a.Recommendation = "manual_review"
	switch {
	case a.Delivery == "delivered":
		a.Recommendation = "no_action"
		a.Reasons = []string{"positive_receipt_recorded"}
	case a.Delivery == "unknown":
		a.Reasons = []string{"delivery_unconfirmed_do_not_resend"}
	case a.Delivery == "in_flight":
		a.Recommendation = "wait_for_receipt"
		a.Reasons = []string{"original_attempt_in_flight_do_not_resend"}
	case f.attempt != f.latest:
		a.Reasons = []string{"later_attempt_exists_do_not_resend"}
	case a.Delivery == "rejected":
		a.Reasons = []string{"original_attempt_rejected_no_automatic_fallback"}
	case f.state == "retry":
		a.Recommendation = "inspect_existing_retry"
		a.Reasons = []string{"confirmed_not_sent_existing_retry_only"}
	case f.state == "dead":
		a.Reasons = []string{"outbox_retry_limit_reached"}
	default:
		a.Reasons = []string{"no_safe_automatic_fallback"}
	}
	if a.Quota == "exhausted" {
		a.Reasons = append(a.Reasons, "budget_exhausted_at_snapshot")
	}
	if a.Channel != "configured_enabled" {
		a.Reasons = append(a.Reasons, "original_channel_not_configured_enabled")
	}
}
