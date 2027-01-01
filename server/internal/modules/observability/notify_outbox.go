package observability

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

var (
	ErrOutboxDenied      = errors.New("notification simulation is not authorized")
	ErrOutboxUnavailable = errors.New("notification simulation store is unavailable")
)

const outboxMaxItems = 20
const outboxMergeWait = 10 * time.Second

// OutboxScope must be approved as one exact tenant and namespace, not inferred
// from the recipient's channel, alert content or process identity.
type OutboxScope struct {
	TenantID    uuid.UUID
	Environment string
	ClusterID   int64
	Namespace   string
}

type OutboxTarget struct {
	RecipientID uuid.UUID
	ChannelID   int64
	ChannelType string
}

type OutboxAlertRef struct {
	SourceID    uuid.UUID
	SourceKind  IntakeSourceKind
	BindingID   uuid.UUID
	Fingerprint string
	StartsAt    time.Time
	Status      string
}

type OutboxRequest struct {
	Scope  OutboxScope
	Target OutboxTarget
	Alert  OutboxAlertRef
}

// OutboxGrant binds the source, scope and recipient to the selected channel.
// Version must change when any authority, recipient binding or content policy
// changes. Both budgets count attempted messages per fixed UTC minute.
type OutboxGrant struct {
	Version           uuid.UUID
	Simulation        bool
	PersonalPerMinute int
	ChannelPerMinute  int
}

type OutboxOperation string

const (
	OutboxEnqueue OutboxOperation = "enqueue"
	OutboxDeliver OutboxOperation = "deliver"
	OutboxVerify  OutboxOperation = "verify_receipt"
)

// OutboxAuthorizer must resolve the caller and current policy from trusted
// context, including proof that the alert and destination belong to the stated
// scope, the destination is synthetic, and fixed status/severity may be used.
// It must deny on ambiguity. It must not call back into the outbox store.
type OutboxAuthorizer func(context.Context, OutboxOperation, OutboxRequest) (OutboxGrant, error)

// ScopedNotificationOutbox has no server wiring, transport or polling loop.
type ScopedNotificationOutbox struct {
	db        store.DB
	authorize OutboxAuthorizer
}

func NewScopedNotificationOutbox(db store.DB, authorize OutboxAuthorizer) (*ScopedNotificationOutbox, error) {
	if db == nil || authorize == nil {
		return nil, ErrOutboxDenied
	}
	return &ScopedNotificationOutbox{db: db, authorize: authorize}, nil
}

func validOutboxDestination(scope OutboxScope, target OutboxTarget) bool {
	return scope.TenantID != uuid.Nil && scope.ClusterID > 0 && scope.Environment != "" &&
		validIntakeText(scope.Environment, 128) && rbac.ValidNamespace(scope.Namespace) && target.RecipientID != uuid.Nil &&
		target.ChannelID > 0 && (target.ChannelType == "webhook" || target.ChannelType == "email")
}

func (s *ScopedNotificationOutbox) grant(ctx context.Context, op OutboxOperation, req OutboxRequest) (OutboxGrant, error) {
	if s == nil || s.authorize == nil || ctx.Err() != nil || !validOutboxDestination(req.Scope, req.Target) ||
		req.Alert.SourceID == uuid.Nil || req.Alert.BindingID == uuid.Nil || req.Alert.Fingerprint == "" || !validIntakeText(req.Alert.Fingerprint, 263) ||
		!validIntakeTimestamp(req.Alert.StartsAt) || (req.Alert.Status != "firing" && req.Alert.Status != "resolved") {
		return OutboxGrant{}, ErrOutboxDenied
	}
	switch req.Alert.SourceKind {
	case IntakeAlertmanager, IntakeZabbix, IntakeWebhook:
	default:
		return OutboxGrant{}, ErrOutboxDenied
	}
	g, err := s.authorize(ctx, op, req)
	if err != nil || ctx.Err() != nil || !g.Simulation || g.Version == uuid.Nil ||
		g.PersonalPerMinute < 1 || g.PersonalPerMinute > 10000 || g.ChannelPerMinute < 1 || g.ChannelPerMinute > 10000 {
		return OutboxGrant{}, ErrOutboxDenied
	}
	return g, nil
}

