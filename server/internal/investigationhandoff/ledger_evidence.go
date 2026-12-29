package investigationhandoff

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"

	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

// LockLocalEvidence is the transaction-scoped form of Local. The caller owns
// the transaction and must not disclose the view until it commits. Policy or
// lookup failures reveal no scope or work state.
func (l *Ledger) LockLocalEvidence(ctx context.Context, tx pgx.Tx, a wf.Actor, r wf.LocalRef) (LocalReview, error) {
	if l == nil || l.backend == nil || tx == nil {
		return LocalReview{}, wf.ErrUnavailable
	}
	// Isolate lookup/grant failures so a caller can still append the denial to
	// its transaction. Successful savepoint release preserves parent locks.
	nested, err := tx.Begin(ctx)
	if err != nil {
		return LocalReview{}, err
	}
	defer func() { _ = nested.Rollback(ctx) }()
	view, err := l.backend.local(ctx, nested, a, r, wf.ReadLocal)
	if err != nil {
		if errors.Is(err, wf.ErrUnavailable) {
			return LocalReview{}, wf.ErrUnavailable
		}
		return LocalReview{}, err
	}
	if err := nested.Commit(ctx); err != nil {
		return LocalReview{}, err
	}
	return view, nil
}
