package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	discoveryfake "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestEventLimitAppliesAfterScopeFilter(t *testing.T) {
	now := time.Now()
	cs := fake.NewSimpleClientset(
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: "other"}, LastTimestamp: metav1.NewTime(now)},
		&corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: "allowed", Namespace: "apps"}, LastTimestamp: metav1.NewTime(now.Add(-time.Minute))},
	)
	rows, err := listEventRows(context.Background(), cs, eventQuery{Limit: 1, AllowNamespace: func(ns string) bool { return ns == "apps" }})
	if err != nil || len(rows) != 1 || rows[0].Namespace != "apps" {
		t.Fatalf("events: %+v, %v", rows, err)
	}
}

func TestScopedProjectsReadOnlySelectedNamespaces(t *testing.T) {
	cs := fake.NewSimpleClientset(
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "apps", Labels: map[string]string{"team": "web"}}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other"}},
		&corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "budget", Namespace: "apps"}},
	)
	rows, sources, err := readScopedProjectRows(context.Background(), &kubeClients{cs: cs}, "team=web", time.Now(), []string{"apps"})
	if err != nil || len(rows) != 1 || rows[0].Name != "apps" || len(rows[0].ResourceQuotas) != 1 || !sources["namespaces"].Complete {
		t.Fatalf("rows=%+v sources=%+v err=%v", rows, sources, err)
	}
	for _, action := range cs.Actions() {
		if action.GetResource().Resource != "namespaces" && action.GetNamespace() != "apps" {
			t.Fatalf("unexpected namespace read: %v", action)
		}
	}
}

func TestEndpointReadsOnlySelectedNamespaces(t *testing.T) {
	cs := fake.NewSimpleClientset()
	var seen []string
	cs.PrependReactor("list", "endpointslices", func(action k8stesting.Action) (bool, runtime.Object, error) {
		ns := action.GetNamespace()
		seen = append(seen, ns)
		return true, &discoveryv1.EndpointSliceList{Items: []discoveryv1.EndpointSlice{{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: ns, Labels: map[string]string{discoveryv1.LabelServiceName: "web"}}}}}, nil
	})
	result := readNetworkEndpointNamespaces(context.Background(), &kubeClients{cs: cs}, []string{"apps", "ops"}, "")
	if !result.Available || result.Truncated || len(result.Items) != 2 || !reflect.DeepEqual(seen, []string{"apps", "ops"}) {
		t.Fatalf("result=%+v seen=%v", result, seen)
	}
}

func TestHelmReadsOnlySelectedNamespaces(t *testing.T) {
	cs := fake.NewSimpleClientset()
	var seen []string
	cs.PrependReactor("list", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		seen = append(seen, action.GetNamespace())
		return true, &corev1.SecretList{}, nil
	})
	rows, truncated, err := readHelmNamespaces(context.Background(), &kubeClients{cs: cs}, []string{"apps", "ops"})
	if err != nil || truncated || len(rows) != 0 || !reflect.DeepEqual(seen, []string{"apps", "ops"}) {
		t.Fatalf("reads=%v rows=%v truncated=%v err=%v", seen, rows, truncated, err)
	}
}

func TestScopedReadersReportTruncationAndTimeout(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "secrets", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() != "apps" {
			t.Fatalf("unexpected namespace %q", action.GetNamespace())
		}
		return true, &corev1.SecretList{ListMeta: metav1.ListMeta{Continue: "next"}, Items: make([]corev1.Secret, resourceListCap)}, nil
	})
	_, truncated, err := readHelmNamespaces(context.Background(), &kubeClients{cs: cs}, []string{"apps"})
	if err != nil || !truncated {
		t.Fatalf("Helm truncation=%v error=%v", truncated, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := readScopedProjectRows(ctx, &kubeClients{cs: fake.NewSimpleClientset()}, "", time.Now(), []string{"apps"}); err == nil {
		t.Fatal("canceled project read returned success")
	}
}

func TestScopedProjectCancellationAndEmptyResults(t *testing.T) {
	cs := fake.NewSimpleClientset()
	rows, sources, err := readScopedProjectRows(context.Background(), &kubeClients{cs: cs}, "", time.Now(), []string{"missing"})
	if err != nil || len(rows) != 0 || !sources["namespaces"].Complete {
		t.Fatalf("ordinary not-found: %v %+v %v", rows, sources, err)
	}
	for _, tc := range []struct {
		name       string
		context    func() (context.Context, context.CancelFunc)
		expected   error
		namespaces []string
	}{
		{"canceled missing", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}, context.Canceled, []string{"missing"}},
		{"canceled empty", func() (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			return ctx, cancel
		}, context.Canceled, nil},
		{"expired deadline", func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		}, context.DeadlineExceeded, []string{"missing"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.context()
			defer cancel()
			_, _, err := readScopedProjectRows(ctx, &kubeClients{cs: cs}, "", time.Now(), tc.namespaces)
			if !errors.Is(err, tc.expected) {
				t.Fatalf("got %v, want %v", err, tc.expected)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs.PrependReactor("get", "namespaces", func(action k8stesting.Action) (bool, runtime.Object, error) { cancel(); return false, nil, nil })
	if _, _, err := readScopedProjectRows(ctx, &kubeClients{cs: cs}, "", time.Now(), []string{"missing"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel during not-found: %v", err)
	}
}

func newScopedRBACDynamicFake() *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "serviceaccounts"}:                                  "ServiceAccountList",
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"}:        "RoleList",
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"}: "RoleBindingList",
	})
}

