package investigationhandoff

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5"

	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
)

func (s *ledgerStore) ReadLocal(ctx context.Context, a wf.Actor, r wf.LocalRef) (wf.LocalState, error) {
	state, _, err := s.ReadEvidenceLocal(ctx, a, r)
	return state, err
}

func (s *ledgerStore) ReadEvidenceLocal(ctx context.Context, a wf.Actor, r wf.LocalRef) (wf.LocalState, ScopeBasis, error) {
	view, err := ledgerTx(ctx, s, func(tx pgx.Tx) (LocalReview, error) {
		return s.local(ctx, tx, a, r, wf.ReadLocal)
	})
	return view.Work, view.Basis, err
}

func (s *ledgerStore) local(ctx context.Context, tx pgx.Tx, a wf.Actor, r wf.LocalRef, action wf.LocalAction) (LocalReview, error) {
	if !ledgerActor(a, r.Tenant) || !id(r.Scope) || !id(r.WorkID) || !ledgerText(r.Scope, r.WorkID) ||
		s.auth.LockLocal(ctx, tx, a, r, wf.ReadLocal) != nil {
		return LocalReview{}, wf.ErrUnavailable
	}
	if action != wf.ReadLocal && s.auth.LockLocal(ctx, tx, a, r, action) != nil {
		return LocalReview{}, wf.ErrUnavailable
	}

	// Never join the case: a hidden scope's revision cannot invalidate local work.
	var view LocalReview
	err := tx.QueryRow(ctx, `SELECT state, basis FROM investigation_work
		WHERE tenant_id=$1 AND scope_id=$2 AND work_id=$3 AND active FOR UPDATE`,
		r.Tenant, r.Scope, r.WorkID).Scan(&view.Work, &view.Basis)
	if err != nil || view.Work.Version == 0 || view.Basis.Version == 0 || ctx.Err() != nil {
		return LocalReview{}, wf.ErrUnavailable
	}
	for _, e := range view.Basis.Evidence {
		if e.Scope != r.Scope || !id(e.ID) {
			return LocalReview{}, wf.ErrUnavailable
		}
	}
	return view, nil
}

// Plain workflow mutations lack the caller's expected local evidence revision.
func (*ledgerStore) TransactLocal(context.Context, wf.Actor, wf.LocalRef, wf.LocalAction,
	func(wf.LocalState) (wf.LocalState, wf.LocalEvent, error)) (wf.LocalState, error) {
	return wf.LocalState{}, wf.ErrUnavailable
}

func (s *ledgerStore) TransactEvidenceLocal(ctx context.Context, a wf.Actor, r wf.LocalRef, action wf.LocalAction,
	transition func(wf.LocalState, ScopeBasis) (wf.LocalState, LocalEvidenceEvent, error)) (wf.LocalState, error) {
	if transition == nil || (action != wf.Claim && action != wf.Note && action != wf.Conclude) {
		return wf.LocalState{}, wf.ErrUnavailable
	}
	return ledgerTx(ctx, s, func(tx pgx.Tx) (wf.LocalState, error) {
		view, err := s.local(ctx, tx, a, r, action)
		if err != nil {
			return wf.LocalState{}, err
		}
		next, event, err := transition(view.Work, view.Basis)
		if err != nil {
			return wf.LocalState{}, err
		}
		if !ledgerText(event.Workflow.Reason) {
			return wf.LocalState{}, wf.ErrInvalid
		}
		tag, err := tx.Exec(ctx, `UPDATE investigation_work SET state=$4
			WHERE tenant_id=$1 AND scope_id=$2 AND work_id=$3 AND active`,
			r.Tenant, r.Scope, r.WorkID, next)
		if err != nil || tag.RowsAffected() != 1 {
			return wf.LocalState{}, wf.ErrUnavailable
		}
		tag, err = tx.Exec(ctx, `INSERT INTO investigation_local_events
			(tenant_id, scope_id, work_id, revision, event) VALUES ($1,$2,$3,$4::text::numeric,$5)`,
			r.Tenant, r.Scope, r.WorkID, strconv.FormatUint(next.Version, 10), event)
		if err != nil || tag.RowsAffected() != 1 {
			return wf.LocalState{}, wf.ErrAudit
		}
		return next, nil
	})
}
