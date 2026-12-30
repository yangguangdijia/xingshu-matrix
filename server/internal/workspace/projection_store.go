package workspace

import (
	"context"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

func (s *PgStore) projectedWorkspaceSelect(ctx context.Context, scope *rbac.WorkspaceProjectScope, next int) (string, []any, error) {
	if scope == nil || scope.Unrestricted() {
		return wsSelect, nil, nil
	}
	pred, args := scope.SQL("p.cluster_id", "p.namespace", "sc.env", next)
	count := "0::bigint"
	if pred != "FALSE" {
		has, err := s.clusterTable(ctx)
		if err != nil {
			return "", nil, err
		}
		if has {
			count = `(SELECT count(*) FROM workspace_projects p JOIN cluster_clusters sc ON sc.id=p.cluster_id
				WHERE p.workspace_id=w.id AND ` + pred + `)`
		} else {
			args = nil
		}
	}
	return wsSelectPrefix + count + wsSelectSuffix, args, nil
}

func (s *PgStore) visibleWorkspace(ctx context.Context, id int64, scope rbac.WorkspaceProjectScope) (*Workspace, error) {
	q, params, err := s.projectedWorkspaceSelect(ctx, &scope, 2)
	if err != nil {
		return nil, err
	}
	w, err := scanWorkspace(s.DB.QueryRow(ctx, q+` WHERE w.id = $1`, append([]any{id}, params...)...))
	if store.IsNoRows(err) {
		return nil, ErrWorkspaceNotFound
	}
	return w, err
}

func (s *PgStore) visibleProjects(ctx context.Context, id int64, scope rbac.WorkspaceProjectScope) ([]Project, error) {
	var exists bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM workspaces WHERE id=$1)`, id).Scan(&exists); err != nil {
		return nil, err
	}
	if !exists {
		return nil, ErrWorkspaceNotFound
	}
	if scope.Unrestricted() {
		return s.ListProjects(ctx, id)
	}
	predicate, params := scope.SQL("p.cluster_id", "p.namespace", "c.env", 2)
	if predicate == "FALSE" {
		return []Project{}, nil
	}
	has, err := s.clusterTable(ctx)
	if err != nil {
		return nil, err
	}
	if !has {
		return []Project{}, nil
	}
	return s.queryProjects(ctx, projectSelectWithCluster+` WHERE p.workspace_id=$1 AND `+predicate+` ORDER BY p.cluster_id,p.namespace`, append([]any{id}, params...)...)
}
