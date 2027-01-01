package investigationhandoff

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

//go:embed migrations/*.up.sql
var ledgerSQL embed.FS

// LedgerMigrations is opt-in, independent of the core startup migrations.
func LedgerMigrations() store.MigrationSource {
	files, err := fs.Sub(ledgerSQL, "migrations")
	if err != nil {
		panic(err)
	}
	return store.MigrationSource{Module: "investigation_ledger", FS: files}
}

// LedgerAuthority must authenticate the actor from ctx and pin each decision
// through completion of tx, including revocation, membership and token limits.
// A cached decision or a second check outside the transaction is insufficient.
// LockScopes must cover read access to every supplied scope and its evidence.
// LockCase must check the exact action, including on a not-yet-created case.
// Implementations must neither commit tx nor authorize on the worker's identity.
type LedgerAuthority interface {
	LockLocal(context.Context, pgx.Tx, wf.Actor, wf.LocalRef, wf.LocalAction) error
	LockCase(context.Context, pgx.Tx, wf.Actor, wf.CaseRef, wf.GlobalAction) error
	LockScopes(context.Context, pgx.Tx, wf.Actor, wf.CaseRef, []string) error
}

// Ledger exposes only the evidence-aware workflow, never raw transition callbacks.
// Actor, catalog and scope-safe text must be supplied by trusted server code.
type Ledger struct {
	Service
	backend *ledgerStore
}

type ledgerStore struct {
	pool *pgxpool.Pool
	auth LedgerAuthority
}

var _ Store = (*ledgerStore)(nil)

func NewLedger(pool *pgxpool.Pool, auth LedgerAuthority) (*Ledger, error) {
	if pool == nil || auth == nil {
		return nil, wf.ErrUnavailable
	}
	s := &ledgerStore{pool: pool, auth: auth}
	return &Ledger{Service: New(s), backend: s}, nil
}

// Use a pool, not a caller's pgx.Tx: releasing a savepoint is not a durable
// commit. A lost commit reply never returns a candidate or triggers a replay.
func ledgerTx[T any](ctx context.Context, s *ledgerStore, apply func(pgx.Tx) (T, error)) (T, error) {
	var result, zero T
	if s == nil || ctx.Err() != nil {
		return zero, wf.ErrUnavailable
	}
	err := store.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		var err error
		result, err = apply(tx)
		if err != nil {
			return err
		}
		return ctx.Err()
	})
	switch {
	case err == nil:
		return result, nil
	case errors.Is(err, wf.ErrConflict):
		return zero, wf.ErrConflict
	case errors.Is(err, wf.ErrInvalid):
		return zero, wf.ErrInvalid
	case errors.Is(err, wf.ErrAudit):
		return zero, wf.ErrAudit
	default:
		return zero, wf.ErrUnavailable
	}
}

func ledgerActor(a wf.Actor, tenant string) bool {
	return a.Tenant == tenant && id(a.Tenant) && id(a.Subject) && utf8.ValidString(a.Tenant) && utf8.ValidString(a.Subject)
}

// PostgreSQL rejects NUL, while encoding/json silently replaces malformed UTF-8.
func ledgerText(values ...string) bool {
	for _, v := range values {
		if !utf8.ValidString(v) || strings.ContainsRune(v, 0) {
			return false
		}
	}
	return true
}

func validLedgerCatalog(c Catalog) bool {
	if !id(c.ref.CaseID) || !ledgerText(c.ref.CaseID) || len(c.scopes) == 0 {
		return false
	}
	for work, local := range c.scopes {
		if !ledgerText(work.Scope, work.WorkID) {
			return false
		}
		for _, e := range local.Evidence {
			if !ledgerText(e.ID) {
				return false
			}
		}
	}
	return true
}

func (s *ledgerStore) lockCase(ctx context.Context, tx pgx.Tx, a wf.Actor, r wf.CaseRef, action wf.GlobalAction) error {
	if !ledgerActor(a, r.Tenant) || !id(r.CaseID) || !ledgerText(r.CaseID) ||
		s.auth.LockCase(ctx, tx, a, r, wf.Review) != nil {
		return wf.ErrUnavailable
	}
	if action != wf.Review && s.auth.LockCase(ctx, tx, a, r, action) != nil {
		return wf.ErrUnavailable
	}
	return nil
}

func (s *ledgerStore) lockScopes(ctx context.Context, tx pgx.Tx, a wf.Actor, r wf.CaseRef, current, extra []string) error {
	if len(current) == 0 || !slices.IsSorted(current) {
		return wf.ErrUnavailable
	}
	scopes := slices.Concat(current, extra)
	slices.Sort(scopes)
	scopes = slices.Compact(scopes)
	if slices.ContainsFunc(scopes, func(scope string) bool { return !id(scope) }) ||
		s.auth.LockScopes(ctx, tx, a, r, scopes) != nil || ctx.Err() != nil {
		return wf.ErrUnavailable
	}
	return nil
}
