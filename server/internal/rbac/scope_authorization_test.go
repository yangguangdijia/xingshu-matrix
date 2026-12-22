package rbac

import "testing"

func TestScopedPermissionMustMatchTargetAndCeiling(t *testing.T) {
	p := &Principal{Permissions: []string{"workload:read", "workload:write"}, Scopes: &DataScope{Restricted: true, Grants: []ScopeGrant{
		{Type: ScopeProject, Namespaces: []NamespaceRef{{ClusterID: 1, Namespace: "reader"}}, Permissions: []string{"workload:read"}},
		{Type: ScopeProject, Namespaces: []NamespaceRef{{ClusterID: 1, Namespace: "writer"}}, Permissions: []string{"workload:write"}},
		{Type: ScopeCluster, ClusterID: 2, Permissions: []string{"workload:read"}},
	}}}
	if !p.CanIn("workload:write", 1, "writer") || p.CanIn("workload:write", 1, "reader") {
		t.Fatal("permission must follow its target grant")
	}
	if !p.CanClusterWideIn("workload:read", 2) || p.CanClusterWideIn("workload:write", 2) {
		t.Fatal("cluster-wide permission must follow its grant")
	}
	p.Permissions = []string{"workload:read"}
	if p.CanIn("workload:write", 1, "writer") {
		t.Fatal("token ceiling must be enforced")
	}
}
