package observability

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

type OutboxOutcome string

const (
	OutboxDelivered OutboxOutcome = "delivered"
	OutboxNotSent   OutboxOutcome = "not_sent"
	OutboxRejected  OutboxOutcome = "rejected"
	OutboxUnknown   OutboxOutcome = "unknown"
)

type SimulationAttempt struct {
	ID          uuid.UUID
	ChannelType string
	Message     Message
}

type SimulationResult struct {
	Outcome OutboxOutcome
	Receipt uuid.UUID
}

// OutboxRun reports a finalized simulation, with the runtime's attempt ID.
type OutboxRun struct {
	AttemptID uuid.UUID
	Result    SimulationResult
}

// OutboxSimulator must be a trusted local simulator: it has no channel
// configuration, address or credentials. Return NotSent only with affirmative
// proof no delivery was attempted. An error is always ambiguous.
type OutboxSimulator func(context.Context, SimulationAttempt) (SimulationResult, error)

// OutboxReceiptVerifier consults the trusted local simulator's receipt ledger.
// It must verify ownership of the receipt by this exact attempt, not just its
// existence. It must never send or re-send a notification.
type OutboxReceiptVerifier func(context.Context, uuid.UUID, uuid.UUID) error

var outboxBackoffs = [...]time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute}

const outboxMaxAttempts = 4
const outboxAttemptLease = time.Minute
const outboxCallTimeout = 15 * time.Second

const outboxDestination = `tenant_id=$1 AND recipient_id=$2 AND channel_id=$3 AND channel_type=$4 AND environment=$5 AND cluster_id=$6 AND namespace=$7`

func outboxDestinationArgs(scope OutboxScope, target OutboxTarget) []any {
	return []any{scope.TenantID, target.RecipientID, target.ChannelID, target.ChannelType, scope.Environment, scope.ClusterID, scope.Namespace}
}

type outboxClaim struct {
	row     int64
	number  int
	attempt SimulationAttempt
}

// RunDue runs at most one due group for an explicitly supplied scope and
// destination. It is for a trusted internal simulator, not a caller-facing API.
// A nil result means no group was claimed, including budget deferral.
func (s *ScopedNotificationOutbox) RunDue(ctx context.Context, scope OutboxScope, target OutboxTarget, simulate OutboxSimulator) (*OutboxRun, error) {
	if s == nil || s.db == nil || simulate == nil || !validOutboxDestination(scope, target) {
		return nil, ErrOutboxDenied
	}
	ctx, cancel := context.WithTimeout(ctx, outboxCallTimeout)
	defer cancel()
	claim, err := s.claim(ctx, scope, target)
	if err != nil || claim.row == 0 {
		return nil, outboxError(err)
	}
	result := callOutboxSimulator(ctx, simulate, claim.attempt)
	finishCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err := s.finish(finishCtx, claim, result); err != nil {
		return &OutboxRun{AttemptID: claim.attempt.ID, Result: SimulationResult{Outcome: OutboxUnknown}}, outboxError(err)
	}
	return &OutboxRun{AttemptID: claim.attempt.ID, Result: result}, nil
}

func callOutboxSimulator(ctx context.Context, simulate OutboxSimulator, attempt SimulationAttempt) (res SimulationResult) {
	defer func() {
		if recover() != nil {
			res = SimulationResult{Outcome: OutboxUnknown}
		}
	}()
	if ctx.Err() != nil {
		return SimulationResult{Outcome: OutboxNotSent}
	}
	r, err := simulate(ctx, attempt)
	if err != nil || ctx.Err() != nil {
		return SimulationResult{Outcome: OutboxUnknown}
	}
	switch r.Outcome {
	case OutboxDelivered:
		if r.Receipt != uuid.Nil {
			return r
		}
	case OutboxNotSent, OutboxRejected, OutboxUnknown:
		if r.Receipt == uuid.Nil {
			return r
		}
	}
	return SimulationResult{Outcome: OutboxUnknown}
}

