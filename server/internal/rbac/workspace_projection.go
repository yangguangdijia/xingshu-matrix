package rbac

import (
	"fmt"
	"slices"
	"sort"
)

// WorkspaceProjectScope is a request-local allowlist derived from the current
// resolved principal. It does not accept workspace, cluster or environment
// values from clients. Its zero value denies all projects.
type WorkspaceProjectScope struct {
	allEnvironments bool
	allProjects     bool
	environments    []string
	clusters        []int64
	projects        []NamespaceRef
}

func ProjectReadScope(p *Principal) WorkspaceProjectScope {
	if p == nil || !p.Can("namespace:read") {
		return WorkspaceProjectScope{}
	}
	s := WorkspaceProjectScope{allProjects: !p.Restricted(), allEnvironments: p.EnvScope == nil || slices.Contains(p.EnvScope, "*")}
	if !s.allEnvironments {
		s.environments = slices.Clone(p.EnvScope)
	}
	if s.allProjects {
		return s
	}
	clusters := map[int64]bool{}
	projects := map[NamespaceRef]bool{}
	for _, g := range p.Scopes.Grants {
		if !Match(g.Permissions, "namespace:read") {
			continue
		}
		if g.Type == ScopeCluster {
			clusters[g.ClusterID] = true
		}
		for _, n := range g.Namespaces {
			projects[n] = true
		}
	}
	for id := range clusters {
		s.clusters = append(s.clusters, id)
	}
	for n := range projects {
		s.projects = append(s.projects, n)
	}
	slices.Sort(s.clusters)
	sort.Slice(s.projects, func(i, j int) bool {
		a, b := s.projects[i], s.projects[j]
		if a.ClusterID != b.ClusterID {
			return a.ClusterID < b.ClusterID
		}
		return a.Namespace < b.Namespace
	})
	return s
}

func (s WorkspaceProjectScope) Unrestricted() bool { return s.allEnvironments && s.allProjects }

func (s WorkspaceProjectScope) Allows(cluster int64, namespace, environment string, exists bool) bool {
	if s.Unrestricted() {
		return true
	}
	return exists && environment != "" && (s.allEnvironments || slices.Contains(s.environments, environment)) &&
		(s.allProjects || slices.Contains(s.clusters, cluster) || slices.Contains(s.projects, NamespaceRef{ClusterID: cluster, Namespace: namespace}))
}

// SQL uses only static identifiers selected by the repository, and binds all
// environment and project data. Pipeline callers must apply the workspace
// parent filter separately. The cluster table is required for scoped lookups.
func (s WorkspaceProjectScope) SQL(clusterCol, namespaceCol, envCol string, next int) (string, []any) {
	if s.Unrestricted() {
		return "TRUE", nil
	}
	if (!s.allEnvironments && len(s.environments) == 0) || (!s.allProjects && len(s.clusters) == 0 && len(s.projects) == 0) {
		return "FALSE", nil
	}
	fragment := fmt.Sprintf("(%s IS NOT NULL AND %s <> '')", envCol, envCol)
	args := []any{}
	if !s.allEnvironments {
		fragment += fmt.Sprintf(" AND %s = ANY($%d::text[])", envCol, next)
		args = append(args, s.environments)
		next++
	}
	if !s.allProjects {
		ids := make([]int64, len(s.projects))
		names := make([]string, len(s.projects))
		for i, n := range s.projects {
			ids[i], names[i] = n.ClusterID, n.Namespace
		}
		clusters := s.clusters
		if clusters == nil {
			clusters = []int64{}
		}
		fragment += fmt.Sprintf(" AND (%s = ANY($%d::bigint[]) OR (%s,%s) IN (SELECT c,n FROM unnest($%d::bigint[],$%d::text[]) AS scope(c,n)))",
			clusterCol, next, clusterCol, namespaceCol, next+1, next+2)
		args = append(args, clusters, ids, names)
	}
	return "(" + fragment + ")", args
}
