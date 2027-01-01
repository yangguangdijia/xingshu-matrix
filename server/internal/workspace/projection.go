package workspace

import (
	"context"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

type scopedWorkspaceStore interface {
	visibleWorkspace(context.Context, int64, rbac.WorkspaceProjectScope) (*Workspace, error)
	visibleProjects(context.Context, int64, rbac.WorkspaceProjectScope) ([]Project, error)
}

// visibleProject consumes the trusted project row, not a client-supplied scope.
func visibleProject(scope rbac.WorkspaceProjectScope, row Project) bool {
	return scope.Allows(row.ClusterID, row.Namespace, row.ClusterEnv, row.ClusterExists)
}

// VisibleProjects is the request-scoped read entry point. Internal mutation
// helpers and their existing permissions are not changed.
func (s *Service) VisibleProjects(ctx context.Context, p *rbac.Principal, id int64) ([]Project, error) {
	if id <= 0 || !p.Can(PermRead) || !p.CanWorkspace(id) {
		return nil, mapErr(ErrWorkspaceNotFound)
	}
	projectScope := rbac.ProjectReadScope(p)
	if store, ok := s.Store.(scopedWorkspaceStore); ok {
		items, err := store.visibleProjects(ctx, id, projectScope)
		return items, mapErr(err)
	}
	items, err := s.ListProjects(ctx, id)
	if err != nil {
		return nil, err
	}
	if projectScope.Unrestricted() {
		return items, nil
	}
	visible := make([]Project, 0, len(items))
	for _, row := range items {
		if row.WorkspaceID == id && visibleProject(projectScope, row) {
			visible = append(visible, row)
		}
	}
	return visible, nil
}

func (s *Service) VisibleWorkspace(ctx context.Context, p *rbac.Principal, id int64) (*Workspace, error) {
	if id <= 0 || !p.Can(PermRead) || !p.CanWorkspace(id) {
		return nil, mapErr(ErrWorkspaceNotFound)
	}
	projectScope := rbac.ProjectReadScope(p)
	if store, ok := s.Store.(scopedWorkspaceStore); ok {
		item, err := store.visibleWorkspace(ctx, id, projectScope)
		return item, mapErr(err)
	}
	w, err := s.GetWorkspace(ctx, id)
	if err != nil {
		return nil, err
	}
	projected := *w
	if err := s.projectWorkspaceCount(ctx, projectScope, &projected); err != nil {
		return nil, err
	}
	return &projected, nil
}

// Count only projects the same caller could enumerate. No unfiltered count
// is returned when the project view could not be read.
func (s *Service) projectWorkspaceCount(ctx context.Context, projectScope rbac.WorkspaceProjectScope, w *Workspace) error {
	if projectScope.Unrestricted() {
		return nil
	}
	rows, err := s.Store.ListProjects(ctx, w.ID)
	if err != nil {
		return mapErr(err)
	}
	w.ProjectCount = 0
	for _, row := range rows {
		if row.WorkspaceID == w.ID && visibleProject(projectScope, row) {
			w.ProjectCount++
		}
	}
	return nil
}
