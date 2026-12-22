package cluster

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// This uses an isolated schema in MATRIX_TEST_DATABASE_URL, never a live cluster.
func TestApprovedChangeRechecksDatabaseScopeBeforeWrite(t *testing.T) {
	url := integrationTestDatabaseURL()
	if url == "" {
		t.Skip("set MATRIX_TEST_DATABASE_URL to run PostgreSQL approval scope test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	pool, cleanup := integrationIsolatedPool(t, ctx, url)
	defer cleanup()
	statements := []string{
		`CREATE TABLE users (id bigint primary key, status text not null)`,
		`CREATE TABLE roles (id bigint primary key, code text not null, env_scope text[] not null default '{}')`,
		`CREATE TABLE role_permissions (role_id bigint not null, permission text not null)`,
		`CREATE TABLE user_roles (user_id bigint not null, role_id bigint not null)`,
		`CREATE TABLE user_group_members (user_id bigint not null, group_id bigint not null)`,
		`CREATE TABLE role_bindings (id bigint primary key, role_id bigint not null, user_id bigint, group_id bigint, scope text not null, scope_value text not null)`,
		`CREATE TABLE workspace_members (workspace_id bigint not null, user_id bigint, group_id bigint, role text not null)`,
		`CREATE TABLE workspace_projects (workspace_id bigint not null, cluster_id bigint not null, namespace text not null)`,
		`INSERT INTO users VALUES (1,'active')`,
		`INSERT INTO roles(id,code) VALUES (1,'project-writer')`,
		`INSERT INTO role_permissions VALUES (1,'workload:write'), (1,'workload:read'), (1,'cluster:read')`,
	}
	for _, query := range statements {
		if _, err := pool.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	var id int64
	if err := pool.QueryRow(ctx, `INSERT INTO cluster_clusters(name,env,kubeconfig) VALUES ('approval-test','prod','test') RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO role_bindings VALUES (1,1,1,NULL,'project',$1)`, fmt.Sprintf("%d/apps", id)); err != nil {
		t.Fatal(err)
	}
	module := New()
	module.d = &app.Deps{DB: pool, RBAC: rbac.NewService(pool, nil)}
	cl, err := module.loadCluster(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	cs := fake.NewSimpleClientset()
	writes := 0
	cs.PrependReactor("get", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "scale" || action.GetNamespace() != "apps" {
			t.Fatalf("unexpected read: %+v", action)
		}
		return true, &autoscalingv1.Scale{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "apps", ResourceVersion: "1"}, Spec: autoscalingv1.ScaleSpec{Replicas: 1}}, nil
	})
	cs.PrependReactor("update", "deployments", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetSubresource() != "scale" || action.GetNamespace() != "apps" {
			t.Fatalf("unexpected write: %+v", action)
		}
		writes++
		return true, action.(k8stesting.UpdateAction).GetObject().DeepCopyObject(), nil
	})
	module.clients.m[id] = cacheEntry{key: cl.UpdatedAt.UTC().Format(time.RFC3339Nano), kc: &kubeClients{cs: cs}}
	var otherID int64
	if err := pool.QueryRow(ctx, `INSERT INTO cluster_clusters(name,env,kubeconfig) VALUES ('other-test','prod','test') RETURNING id`).Scan(&otherID); err != nil {
		t.Fatal(err)
	}
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		rbac.SetPrincipal(c, &rbac.Principal{UserID: 1, Permissions: []string{}, Roles: []string{}, EnvScope: []string{}})
		c.Next()
	})
	router.Use(module.d.RBAC.ScopeMiddleware())
	router.GET("/clusters/:id", rbac.RequirePerm(PermClusterRead), module.getCluster)
	for _, tc := range []struct {
		clusterID int64
		status    int
	}{{id, http.StatusOK}, {otherID, http.StatusForbidden}} {
		response := httptest.NewRecorder()
		router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/clusters/%d", tc.clusterID), nil))
		if response.Code != tc.status {
			t.Fatalf("cluster %d: got HTTP %d want %d", tc.clusterID, response.Code, tc.status)
		}
	}
	raw, err := json.Marshal(changePayload{ClusterID: id, Cluster: cl.Name, Action: "scale", Namespace: "apps", Kind: "deployments", Name: "web", Params: json.RawMessage(`{"replicas":1}`)})
	if err != nil {
		t.Fatal(err)
	}
	ticket := &approval.Ticket{ID: 1, Type: changeType, Env: "prod", ApplicantID: 1, ApplicantName: "test", Payload: raw}
	if _, err := module.onApproved(ctx, ticket); err != nil {
		t.Fatalf("retained grant should execute: %v", err)
	}
	if writes != 1 {
		t.Fatalf("expected one write, got %d", writes)
	}
	// Populate the regular cache first: approval must not rely on this cached scope.
	if _, err := module.d.RBAC.LoadScopeInput(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM role_bindings WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := module.onApproved(ctx, ticket); err == nil {
		t.Fatal("revoked grant accepted")
	}
	if writes != 1 {
		t.Fatal("revoked applicant reached write adapter")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO role_bindings VALUES (1,1,1,NULL,'project',$1)`, fmt.Sprintf("%d/apps", id)); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET status='disabled' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := module.onApproved(ctx, ticket); err == nil {
		t.Fatal("disabled applicant accepted")
	}
	if writes != 1 {
		t.Fatal("disabled applicant reached write adapter")
	}
}
