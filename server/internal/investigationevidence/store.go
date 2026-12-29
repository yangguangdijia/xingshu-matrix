// Package investigationevidence keeps approved investigation evidence separate
// from source intake. It has no runtime registration, collector or key loading.
package investigationevidence

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io/fs"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	platformcrypto "github.com/yangguangdijia/xingshu-matrix/server/internal/crypto"
	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

//go:embed migrations/*.up.sql
var sqlFiles embed.FS

func Migrations() store.MigrationSource {
	files, err := fs.Sub(sqlFiles, "migrations")
	if err != nil {
		panic(err)
	}
	return store.MigrationSource{Module: "investigation_evidence", FS: files}
}

type Operation string

const (
	Configure Operation = "configure"
	Deposit   Operation = "deposit"
	Read      Operation = "read"
	Maintain  Operation = "maintain"
	Inspect   Operation = "inspect"
	Release   Operation = "release_hold"
)

var ErrCapacity = errors.New("investigation evidence storage quota reached")

// Authority must authenticate a from ctx, and fence current policy, action and
// revocation through tx commit. A nonempty reference requires a grant for
// that exact reference, not simply a matching scope. No default is provided.
// It must not commit tx; an ordinary policy denial must not abort tx, since
// its audit entry still needs to commit.
type Authority interface {
	LockEvidence(context.Context, pgx.Tx, wf.Actor, Operation, string, wf.EvidenceRef) error
}

type Store struct {
	pool         *pgxpool.Pool
	auth         Authority
	cipher       platformcrypto.Encrypter
	preservation PreservationAuthority
}

// New requires explicit opt-in and an already provisioned envelope provider.
// A nil preservation authority denies every exceptional preservation request.
func New(enabled bool, pool *pgxpool.Pool, auth Authority, cipher platformcrypto.Encrypter, preservation PreservationAuthority) (*Store, error) {
	if !enabled || pool == nil || auth == nil || cipher == nil || cipher.CurrentKID() == "" {
		return nil, wf.ErrUnavailable
	}
	return &Store{pool: pool, auth: auth, cipher: cipher, preservation: preservation}, nil
}

// UsesPool ensures a route resolves the citation in the same database as its payload and audit.
func (s *Store) UsesPool(pool *pgxpool.Pool) bool { return s != nil && pool != nil && s.pool == pool }

var validID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func validActor(a wf.Actor) bool {
	return validID.MatchString(a.Tenant) && validID.MatchString(a.Subject)
}
func validReference(r wf.EvidenceRef) bool {
	return validID.MatchString(r.Scope) && r.ID != "" && r.ID == strings.TrimSpace(r.ID) && len(r.ID) <= 1024 &&
		utf8.ValidString(r.ID) && strings.IndexFunc(r.ID, unicode.IsControl) < 0
}

func withTx[T any](ctx context.Context, s *Store, a wf.Actor, run func(pgx.Tx) (T, error)) (T, error) {
	var result, zero T
	if s == nil || s.pool == nil || s.auth == nil || s.cipher == nil || !validActor(a) {
		return zero, wf.ErrUnavailable
	}
	err := store.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		result, err = run(tx)
		if err != nil {
			return err
		}
		return ctx.Err()
	})
	switch {
	case err == nil:
		return result, nil
	case errors.Is(err, wf.ErrAudit):
		return zero, wf.ErrAudit
	case errors.Is(err, wf.ErrInvalid):
		return zero, wf.ErrInvalid
	case errors.Is(err, wf.ErrConflict):
		return zero, wf.ErrConflict
	default:
		return zero, wf.ErrUnavailable
	}
}

func aad(tenant string, r wf.EvidenceRef) []byte {
	b, _ := json.Marshal([4]string{"matrix.investigation.evidence.v1", tenant, r.Scope, r.ID})
	return b
}

func subjectRef(a wf.Actor) string {
	b, _ := json.Marshal([3]string{"matrix.investigation.actor.v1", a.Tenant, a.Subject})
	d := sha256.Sum256(b)
	return hex.EncodeToString(d[:])
}

func appendAudit(ctx context.Context, tx pgx.Tx, a wf.Actor, method, op string, key [32]byte, allowed bool) error {
	status, result := 404, audit.ResultFailure
	if allowed {
		status, result = 200, audit.ResultSuccess
	}
	_, err := audit.WriteChained(ctx, tx, audit.Entry{Username: subjectRef(a), Method: method, Resource: "investigation_evidence",
		ResourceID: hex.EncodeToString(key[:]), Action: op, StatusCode: status, Result: result})
	if err != nil {
		return wf.ErrAudit
	}
	return nil
}

type policy struct {
	at          time.Time
	retention   time.Duration
	maxPayloads int32
}

// All mutating and disclosure operations lock the same scope row first. A
// persisted clock high-water mark prevents rollback from restoring visibility.
func lockPolicy(ctx context.Context, tx pgx.Tx, a wf.Actor, scope string) (policy, error) {
	var p policy
	var seconds int32
	var row int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM investigation_evidence_policies
		WHERE tenant_id=$1 AND scope_id=$2 FOR UPDATE`, a.Tenant, scope).Scan(&row); err != nil {
		return p, err
	}
	err := tx.QueryRow(ctx, `UPDATE investigation_evidence_policies SET observed_at=GREATEST(observed_at,clock_timestamp())
		WHERE tenant_id=$1 AND scope_id=$2 RETURNING observed_at,retention_seconds,max_payloads`, a.Tenant, scope).Scan(&p.at, &seconds, &p.maxPayloads)
	p.retention = time.Duration(seconds) * time.Second
	return p, err
}
