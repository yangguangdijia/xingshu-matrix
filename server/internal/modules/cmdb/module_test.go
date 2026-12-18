package cmdb

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/modules/hosts"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

func TestAgentIdentity(t *testing.T) {
	got := uniqueAgents([]agent{
		{ID: 7, Env: "prod", IP: "::ffff:10.0.0.2"},
		{ID: 5, Env: "prod", IP: "10.0.0.2"},
		{ID: 6, Env: "test", IP: "10.0.0.2"},
		{ID: 8, MachineID: "ABCD", CloudID: "vm-1", IP: "10.0.0.9"},
		{ID: 4, MachineID: "abcd", IP: "10.0.0.4"},
		{ID: 2, IP: "invalid"}, {ID: 1},
	})
	if len(got) != 5 || got[0].ID != 7 || got[0].MergeKey != "host:ip:prod/10.0.0.2" ||
		got[1].MergeKey != "host:ip:test/10.0.0.2" || got[2].MergeKey != "host:abcd" ||
		got[3].MergeKey == got[4].MergeKey {
		t.Fatalf("unexpected identities: %+v", got)
	}
}

func router(db store.DB, p *rbac.Principal) *gin.Engine {
	r := gin.New()
	if p != nil {
		r.Use(func(c *gin.Context) { rbac.SetPrincipal(c, p) })
	}
	m := New()
	m.Register(r.Group("/api/v1"), &app.Deps{})
	m.db = db
	return r
}