func TestScopedRBACListsOnlyGrantedNamespaces(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.Discovery().(*discoveryfake.FakeDiscovery).Resources = []*metav1.APIResourceList{
		{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "serviceaccounts", Namespaced: true, Verbs: metav1.Verbs{"list"}}}},
		{GroupVersion: "rbac.authorization.k8s.io/v1", APIResources: []metav1.APIResource{{Name: "roles", Namespaced: true, Verbs: metav1.Verbs{"list"}}, {Name: "rolebindings", Namespaced: true, Verbs: metav1.Verbs{"list"}}}},
	}
	dyn := newScopedRBACDynamicFake()
	seen := map[string]int{}
	dyn.PrependReactor("list", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() != "apps" {
			t.Fatalf("unexpected namespace: %q", action.GetNamespace())
		}
		seen[action.GetResource().Resource]++
		return true, &unstructured.UnstructuredList{Items: []unstructured.Unstructured{{Object: map[string]any{"metadata": map[string]any{"name": "reader", "namespace": "apps"}}}}}, nil
	})
	items, err := rbacListScoped(context.Background(), &kubeClients{cs: cs, dyn: dyn}, []string{"apps"})
	if err != nil || len(items) != 3 {
		t.Fatalf("inventory=%v err=%v", items, err)
	}
	for _, key := range []string{"serviceaccounts", "roles", "rolebindings"} {
		if seen[key] != 1 || !items[key].Available || len(items[key].Items) != 1 {
			t.Fatalf("%s: seen=%d value=%+v", key, seen[key], items[key])
		}
	}
}