func (s *ScopedNotificationOutbox) claim(ctx context.Context, scope OutboxScope, target OutboxTarget) (outboxClaim, error) {
	var c outboxClaim
	err := store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		var version uuid.UUID
		var row int64
		var attempts, count int
		err := tx.QueryRow(ctx, `SELECT id,policy_version,attempts,item_count FROM obs_scoped_notify_outbox
			WHERE `+outboxDestination+` AND state IN ('queued','retry') AND due_at<=clock_timestamp()
			ORDER BY due_at,id LIMIT 1 FOR UPDATE SKIP LOCKED`, outboxDestinationArgs(scope, target)...).Scan(&row, &version, &attempts, &count)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil || attempts >= outboxMaxAttempts {
			return ErrOutboxUnavailable
		}
		items, err := readOutboxItems(ctx, tx, row, scope, target)
		if err != nil || len(items) != count || count == 0 || count > outboxMaxItems {
			return ErrOutboxUnavailable
		}
		var policy OutboxGrant
		active := 0
		counts := map[string]int{}
		for _, req := range items {
			g, err := s.grant(ctx, OutboxDeliver, req)
			if err != nil {
				// An authorization error does not prove permanent revocation.
				return ErrOutboxDenied
			}
			if g.Version != version || (policy.Version != uuid.Nil && g != policy) {
				_, err := tx.Exec(ctx, `UPDATE obs_scoped_notify_outbox SET state='rejected' WHERE id=$1`, row)
				return err
			}
			policy = g
			e, err := currentOutboxEvent(ctx, tx, req)
			if errors.Is(err, ErrOutboxDenied) {
				continue // superseded or disabled; never contributes to the summary
			}
			if err != nil {
				return err
			}
			active++
			counts[e.Status]++
		}
		if active != count {
			// A batch's membership is also its authorization/receipt basis. Do not
			// send a different projection under the same logical attempt.
			_, err := tx.Exec(ctx, `UPDATE obs_scoped_notify_outbox SET state='rejected' WHERE id=$1`, row)
			return err
		}
		taken, next, err := takeOutboxBudget(ctx, tx, scope, target, policy)
		if err != nil {
			return err
		}
		if !taken {
			_, err := tx.Exec(ctx, `UPDATE obs_scoped_notify_outbox SET due_at=$2 WHERE id=$1`, row, next)
			return err
		}
		for _, req := range items {
			g, err := s.grant(ctx, OutboxDeliver, req)
			if err != nil || g != policy {
				return ErrOutboxDenied
			}
			if _, err := currentOutboxEvent(ctx, tx, req); err != nil {
				return err
			}
		}
		id, err := uuid.NewRandom()
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO obs_scoped_notify_attempts(outbox_id,attempt,attempt_id,state) VALUES($1,$2,$3,'in_flight')`, row, attempts+1, id); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE obs_scoped_notify_outbox SET state='in_flight',attempts=$2,
			lease_until=clock_timestamp()+make_interval(secs=>$3) WHERE id=$1`, row, attempts+1, outboxAttemptLease.Seconds()); err != nil {
			return err
		}
		c = outboxClaim{row: row, number: attempts + 1, attempt: SimulationAttempt{ID: id, ChannelType: target.ChannelType,
			Message: Message{Title: "告警通知模拟", Body: fmt.Sprintf("已授权记录 %d 条，触发 %d 条，恢复 %d 条。", active, counts["firing"], counts["resolved"])}}}
		return nil
	})
	return c, err
}

