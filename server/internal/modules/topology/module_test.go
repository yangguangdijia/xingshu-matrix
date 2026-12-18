package topology

import (
	"context"
	"encoding/json"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/modules/cmdb"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/modules/hosts"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
	"io/fs"
	"net/http/httptest"
	"os"
	"testing"
)

func TestGraphPostgres(t *testing.T) {
	dsn := os.Getenv("MATRIX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("requires PostgreSQL")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, dsn, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	conn, err := db.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	exec := func(q string) {
		t.Helper()
		if _, e := conn.Exec(ctx, q); e != nil {
			t.Fatal(e)
		}
	}
	schema := pgx.Identifier{"test_topo_" + uuid.NewString()}.Sanitize()
	exec("CREATE SCHEMA " + schema)
	defer conn.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	exec("SET search_path TO " + schema)
	hostMigration, err := fs.ReadFile(hosts.New().Migrations(), "0001_init.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(string(hostMigration))
	for _, file := range []string{"0001_agent_inventory.up.sql", "0002_cmdb_relations.up.sql"} {
		b, e := fs.ReadFile(cmdb.New().Migrations(), file)
		if e != nil {
			t.Fatal(e)
		}
		exec(string(b))
	}
	exec(`INSERT INTO cmdb_resources(name,ip,env,merge_key,ref_id,labels,attributes,status,business_system) VALUES ('a','','test','a',1,'{}','{}','confirmed','biz'),('b','','test','b',2,'{}','{}','confirmed',''),('c','','test','c',3,'{}','{}','confirmed',''),('draft','','test','d',4,'{}','{}','draft',''),('prod','','prod','p',5,'{}','{}','confirmed','')`)
	exec(`INSERT INTO cmdb_relations(from_id,to_id,type) SELECT a.id,b.id,'depends_on' FROM cmdb_resources a JOIN cmdb_resources b ON (a.name,b.name) IN (('a','b'),('b','c'),('c','a'),('a','draft'),('a','prod'))`)
	var center string
	if err := conn.QueryRow(ctx, `SELECT uid::text FROM cmdb_resources WHERE name='a'`).Scan(&center); err != nil {
		t.Fatal(err)
	}
	p := &rbac.Principal{Username: "ops", Permissions: []string{"cmdb:*", "host:read"}, EnvScope: []string{"test"}}
	r := gin.New()
	r.Use(func(c *gin.Context) { rbac.SetPrincipal(c, p) })
	m := New()
	m.Register(r.Group("/api/v1"), &app.Deps{})
	m.db = conn
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	cmdbPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer cmdbPool.Close()
	cm := cmdb.New()
	cm.Register(r.Group("/api/v1"), &app.Deps{DB: cmdbPool})
	exec(`INSERT INTO hosts_hosts(name,ip,env,registered_at,last_seen_at) VALUES ('discovered','10.0.0.77','test',now(),now())`)
	call := func(method, path string, code int) {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(method, "/api/v1"+path, nil))
		if w.Code != code {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
	}
	call("POST", "/cmdb/discover", 200)
	var discovered string
	if err := conn.QueryRow(ctx, `SELECT uid::text FROM cmdb_resources WHERE name='discovered'`).Scan(&discovered); err != nil {
		t.Fatal(err)
	}
	graphCount := func() int {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/topology/graph?center="+discovered, nil))
		var out struct{ Data struct{ Nodes []node } }
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
			t.Fatalf("graph: %d %s", w.Code, w.Body.String())
		}
		return len(out.Data.Nodes)
	}
	if graphCount() != 0 {
		t.Fatal("draft entered graph")
	}
	call("POST", "/cmdb/resources/"+discovered+"/confirm", 200)
	if graphCount() != 1 {
		t.Fatal("confirmed resource missing")
	}
	exec(`INSERT INTO cmdb_relations(from_id,to_id,type) SELECT a.id,b.id,'depends_on' FROM cmdb_resources a,cmdb_resources b WHERE a.name='discovered' AND b.name='a'`)
	if graphCount() != 4 {
		t.Fatal("confirmed relation traversal missing")
	}
	for _, tc := range []struct {
		view string
		want int
	}{{"business", 4}, {"resource", 4}, {"service", 0}} {
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/topology/graph?center="+discovered+"&view="+tc.view, nil))
		var out struct {
			Data struct {
				Nodes    []node
				Warnings []string
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 || len(out.Data.Nodes) != tc.want || len(out.Data.Warnings) == 0 {
			t.Fatalf("view %s: %s", tc.view, w.Body.String())
		}
	}
	exec(`DELETE FROM cmdb_relations WHERE from_id=(SELECT id FROM cmdb_resources WHERE name='discovered')`)
	check := func(query string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/topology/graph?center="+center+query, nil))
		if w.Code != 200 {
			t.Fatalf("%s: %d %s", query, w.Code, w.Body.String())
		}
		var v struct{ Data struct{ Nodes []node } }
		if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || len(v.Data.Nodes) != want {
			t.Fatalf("%s: %s %v", query, w.Body.String(), err)
		}
	}
	check("&direction=down&depth=1", 2)
	check("&direction=down&depth=2", 3)
	check("&direction=up&depth=1", 2)
	check("&rel=hosts", 1)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/topology/graph?center="+center+"&env=prod", nil))
	if w.Code != 403 {
		t.Fatalf("scope: %d", w.Code)
	}
	exec(`INSERT INTO cmdb_resources(name,ip,env,merge_key,ref_id,labels,attributes,status,business_system) SELECT 'bulk'||i,'','test','bulk'||i,100+i,'{}','{}','confirmed','bulk' FROM generate_series(1,2001) i`)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/topology/graph?biz=bulk", nil))
	var truncated struct {
		Data struct {
			Nodes     []node   `json:"nodes"`
			Truncated bool     `json:"truncated"`
			Warnings  []string `json:"warnings"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &truncated); err != nil || w.Code != 200 || !truncated.Data.Truncated || len(truncated.Data.Nodes) != 2000 || len(truncated.Data.Warnings) == 0 {
		t.Fatalf("truncation: status %d, nodes %d, truncated %v, err %v", w.Code, len(truncated.Data.Nodes), truncated.Data.Truncated, err)
	}
	for _, file := range []string{"0002_cmdb_relations.down.sql", "0001_agent_inventory.down.sql"} {
		b, e := fs.ReadFile(cmdb.New().Migrations(), file)
		if e != nil {
			t.Fatal(e)
		}
		exec(string(b))
	}
}