func TestScopedRBACPartialAndCancellation(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.Discovery().(*discoveryfake.FakeDiscovery).Resources = []*metav1.APIResourceList{{GroupVersion: "v1", APIResources: []metav1.APIResource{{Name: "serviceaccounts", Namespaced: true, Verbs: metav1.Verbs{"list"}}}}, {GroupVersion: "rbac.authorization.k8s.io/v1", APIResources: []metav1.APIResource{{Name: "roles", Namespaced: true, Verbs: metav1.Verbs{"list"}}, {Name: "rolebindings", Namespaced: true, Verbs: metav1.Verbs{"list"}}}}}
	dyn := newScopedRBACDynamicFake()
	dyn.PrependReactor("list", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetResource().Resource == "roles" {
			return true, &unstructured.UnstructuredList{Object: map[string]any{"metadata": map[string]any{"continue": "next"}}, Items: make([]unstructured.Unstructured, capabilityMaxItems)}, nil
		}
		return true, &unstructured.UnstructuredList{}, nil
	})
	items, err := rbacListScoped(context.Background(), &kubeClients{cs: cs, dyn: dyn}, []string{"apps"})
	if err != nil || !items["roles"].Truncated || items["roles"].Available || items["roles"].State != "partial" {
		t.Fatalf("partial=%+v err=%v", items["roles"], err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := rbacListScoped(ctx, &kubeClients{cs: cs, dyn: dyn}, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled inventory: %v", err)
	}
}

func TestProjectShellResolvedResourceScope(t *testing.T) {
	for _, tc := range []struct {
		resource schema.GroupVersionResource
		allowed  bool
	}{
		{schema.GroupVersionResource{Group: "apps", Resource: "deployments"}, true},
		{schema.GroupVersionResource{Resource: "pods"}, true},
		{schema.GroupVersionResource{Group: "custom.example", Resource: "pods"}, false},
		{schema.GroupVersionResource{Resource: "secrets"}, false},
	} {
		if got := kubectlAllowedResource(tc.resource); got != tc.allowed {
			t.Errorf("%v allowed=%v", tc.resource, got)
		}
	}
}

func TestProjectShellAndNamespaceSelection(t *testing.T) {
	p := &rbac.Principal{Permissions: []string{PermWorkloadRead, PermConfigRead}, Scopes: &rbac.DataScope{Restricted: true, Grants: []rbac.ScopeGrant{
		{Type: rbac.ScopeCluster, ClusterID: 1, Permissions: []string{PermConfigRead}},
		{Type: rbac.ScopeProject, Namespaces: []rbac.NamespaceRef{{ClusterID: 1, Namespace: "apps"}}, Permissions: []string{PermWorkloadRead}},
	}}}
	if got := readableNamespaces(p, 1, PermWorkloadRead); !reflect.DeepEqual(got, []string{"apps"}) {
		t.Fatalf("namespaces: %v", got)
	}
	if got := readableNamespaces(p, 1, PermConfigRead); got != nil {
		t.Fatalf("expected cluster-wide scope: %v", got)
	}
	for _, tc := range []struct {
		command string
		allowed bool
	}{
		{"get pods -n apps", true}, {"describe node node1 -n apps", false},
		{"get pods -n other", false}, {"get pods -A", false},
		{"logs web -n apps", true}, {"get secrets -n apps", false},
	} {
		a, err := parseKubectl(tc.command, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := kubectlScopeAllowed(p, 1, PermWorkloadRead, a); got != tc.allowed {
			t.Errorf("%q: got %v", tc.command, got)
		}
	}
}

func TestNetworkManifestUsesActualNamespacePermission(t *testing.T) {
	cl := &Cluster{ID: 1, Name: "one", Env: "prod"}
	p := &rbac.Principal{Permissions: []string{PermNetworkWrite}, EnvScope: []string{"prod"}, Scopes: &rbac.DataScope{Restricted: true, Grants: []rbac.ScopeGrant{{Type: rbac.ScopeProject, Namespaces: []rbac.NamespaceRef{{ClusterID: 1, Namespace: "apps"}}, Permissions: []string{PermNetworkWrite}}}}}
	for _, tc := range []struct {
		namespace string
		allow     bool
	}{{"apps", true}, {"other", false}} {
		raw, _ := json.Marshal(networkConfigurationApplyParams{YAML: "apiVersion: networking.k8s.io/v1\nkind: Ingress\nmetadata:\n  name: web\n  namespace: " + tc.namespace + "\n"})
		err := authorizeChange(p, cl, changePayload{ClusterID: 1, Cluster: "one", Action: "network_configuration_apply", Params: raw})
		if (err == nil) != tc.allow {
			t.Errorf("namespace %s: %v", tc.namespace, err)
		}
	}
}

func TestAuthorizeChangeScope(t *testing.T) {
	cl := &Cluster{ID: 1, Name: "one", Env: "prod"}
	p := &rbac.Principal{Permissions: []string{PermWorkloadRead, PermWorkloadWrite}, EnvScope: []string{"prod"}, Scopes: &rbac.DataScope{Restricted: true, Grants: []rbac.ScopeGrant{
		{Type: rbac.ScopeProject, Namespaces: []rbac.NamespaceRef{{ClusterID: 1, Namespace: "read-only"}}, Permissions: []string{PermWorkloadRead}},
		{Type: rbac.ScopeProject, Namespaces: []rbac.NamespaceRef{{ClusterID: 1, Namespace: "allowed"}}, Permissions: []string{PermWorkloadWrite}},
	}}}
	for _, tc := range []struct {
		name, ns, action string
		allowed          bool
	}{
		{"allowed target", "allowed", "scale", true},
		{"other permission in target", "read-only", "scale", false},
		{"ungranted target", "other", "scale", false},
		{"cluster-wide action", "", "apply", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := authorizeChange(p, cl, changePayload{ClusterID: 1, Cluster: "one", Namespace: tc.ns, Action: tc.action})
			if (err == nil) != tc.allowed {
				t.Fatalf("allowed=%v, error=%v", tc.allowed, err)
			}
		})
	}
	manifest := func(ns string) json.RawMessage {
		raw, _ := json.Marshal(applyParams{YAML: "apiVersion: v1\nkind: Pod\nmetadata:\n  name: test\n  namespace: " + ns + "\n"})
		return raw
	}
	for _, tc := range []struct {
		ns      string
		allowed bool
	}{{"allowed", true}, {"read-only", false}} {
		err := authorizeChange(p, cl, changePayload{ClusterID: 1, Cluster: "one", Action: "apply", Params: manifest(tc.ns)})
		if (err == nil) != tc.allowed {
			t.Fatalf("manifest %s: %v", tc.ns, err)
		}
	}
	if err := authorizeChange(p, &Cluster{ID: 2, Name: "two", Env: "prod"}, changePayload{ClusterID: 2, Cluster: "two", Action: "scale", Namespace: "allowed"}); err == nil {
		t.Fatal("ungranted cluster allowed")
	}
}