func readOutboxItems(ctx context.Context, tx pgx.Tx, row int64, scope OutboxScope, target OutboxTarget) ([]OutboxRequest, error) {
	rows, err := tx.Query(ctx, `SELECT source_id,source_kind,binding_id,fingerprint,starts_at,event_status
		FROM obs_scoped_notify_items WHERE outbox_id=$1 AND tenant_id=$2 AND recipient_id=$3 AND channel_id=$4
		ORDER BY source_id,source_kind,binding_id,fingerprint,starts_at,event_status LIMIT 21`, row, scope.TenantID, target.RecipientID, target.ChannelID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []OutboxRequest
	for rows.Next() {
		r := OutboxRequest{Scope: scope, Target: target}
		if err := rows.Scan(&r.Alert.SourceID, &r.Alert.SourceKind, &r.Alert.BindingID, &r.Alert.Fingerprint, &r.Alert.StartsAt, &r.Alert.Status); err != nil {
			return nil, err
		}
		items = append(items, r)
	}
	return items, rows.Err()
}

func takeOutboxBudget(ctx context.Context, tx pgx.Tx, scope OutboxScope, target OutboxTarget, policy OutboxGrant) (bool, time.Time, error) {
	// Take both locks in a fixed order and choose the bucket after waiting.
	// A blocked lane never consumes the other lane's budget.
	for _, key := range []string{
		"obs:notify:person:" + scope.TenantID.String() + ":" + target.RecipientID.String(),
		"obs:notify:channel:" + scope.TenantID.String() + ":" + strconv.FormatInt(target.ChannelID, 10),
	} {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, key); err != nil {
			return false, time.Time{}, err
		}
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return false, time.Time{}, err
	}
	bucket := now.UTC().Truncate(time.Minute)
	var personal, channel int
	if err := tx.QueryRow(ctx, `SELECT COALESCE((SELECT used FROM obs_scoped_notify_budget WHERE tenant_id=$1 AND recipient_id=$2 AND minute_start=$4),0),
		COALESCE((SELECT used FROM obs_scoped_notify_channel_budget WHERE tenant_id=$1 AND channel_id=$3 AND minute_start=$4),0)`,
		scope.TenantID, target.RecipientID, target.ChannelID, bucket).Scan(&personal, &channel); err != nil {
		return false, time.Time{}, err
	}
	if personal >= policy.PersonalPerMinute || channel >= policy.ChannelPerMinute {
		return false, bucket.Add(time.Minute), nil
	}
	if _, err := tx.Exec(ctx, `INSERT INTO obs_scoped_notify_budget(tenant_id,recipient_id,minute_start,used) VALUES($1,$2,$3,1)
		ON CONFLICT(tenant_id,recipient_id,minute_start) DO UPDATE SET used=obs_scoped_notify_budget.used+1`, scope.TenantID, target.RecipientID, bucket); err != nil {
		return false, time.Time{}, err
	}
	_, err := tx.Exec(ctx, `INSERT INTO obs_scoped_notify_channel_budget(tenant_id,channel_id,minute_start,used) VALUES($1,$2,$3,1)
		ON CONFLICT(tenant_id,channel_id,minute_start) DO UPDATE SET used=obs_scoped_notify_channel_budget.used+1`, scope.TenantID, target.ChannelID, bucket)
	return err == nil, time.Time{}, err
}

