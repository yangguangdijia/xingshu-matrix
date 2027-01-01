package investigationhandoff

import (
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

// Create records the first trusted catalog as revision one. A repeated key is
// a conflict, never permission to replace an existing case's basis or history.
func (l *Ledger) Create(ctx context.Context, a wf.Actor, c Catalog, reason string) (wf.GlobalState, error) {
	if l == nil || l.backend == nil || !ledgerActor(a, c.ref.Tenant) {
		return wf.GlobalState{}, wf.ErrUnavailable
	}
	if !validLedgerCatalog(c) || !ledgerText(reason) || strings.TrimSpace(reason) == "" || len(reason) > 4096 {
		return wf.GlobalState{}, wf.ErrInvalid
	}
	s := l.backend
	return ledgerTx(ctx, s, func(tx pgx.Tx) (wf.GlobalState, error) {
		if err := s.lockCase(ctx, tx, a, c.ref, wf.UpdateBasis); err != nil {
			return wf.GlobalState{}, err
		}
		if err := s.lockScopes(ctx, tx, a, c.ref, c.basis.Scopes, nil); err != nil {
			return wf.GlobalState{}, err
		}
		initial := wf.GlobalState{Version: 1, Status: wf.Open, Basis: c.Basis()}
		tag, err := tx.Exec(ctx, `INSERT INTO investigation_cases (tenant_id, case_id, state) VALUES ($1,$2,$3)`,
			c.ref.Tenant, c.ref.CaseID, initial)
		if store.IsUniqueViolation(err) {
			return wf.GlobalState{}, wf.ErrConflict
		}
		if err != nil || tag.RowsAffected() != 1 {
			return wf.GlobalState{}, wf.ErrUnavailable
		}
		if err := replaceLedgerWork(ctx, tx, Catalog{}, c); err != nil {
			return wf.GlobalState{}, err
		}
		event := wf.GlobalEvent{Actor: a, Ref: c.ref, Action: wf.UpdateBasis, After: initial.Revision(), Reason: reason}
		return initial, appendCaseEvent(ctx, tx, event, c.WorkItems())
	})
}

func appendCaseEvent(ctx context.Context, tx pgx.Tx, event wf.GlobalEvent, items []WorkItem) error {
	if !ledgerText(event.Reason, event.Conclusion, event.InsufficientEvidence) {
		return wf.ErrInvalid
	}
	// Only a basis revision carries a full snapshot. Other events reference it
	// by revision, with SQL NULL rather than a JSON null in the catalog column.
	var catalog any
	if items != nil {
		catalog = items
	}
	tag, err := tx.Exec(ctx, `INSERT INTO investigation_case_events
		(tenant_id, case_id, revision, event, catalog) VALUES ($1,$2,$3::text::numeric,$4,$5)`,
		event.Ref.Tenant, event.Ref.CaseID, strconv.FormatUint(event.After.State, 10), event, catalog)
	if err != nil || tag.RowsAffected() != 1 {
		return wf.ErrAudit
	}
	return nil
}

func (s *ledgerStore) ReadGlobal(ctx context.Context, a wf.Actor, r wf.CaseRef) (wf.GlobalState, error) {
	return ledgerTx(ctx, s, func(tx pgx.Tx) (wf.GlobalState, error) {
		return s.global(ctx, tx, a, r, wf.Review, nil)
	})
}

func (s *ledgerStore) global(ctx context.Context, tx pgx.Tx, a wf.Actor, r wf.CaseRef, action wf.GlobalAction, extra []string) (wf.GlobalState, error) {
	if err := s.lockCase(ctx, tx, a, r, action); err != nil {
		return wf.GlobalState{}, err
	}
	var current wf.GlobalState
	err := tx.QueryRow(ctx, `SELECT state FROM investigation_cases WHERE tenant_id=$1 AND case_id=$2 FOR UPDATE`,
		r.Tenant, r.CaseID).Scan(&current)
	if err != nil || current.Version == 0 || current.Basis.ScopeVersion == 0 || current.Basis.EvidenceVersion == 0 {
		return wf.GlobalState{}, wf.ErrUnavailable
	}
	if err := s.lockScopes(ctx, tx, a, r, current.Basis.Scopes, extra); err != nil {
		return wf.GlobalState{}, err
	}
	for _, e := range current.Basis.Evidence {
		if _, ok := slices.BinarySearch(current.Basis.Scopes, e.Scope); !ok || !id(e.ID) {
			return wf.GlobalState{}, wf.ErrUnavailable
		}
	}
	return current, nil
}

type caseTransition func(wf.GlobalState) (wf.GlobalState, wf.GlobalEvent, error)

func (s *ledgerStore) TransactGlobal(ctx context.Context, a wf.Actor, r wf.CaseRef, action wf.GlobalAction, extra []string,
	transition func(wf.GlobalState) (wf.GlobalState, wf.GlobalEvent, error)) (wf.GlobalState, error) {
	// Updates without a verified replacement catalog cannot move the basis.
	if action != wf.Close && action != wf.Verify && action != wf.Reopen {
		return wf.GlobalState{}, wf.ErrUnavailable
	}
	return s.changeCase(ctx, a, r, action, extra, nil, transition)
}

func (s *ledgerStore) TransactCatalog(ctx context.Context, a wf.Actor, next Catalog, extra []string,
	transition func(wf.GlobalState) (wf.GlobalState, wf.GlobalEvent, error)) (wf.GlobalState, error) {
	if !validLedgerCatalog(next) || !slices.Equal(extra, next.basis.Scopes) {
		return wf.GlobalState{}, wf.ErrInvalid
	}
	return s.changeCase(ctx, a, next.ref, wf.UpdateBasis, next.basis.Scopes, &next, transition)
}

func (s *ledgerStore) changeCase(ctx context.Context, a wf.Actor, r wf.CaseRef, action wf.GlobalAction, extra []string,
	replacement *Catalog, transition caseTransition) (wf.GlobalState, error) {
	if transition == nil {
		return wf.GlobalState{}, wf.ErrUnavailable
	}
	return ledgerTx(ctx, s, func(tx pgx.Tx) (wf.GlobalState, error) {
		current, err := s.global(ctx, tx, a, r, action, extra)
		if err != nil {
			return wf.GlobalState{}, err
		}
		var previous Catalog
		if replacement != nil {
			previous, err = loadLedgerCatalog(ctx, tx, r, current.Basis)
			if err != nil {
				return wf.GlobalState{}, err
			}
			if err := replacement.ValidateReplacement(previous); err != nil {
				return wf.GlobalState{}, err
			}
		}
		next, event, err := transition(current)
		if err != nil {
			return wf.GlobalState{}, err
		}
		var items []WorkItem
		if replacement != nil {
			if err := replaceLedgerWork(ctx, tx, previous, *replacement); err != nil {
				return wf.GlobalState{}, err
			}
			items = replacement.WorkItems()
		}
		tag, err := tx.Exec(ctx, `UPDATE investigation_cases SET state=$3 WHERE tenant_id=$1 AND case_id=$2`,
			r.Tenant, r.CaseID, next)
		if err != nil || tag.RowsAffected() != 1 {
			return wf.GlobalState{}, wf.ErrUnavailable
		}
		return next, appendCaseEvent(ctx, tx, event, items)
	})
}
