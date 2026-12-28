package investigationbridge

import (
	"context"
	"embed"
	"encoding/json"
	"io/fs"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

//go:embed migrations/*.up.sql
var intakeSQL embed.FS

// Migrations is opt-in and is not registered at server startup.
func Migrations() store.MigrationSource {
	files, err := fs.Sub(intakeSQL, "migrations")
	if err != nil {
		panic(err)
	}
	return store.MigrationSource{Module: "investigation_manual_intake", FS: files}
}

// Authority authenticates the service delegation and resolves permission,
// catalog, and disclosure policy in the same PostgreSQL transaction as intake.
// It must pin the decisions against changes until commit and must not commit
// or roll back the supplied transaction. No default authority is provided.
type Authority interface {
	Authenticate(context.Context, pgx.Tx, string) (wf.Actor, error)
	Snapshot(context.Context, pgx.Tx, wf.Actor, string) (Snapshot, error)
	AuthorizeItem(context.Context, pgx.Tx, wf.Actor, Snapshot, string, Purpose, string, EvidenceRef) (Binding, error)
}

type postgresStore struct {
	pool *pgxpool.Pool
	auth Authority
}

var _ Store = (*postgresStore)(nil)

// NewPostgres uses a pool to own a real commit, never a caller-held savepoint.
func NewPostgres(pool *pgxpool.Pool, auth Authority) (*Service, error) {
	if pool == nil || auth == nil {
		return nil, ErrUnavailable
	}
	return New(&postgresStore{pool: pool, auth: auth})
}

func (s *postgresStore) Within(ctx context.Context, audience string, apply func(Tx) error) error {
	return s.within(ctx, audience, "", func(tx *postgresTx) error { return apply(tx) })
}

func (s *postgresStore) WithinRequest(ctx context.Context, audience, requestID string, apply func(Tx, RequestKey) error) error {
	if !validRefs(requestID) {
		return ErrInvalid
	}
	return s.within(ctx, audience, requestID, func(tx *postgresTx) error { return apply(tx, tx.key) })
}

func (s *postgresStore) within(ctx context.Context, audience, requestID string, apply func(*postgresTx) error) error {
	if audience != Audience || ctx.Err() != nil {
		return ErrUnauthorized
	}
	return store.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		// The registration read must see any commit that released the key lock.
		if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
			return ErrUnavailable
		}
		actor, err := s.auth.Authenticate(ctx, tx, audience)
		if err != nil || !validRefs(actor.Tenant, actor.Subject) {
			return ErrUnauthorized
		}
		bound := &postgresTx{tx: tx, auth: s.auth, actor: actor, audience: audience}
		if requestID != "" {
			bound.key = RequestKey{TenantID: actor.Tenant, SubjectID: actor.Subject, RequestID: requestID}
			// Length-safe encoding plus a module prefix isolates the lock domain.
			// Hash collisions only serialize unrelated keys; SQL uses the full key.
			label, err := json.Marshal(bound.key)
			if err != nil {
				return ErrUnavailable
			}
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "matrix:manual-intake:"+string(label)); err != nil {
				return ErrUnavailable
			}
		}
		if err := apply(bound); err != nil {
			return err
		}
		return ctx.Err()
	})
}

type postgresTx struct {
	tx       pgx.Tx
	auth     Authority
	actor    wf.Actor
	audience string
	key      RequestKey
}

func (t *postgresTx) Actor() wf.Actor { return t.actor }

func (t *postgresTx) Snapshot(ctx context.Context, id string) (Snapshot, error) {
	return t.auth.Snapshot(ctx, t.tx, t.actor, id)
}

func (t *postgresTx) AuthorizeItem(ctx context.Context, snap Snapshot, audience string, purpose Purpose, code string, item EvidenceRef) (Binding, error) {
	if audience != t.audience {
		return Binding{}, ErrUnauthorized
	}
	return t.auth.AuthorizeItem(ctx, t.tx, t.actor, snap, audience, purpose, code, item)
}

func (t *postgresTx) ReadRegistration(ctx context.Context, key RequestKey) (Registration, bool, error) {
	if key != t.key || key.RequestID == "" {
		return Registration{}, false, ErrUnauthorized
	}
	var payload []byte
	var auditPresent bool
	err := t.tx.QueryRow(ctx, `SELECT i.binding, a.request_id IS NOT NULL
		FROM investigation_manual_intake i
		LEFT JOIN investigation_manual_intake_audit a USING (tenant_id, subject_id, request_id)
		WHERE i.tenant_id=$1 AND i.subject_id=$2 AND i.request_id=$3`,
		key.TenantID, key.SubjectID, key.RequestID).Scan(&payload, &auditPresent)
	if store.IsNoRows(err) {
		return Registration{}, false, nil
	}
	var result Registration
	if err != nil || !auditPresent || json.Unmarshal(payload, &result) != nil || result.Key != key {
		return Registration{}, false, ErrUnavailable
	}
	return result, true, nil
}

func (t *postgresTx) InsertRegistration(ctx context.Context, record Registration, audit IntakeAudit) error {
	key := record.Key
	if key != t.key || key.RequestID == "" || audit.Key != key || record.Audience != Audience || audit.Audience != Audience || audit.Action != RecordManualRequest {
		return ErrUnauthorized
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return ErrUnavailable
	}
	if _, err := t.tx.Exec(ctx, `INSERT INTO investigation_manual_intake (tenant_id, subject_id, request_id, binding)
		VALUES ($1,$2,$3,$4::jsonb)`, key.TenantID, key.SubjectID, key.RequestID, string(payload)); err != nil {
		return ErrUnavailable
	}
	_, err = t.tx.Exec(ctx, `INSERT INTO investigation_manual_intake_audit (tenant_id, subject_id, request_id, audience, action)
		VALUES ($1,$2,$3,$4,$5)`, key.TenantID, key.SubjectID, key.RequestID, audit.Audience, string(audit.Action))
	return err
}
