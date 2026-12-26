package investigationhandoff

import (
	"context"
	"slices"

	"github.com/jackc/pgx/v5"

	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

func loadLedgerCatalog(ctx context.Context, tx pgx.Tx, ref wf.CaseRef, basis wf.Basis) (Catalog, error) {
	if !id(ref.Tenant) || !id(ref.CaseID) || basis.EvidenceVersion == 0 || basis.ScopeVersion == 0 || len(basis.Scopes) == 0 {
		return Catalog{}, wf.ErrUnavailable
	}
	rows, err := tx.Query(ctx, `
		SELECT scope_id, work_id, basis FROM investigation_work
		WHERE tenant_id = $1 AND case_id = $2 AND active
		ORDER BY scope_id`, ref.Tenant, ref.CaseID)
	if err != nil {
		return Catalog{}, wf.ErrUnavailable
	}
	defer rows.Close()

	catalog := Catalog{
		ref:    ref,
		basis:  wf.Basis{EvidenceVersion: basis.EvidenceVersion, ScopeVersion: basis.ScopeVersion},
		scopes: make(map[wf.LocalRef]ScopeBasis, len(basis.Scopes)),
	}
	for rows.Next() {
		work := wf.LocalRef{Tenant: ref.Tenant}
		var local ScopeBasis
		if err := rows.Scan(&work.Scope, &work.WorkID, &local); err != nil || !id(work.Scope) || !id(work.WorkID) || local.Version == 0 {
			return Catalog{}, wf.ErrUnavailable
		}
		if n := len(catalog.basis.Scopes); n > 0 && catalog.basis.Scopes[n-1] >= work.Scope {
			return Catalog{}, wf.ErrUnavailable
		}
		for i, evidence := range local.Evidence {
			if evidence.Scope != work.Scope || !id(evidence.ID) || (i > 0 && compareEvidence(local.Evidence[i-1], evidence) >= 0) {
				return Catalog{}, wf.ErrUnavailable
			}
		}
		catalog.scopes[work] = local
		catalog.basis.Scopes = append(catalog.basis.Scopes, work.Scope)
		catalog.basis.Evidence = append(catalog.basis.Evidence, local.Evidence...)
	}
	if rows.Err() != nil || !slices.Equal(catalog.basis.Scopes, basis.Scopes) || !slices.Equal(catalog.basis.Evidence, basis.Evidence) {
		return Catalog{}, wf.ErrUnavailable
	}
	return catalog, nil
}

func replaceLedgerWork(ctx context.Context, tx pgx.Tx, previous, next Catalog) error {
	for work := range previous.scopes {
		if _, retained := next.scopes[work]; retained {
			continue
		}
		tag, err := tx.Exec(ctx, `
			UPDATE investigation_work SET active = FALSE
			WHERE tenant_id = $1 AND scope_id = $2 AND work_id = $3 AND case_id = $4 AND active`,
			work.Tenant, work.Scope, work.WorkID, previous.ref.CaseID)
		if err != nil || tag.RowsAffected() != 1 {
			return wf.ErrUnavailable
		}
	}
	for work, local := range next.scopes {
		if before, retained := previous.scopes[work]; retained {
			if local.Version == before.Version {
				continue
			}
			tag, err := tx.Exec(ctx, `
				UPDATE investigation_work SET basis = $5
				WHERE tenant_id = $1 AND scope_id = $2 AND work_id = $3 AND case_id = $4 AND active`,
				work.Tenant, work.Scope, work.WorkID, next.ref.CaseID, local)
			if err != nil || tag.RowsAffected() != 1 {
				return wf.ErrUnavailable
			}
			continue
		}
		// A plain insert also checks the retained, inactive keys for reuse.
		tag, err := tx.Exec(ctx, `
			INSERT INTO investigation_work (tenant_id, scope_id, work_id, case_id, state, basis)
			VALUES ($1, $2, $3, $4, $5, $6)`,
			work.Tenant, work.Scope, work.WorkID, next.ref.CaseID, wf.LocalState{Version: 1}, local)
		if store.IsUniqueViolation(err) {
			return wf.ErrConflict
		}
		if err != nil || tag.RowsAffected() != 1 {
			return wf.ErrUnavailable
		}
	}
	return nil
}