func request(t *testing.T, r *gin.Engine, method, path string, code int, version int64) []byte {
	t.Helper()
	req := httptest.NewRequest(method, "/api/v1/cmdb"+path, nil)
	if version != 0 {
		req.Header.Set("If-Match", strconv.FormatInt(version, 10))
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != code {
		t.Fatalf("%s %s: want %d, got %d: %s; errors: %v", method, path, code, w.Code, w.Body.String(), w.Header())
	}
	return w.Body.Bytes()
}

func TestScopeAndPermissions(t *testing.T) {
	request(t, router(nil, nil), "GET", "/resources", 401, 0)
	p := &rbac.Principal{Permissions: []string{"cmdb:read", "cmdb:source"}, EnvScope: []string{"test"}}
	r := router(nil, p)
	request(t, r, "GET", "/resources?env=prod", 403, 0)
	request(t, r, "GET", "/lookup?ip=10.0.0.1&env=prod", 403, 0)
	request(t, r, "GET", "/lookup", 400, 0)
	request(t, r, "GET", "/lookup?ip=invalid", 400, 0)
	request(t, r, "POST", "/discover", 403, 0)
	request(t, r, "POST", "/resources/"+uuid.NewString()+"/confirm", 403, 0)
}

// All DDL and fixtures live in a fresh schema within a rolled-back transaction.
func TestPostgresAgentLifecycle(t *testing.T) {
	dsn := os.Getenv("MATRIX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set MATRIX_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, err := store.Open(ctx, dsn, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	tx, err := db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	exec := func(query string) {
		t.Helper()
		if _, err := tx.Exec(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	schema := pgx.Identifier{"test_cmdb_" + uuid.NewString()}.Sanitize()
	exec("CREATE SCHEMA " + schema)
	exec("SET LOCAL search_path TO " + schema)
	migrate := func(m app.Module, name string) {
		t.Helper()
		sql, err := fs.ReadFile(m.Migrations(), name)
		if err != nil {
			t.Fatal(err)
		}
		exec(string(sql))
	}
	migrate(hosts.New(), "0001_init.up.sql")
	migrate(New(), "0001_agent_inventory.up.sql")
	migrate(New(), "0002_cmdb_relations.up.sql")
	exec(`INSERT INTO hosts_hosts(name,ip,env,registered_at,last_seen_at) VALUES
		('web-old','10.0.0.1','test',now(),now()-interval '1 hour'),
		('web','10.0.0.1','test',now(),now()),
		('db','10.0.0.2','test',now(),now()),
		('other','10.0.0.1','prod',now(),now()),
		('manual','10.0.0.4','test',NULL,NULL)`)
	p := &rbac.Principal{Username: "ops", Permissions: []string{"cmdb:*", "host:read"}, EnvScope: []string{"test"}}
	r := router(tx, p)
	scan := func() scanStats {
		t.Helper()
		var out struct{ Data scanStats }
		if err := json.Unmarshal(request(t, r, "POST", "/discover", 200, 0), &out); err != nil {
			t.Fatal(err)
		}
		return out.Data
	}
	if got := scan(); got.Scanned != 3 || got.Added != 2 || got.Duplicates != 1 {
		t.Fatalf("unexpected discovery: %+v", got)
	}
	list := func(path string, want int) []Resource {
		t.Helper()
		var out struct {
			Data struct {
				Items []Resource
				Total int
			}
		}
		if err := json.Unmarshal(request(t, r, "GET", path, 200, 0), &out); err != nil {
			t.Fatal(err)
		}
		if out.Data.Total != want || len(out.Data.Items) != want {
			t.Fatalf("%s: unexpected rows: %+v", path, out.Data)
		}
		return out.Data.Items
	}
	web := list("/lookup?ip=10.0.0.1", 1)[0]
	if web.Name != "web" || web.Status != "draft" || web.Version != 1 {
		t.Fatalf("unexpected web draft: %+v", web)
	}
	dbHost := list("/resources?q=db", 1)[0]
	confirm := "/resources/" + web.UID + "/confirm"
	ignore := "/resources/" + dbHost.UID + "/ignore"
	request(t, r, "POST", confirm, 409, 2)
	request(t, r, "POST", confirm, 200, 1)
	request(t, r, "POST", confirm, 409, 1)
	request(t, r, "POST", ignore, 200, 1)
	if got := scan(); got.Unchanged != 1 || got.Ignored != 1 || got.Added != 0 {
		t.Fatalf("rescan: %+v", got)
	}
	exec(`UPDATE cmdb_resources SET owner_team='platform',business_system='checkout' WHERE name='web'`)
	exec(`UPDATE hosts_hosts SET facts='{"mem_total":2048,"secret":"do-not-copy"}' WHERE name='web'`)
	if got := scan(); got.Updated != 1 || got.Ignored != 1 {
		t.Fatalf("changed rescan: %+v", got)
	}
	updated := list("/resources?status=confirmed", 1)[0]
	if updated.OwnerTeam != "platform" || updated.BusinessSystem != "checkout" || updated.UID != web.UID ||
		updated.DecidedBy != "ops" || updated.Version != 3 || updated.DecidedAt == nil {
		t.Fatalf("decision or ownership was overwritten: %+v", updated)
	}
	var attrs map[string]any
	if err := json.Unmarshal(updated.Attributes, &attrs); err != nil || attrs["mem_total"] != float64(2048) || attrs["secret"] != nil {
		t.Fatalf("unexpected attributes: %s", updated.Attributes)
	}
	p.EnvScope = nil
	if got := scan(); got.Added != 1 {
		t.Fatalf("all environs: %+v", got)
	}
	list("/lookup?ip=10.0.0.1", 2)
	prod := list("/resources?env=prod", 1)[0]
	p.EnvScope = []string{"test"}
	request(t, r, "POST", "/resources/"+prod.UID+"/confirm", 409, 1)
	list("/lookup?ip=10.0.0.1", 1)
	list("/resources?status=draft", 0)
	exec(`UPDATE cmdb_resources SET decided_at=now()-interval '31 days' WHERE status='ignored'`)
	scan()
	if item := list("/resources?status=draft", 1)[0]; item.UID != dbHost.UID || item.DecidedAt != nil {
		t.Fatalf("suppression should have expired: %+v", item)
	}
	// Only confirmed, accessible endpoints may form a manual relation.
	request(t, r, "POST", "/resources/"+dbHost.UID+"/confirm", 200, 0)
	create := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/api/v1/cmdb/relations", bytes.NewBufferString(fmt.Sprintf(`{"from":%q,"to":%q,"type":"depends_on"}`, web.UID, dbHost.UID)))
		req.Header.Set("Content-Type", "application/json")
		r.ServeHTTP(w, req)
		return w
	}
	w := create()
	if w.Code != 201 {
		t.Fatalf("create relation: %d %s", w.Code, w.Body.String())
	}
	var relationResult struct{ Data struct{ ID int64 } }
	if err := json.Unmarshal(w.Body.Bytes(), &relationResult); err != nil {
		t.Fatal(err)
	}
	exec("SAVEPOINT duplicate_relation")
	if w = create(); w.Code != 409 {
		t.Fatalf("duplicate relation: %d %s", w.Code, w.Body.String())
	}
	exec("ROLLBACK TO SAVEPOINT duplicate_relation")
	p.Permissions = []string{"cmdb:read"}
	if w = create(); w.Code != 403 {
		t.Fatalf("relation permission: %d", w.Code)
	}
	p.Permissions = []string{"cmdb:*", "host:read"}
	request(t, r, "GET", "/relations", 200, 0)
	request(t, r, "DELETE", fmt.Sprintf("/relations/%d", relationResult.Data.ID), 200, 0)
	request(t, r, "DELETE", fmt.Sprintf("/relations/%d", relationResult.Data.ID), 404, 0)
	p.EnvScope = []string{}
	list("/resources", 0)
	if got := scan(); got.Scanned != 0 {
		t.Fatalf("empty scope: %+v", got)
	}
	migrate(New(), "0002_cmdb_relations.down.sql")
	migrate(New(), "0001_agent_inventory.down.sql")
}
