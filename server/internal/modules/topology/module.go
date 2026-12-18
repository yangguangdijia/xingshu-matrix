package topology

import (
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
	"io/fs"
	"slices"
	"strconv"
	"strings"
)

const maxNodes = 2000

type Module struct{ db store.DB }

func New() *Module                             { return &Module{} }
func (*Module) Name() string                   { return "topology" }
func (*Module) Migrations() fs.FS              { return nil }
func (*Module) Permissions() []rbac.Permission { return nil }
func (m *Module) Register(r *gin.RouterGroup, d *app.Deps) {
	m.db = d.DB
	r.GET("/topology/graph", rbac.RequirePerm("cmdb:read"), m.graph)
}

type node struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Name   string `json:"name"`
	Env    string `json:"env"`
	Status string `json:"status"`
	Group  string `json:"group"`
}
type edge struct {
	From       string  `json:"from"`
	To         string  `json:"to"`
	Type       string  `json:"type"`
	Inferred   bool    `json:"inferred"`
	Confidence float64 `json:"confidence"`
}

func split(s string) []string {
	if strings.TrimSpace(s) == "" {
		return []string{}
	}
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}
func (m *Module) graph(c *gin.Context) {
	p := rbac.PrincipalFrom(c)
	env := strings.TrimSpace(c.Query("env"))
	if env != "" && !p.CanEnv(env) {
		httpx.Fail(c, httpx.Forbidden("environment not in your scope"))
		return
	}
	envs := p.EnvScope
	if slices.Contains(envs, "*") {
		envs = nil
	}
	if env != "" {
		envs = []string{env}
	}
	center := strings.TrimSpace(c.Query("center"))
	biz := strings.TrimSpace(c.Query("biz"))
	if (center == "") == (biz == "") {
		httpx.Fail(c, httpx.Validation("provide exactly one of center or biz"))
		return
	}
	if center != "" {
		if _, err := uuid.Parse(center); err != nil {
			httpx.Fail(c, httpx.Validation("invalid center"))
			return
		}
	}
	depth := 2
	if s := c.Query("depth"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > 3 {
			httpx.Fail(c, httpx.Validation("depth must be 1..3"))
			return
		}
		depth = n
	}
	direction := c.DefaultQuery("direction", "both")
	if direction != "up" && direction != "down" && direction != "both" {
		httpx.Fail(c, httpx.Validation("invalid direction"))
		return
	}
	view := c.DefaultQuery("view", "business")
	if view != "business" && view != "resource" && view != "service" {
		httpx.Fail(c, httpx.Validation("invalid view"))
		return
	}
	rel, types := split(c.Query("rel")), split(c.Query("types"))
	viewTypes := map[string][]string{
		"resource": {"idc", "region", "zone", "vpc", "subnet", "host", "vcenter", "load_balancer", "cluster", "node", "namespace", "workload", "pod", "service", "ingress", "database", "middleware", "object_bucket"},
		"service":  {"app_service", "service", "workload", "database", "middleware"},
	}
	if allowed, ok := viewTypes[view]; ok {
		if len(types) == 0 {
			types = allowed
		} else {
			filtered := []string{}
			for _, typ := range types {
				if slices.Contains(allowed, typ) {
					filtered = append(filtered, typ)
				}
			}
			if len(filtered) == 0 {
				filtered = []string{"__no_matching_type__"}
			}
			types = filtered
		}
	}
	ctx := c.Request.Context()
	tx, err := m.db.Begin(ctx)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, `SET TRANSACTION ISOLATION LEVEL REPEATABLE READ READ ONLY`); err != nil {
		httpx.Fail(c, err)
		return
	}
	rows, err := tx.Query(ctx, graphSQL, envs, center, biz, depth, direction, rel, types, maxNodes+1)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	nodes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[node])
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	truncated := len(nodes) > maxNodes
	if truncated {
		nodes = nodes[:maxNodes]
	}
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	rows, err = tx.Query(ctx, `SELECT a.uid::text,b.uid::text,r.type,r.inferred,r.confidence FROM cmdb_relations r JOIN cmdb_resources a ON a.id=r.from_id JOIN cmdb_resources b ON b.id=r.to_id WHERE a.uid::text=ANY($1) AND b.uid::text=ANY($1) AND a.status='confirmed' AND b.status='confirmed' AND ($3::text[] IS NULL OR (a.env=ANY($3) AND b.env=ANY($3))) AND (cardinality($2::text[])=0 OR r.type=ANY($2)) ORDER BY r.id`, ids, rel, envs)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	edges, err := pgx.CollectRows(rows, pgx.RowToStructByPos[edge])
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if nodes == nil {
		nodes = []node{}
	}
	if edges == nil {
		edges = []edge{}
	}
	warnings := []string{"view " + view + " uses confirmed CMDB resources and relations only; live overlays are not available"}
	if err := tx.Commit(ctx); err != nil {
		httpx.Fail(c, err)
		return
	}
	if truncated {
		warnings = append(warnings, "graph limited to 2000 nodes")
	}
	httpx.OK(c, gin.H{"nodes": nodes, "edges": edges, "truncated": truncated, "warnings": warnings})
}

const graphSQL = `WITH RECURSIVE eligible AS MATERIALIZED (SELECT id,uid,type,name,env,status,business_system,criticality FROM cmdb_resources WHERE status='confirmed' AND ($1::text[] IS NULL OR env=ANY($1)) AND (cardinality($7::text[])=0 OR type=ANY($7))), walk(id,depth) AS (SELECT id,0 FROM eligible WHERE ($2<>'' AND uid::text=$2) OR ($3<>'' AND business_system=$3) UNION SELECT n.id,w.depth+1 FROM walk w JOIN cmdb_relations r ON (($5 IN ('down','both') AND r.from_id=w.id) OR ($5 IN ('up','both') AND r.to_id=w.id)) JOIN eligible n ON n.id=CASE WHEN r.from_id=w.id THEN r.to_id ELSE r.from_id END WHERE w.depth<$4 AND (cardinality($6::text[])=0 OR r.type=ANY($6))) SELECT e.uid::text,e.type,e.name,e.env,e.status,e.business_system FROM eligible e JOIN (SELECT DISTINCT id FROM walk) w ON w.id=e.id ORDER BY CASE e.criticality WHEN 'P0' THEN 0 WHEN 'P1' THEN 1 WHEN 'P2' THEN 2 WHEN 'P3' THEN 3 ELSE 4 END,e.id LIMIT $8`