// currentOutboxEvent deliberately selects no raw message, labels, credentials
// or destination addresses. A superseded occurrence cannot claim this record.
func currentOutboxEvent(ctx context.Context, tx pgx.Tx, req OutboxRequest) (NotifyEvent, error) {
	var severity string
	var channel Channel
	err := tx.QueryRow(ctx, `SELECT a.severity,c.enabled,c.envs,c.severities
		FROM obs_intake_alerts a JOIN obs_channels c ON c.id=$11 AND c.type=$12
		WHERE a.tenant_id=$1 AND a.source_id=$2 AND a.source_kind=$3 AND a.binding_id=$4 AND a.fingerprint=$5
		  AND a.environment=$6 AND a.cluster_id=$7 AND a.namespace=$8 AND a.starts_at=$9 AND a.status=$10`,
		req.Scope.TenantID, req.Alert.SourceID, req.Alert.SourceKind, req.Alert.BindingID, req.Alert.Fingerprint,
		req.Scope.Environment, req.Scope.ClusterID, req.Scope.Namespace, req.Alert.StartsAt, req.Alert.Status,
		req.Target.ChannelID, req.Target.ChannelType).Scan(&severity, &channel.Enabled, &channel.Envs, &channel.Severities)
	if errors.Is(err, pgx.ErrNoRows) {
		return NotifyEvent{}, ErrOutboxDenied
	}
	if err != nil {
		return NotifyEvent{}, ErrOutboxUnavailable
	}
	event := NotifyEvent{Kind: "alert", Status: req.Alert.Status, Env: req.Scope.Environment, Severity: normSeverity(severity), SeverityRaw: severity}
	if !channelAccepts(&channel, &event) {
		return NotifyEvent{}, ErrOutboxDenied
	}
	return event, nil
}

func outboxError(err error) error {
	if err == nil || errors.Is(err, ErrOutboxDenied) {
		return err
	}
	return ErrOutboxUnavailable
}

// Enqueue returns only acceptance, not whether a matching item or group already
// existed. The caller must not use an event key supplied by an untrusted caller.
func (s *ScopedNotificationOutbox) Enqueue(ctx context.Context, req OutboxRequest) error {
	g, err := s.grant(ctx, OutboxEnqueue, req)
	if err != nil {
		return err
	}
	req.Alert.StartsAt = req.Alert.StartsAt.UTC().Truncate(time.Microsecond)
	return outboxError(store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if _, err := currentOutboxEvent(ctx, tx, req); err != nil {
			return err
		}
		// Only enqueue operations for the same destination need serialization.
		k := "obs:outbox:" + req.Scope.TenantID.String() + ":" + req.Target.RecipientID.String() + ":" + strconv.FormatInt(req.Target.ChannelID, 10)
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, k); err != nil {
			return err
		}
		var exists bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM obs_scoped_notify_items
			WHERE tenant_id=$1 AND recipient_id=$2 AND channel_id=$3 AND source_id=$4 AND source_kind=$5 AND binding_id=$6
			AND fingerprint=$7 AND starts_at=$8 AND event_status=$9)`, req.Scope.TenantID, req.Target.RecipientID, req.Target.ChannelID,
			req.Alert.SourceID, req.Alert.SourceKind, req.Alert.BindingID, req.Alert.Fingerprint, req.Alert.StartsAt, req.Alert.Status).Scan(&exists); err != nil {
			return err
		}
		if !exists {
			if err := enqueueOutboxItem(ctx, tx, req, g.Version); err != nil {
				return err
			}
		}
		if current, err := s.grant(ctx, OutboxEnqueue, req); err != nil || current != g {
			return ErrOutboxDenied
		}
		return nil
	}))
}

func enqueueOutboxItem(ctx context.Context, tx pgx.Tx, req OutboxRequest, version uuid.UUID) error {
	var id int64
	key := []any{req.Scope.TenantID, req.Target.RecipientID, req.Target.ChannelID, req.Target.ChannelType,
		version, req.Scope.Environment, req.Scope.ClusterID, req.Scope.Namespace}
	err := tx.QueryRow(ctx, `SELECT id FROM obs_scoped_notify_outbox
		WHERE tenant_id=$1 AND recipient_id=$2 AND channel_id=$3 AND channel_type=$4 AND policy_version=$5
		  AND environment=$6 AND cluster_id=$7 AND namespace=$8 AND state='queued' AND item_count<$9
		  AND due_at > clock_timestamp() ORDER BY id DESC LIMIT 1 FOR UPDATE`, append(key, outboxMaxItems)...).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = tx.QueryRow(ctx, `INSERT INTO obs_scoped_notify_outbox(tenant_id,recipient_id,channel_id,channel_type,
			policy_version,environment,cluster_id,namespace,due_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,clock_timestamp()+make_interval(secs=>$9))
			RETURNING id`, append(key, outboxMergeWait.Seconds())...).Scan(&id)
	}
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO obs_scoped_notify_items(outbox_id,tenant_id,recipient_id,channel_id,source_id,source_kind,
		binding_id,fingerprint,starts_at,event_status) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`, id,
		req.Scope.TenantID, req.Target.RecipientID, req.Target.ChannelID, req.Alert.SourceID, req.Alert.SourceKind,
		req.Alert.BindingID, req.Alert.Fingerprint, req.Alert.StartsAt, req.Alert.Status); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE obs_scoped_notify_outbox SET item_count=item_count+1 WHERE id=$1`, id)
	return err
}