func (s *ScopedNotificationOutbox) finish(ctx context.Context, c outboxClaim, result SimulationResult) error {
	state := string(result.Outcome)
	var receipt any
	var delay float64
	if result.Outcome == OutboxDelivered {
		receipt = result.Receipt
	}
	if result.Outcome == OutboxNotSent {
		state = "dead"
		if c.number < outboxMaxAttempts {
			state = "retry"
			delay = outboxBackoffs[c.number-1].Seconds()
		}
	}
	return store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE obs_scoped_notify_outbox SET state=$3, lease_until=NULL,
			due_at=CASE WHEN $3='retry' THEN clock_timestamp()+make_interval(secs=>$4) ELSE due_at END
			WHERE id=$1 AND attempts=$2 AND state='in_flight' AND lease_until>clock_timestamp()`, c.row, c.number, state, delay)
		if err != nil || tag.RowsAffected() != 1 {
			return ErrOutboxUnavailable
		}
		tag, err = tx.Exec(ctx, `UPDATE obs_scoped_notify_attempts SET state=$4,receipt_id=$5,finished_at=clock_timestamp()
			WHERE outbox_id=$1 AND attempt=$2 AND attempt_id=$3 AND state='in_flight'`, c.row, c.number, c.attempt.ID, result.Outcome, receipt)
		if err != nil || tag.RowsAffected() != 1 {
			return ErrOutboxUnavailable
		}
		return nil
	})
}

// MarkExpiredUnknown is a trusted local maintenance step, not a dispatch or
// a release of the original attempt. It never requeues an expired lease.
func (s *ScopedNotificationOutbox) MarkExpiredUnknown(ctx context.Context) error {
	if s == nil || s.db == nil {
		return ErrOutboxDenied
	}
	_, err := s.db.Exec(ctx, `WITH expired AS (
		SELECT id,attempts FROM obs_scoped_notify_outbox WHERE state='in_flight' AND lease_until<=clock_timestamp()
		ORDER BY lease_until,id LIMIT 100 FOR UPDATE SKIP LOCKED
	), changed AS (
		UPDATE obs_scoped_notify_outbox o SET state='unknown',lease_until=NULL FROM expired e
		WHERE o.id=e.id RETURNING o.id,o.attempts
	) UPDATE obs_scoped_notify_attempts a SET state='unknown',finished_at=clock_timestamp() FROM changed c
	  WHERE a.outbox_id=c.id AND a.attempt=c.attempts AND a.state='in_flight'`)
	return outboxError(err)
}

// VerifyReceipt can resolve an unknown result only with a positive receipt for
// its exact attempt and current authority for the original group. No receipt,
// negative proof or verifier error never transitions the attempt to retry.
func (s *ScopedNotificationOutbox) VerifyReceipt(ctx context.Context, scope OutboxScope, target OutboxTarget, attempt, receipt uuid.UUID, verify OutboxReceiptVerifier) error {
	if s == nil || s.db == nil || verify == nil || attempt == uuid.Nil || receipt == uuid.Nil || !validOutboxDestination(scope, target) {
		return ErrOutboxDenied
	}
	ctx, cancel := context.WithTimeout(ctx, outboxCallTimeout)
	defer cancel()
	return outboxError(store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		var row int64
		var version uuid.UUID
		var count, number int
		var state string
		var saved *uuid.UUID
		err := tx.QueryRow(ctx, `SELECT id,policy_version,item_count,attempts,state FROM obs_scoped_notify_outbox
			WHERE `+outboxDestination+` AND id=(SELECT outbox_id FROM obs_scoped_notify_attempts WHERE attempt_id=$8) FOR UPDATE`,
			append(outboxDestinationArgs(scope, target), attempt)...).Scan(&row, &version, &count, &number, &state)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && state != "unknown" && state != "delivered") {
			return ErrOutboxDenied
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `SELECT receipt_id FROM obs_scoped_notify_attempts WHERE outbox_id=$1 AND attempt=$2 AND attempt_id=$3`, row, number, attempt).Scan(&saved); err != nil {
			return ErrOutboxDenied
		}
		items, err := readOutboxItems(ctx, tx, row, scope, target)
		if err != nil || len(items) != count || count < 1 || count > outboxMaxItems {
			return ErrOutboxUnavailable
		}
		check := func() error {
			for _, req := range items {
				if g, err := s.grant(ctx, OutboxVerify, req); err != nil || g.Version != version {
					return ErrOutboxDenied
				}
			}
			return nil
		}
		if err := check(); err != nil {
			return err
		}
		if saved != nil {
			if state == "delivered" && *saved == receipt {
				return nil
			}
			return ErrOutboxDenied
		}
		if state != "unknown" || verify(ctx, attempt, receipt) != nil || check() != nil {
			return ErrOutboxDenied
		}
		tag, err := tx.Exec(ctx, `UPDATE obs_scoped_notify_attempts SET state='delivered',receipt_id=$4,finished_at=clock_timestamp()
			WHERE outbox_id=$1 AND attempt=$2 AND attempt_id=$3 AND state='unknown'`, row, number, attempt, receipt)
		if err != nil || tag.RowsAffected() != 1 {
			return ErrOutboxUnavailable
		}
		_, err = tx.Exec(ctx, `UPDATE obs_scoped_notify_outbox SET state='delivered' WHERE id=$1 AND state='unknown'`, row)
		return err
	}))
}
