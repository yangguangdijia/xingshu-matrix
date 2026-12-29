// Package cmdb maintains reviewed Matrix inventory and business ownership.
package cmdb

import (
	"embed"
	"io/fs"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

//go:embed migrations/*.sql
var migrations embed.FS

type Module struct {
	db        store.DB
	inventory InventorySource
	discovery SyntheticDiscoverySource
}

func New() *Module             { return &Module{} }
func (m *Module) Name() string { return "cmdb" }
func (m *Module) Migrations() fs.FS {
	f, _ := fs.Sub(migrations, "migrations")
	return f
}

func (m *Module) Permissions() []rbac.Permission {
	return []rbac.Permission{
		rbac.P("cmdb", "cmdb", "read", "查看和反查资源"),
		rbac.P("cmdb", "cmdb", "write", "维护资源关系"),
		rbac.P("cmdb", "cmdb", "source", "从已注册的 Agent 发现资源"),
		rbac.P("cmdb", "cmdb", "confirm", "确认资源草稿与导入差异"),
		rbac.P("cmdb", "cmdb", "biz", "维护业务系统与资源归属"),
	}
}

func (m *Module) Register(r *gin.RouterGroup, d *app.Deps) {
	m.db = d.DB
	g := r.Group("/cmdb")
	g.GET("/resources", rbac.RequirePerm("cmdb:read"), m.list)
	g.GET("/resources/:uid", rbac.RequirePerm("cmdb:read"), m.resourceDetail)
	g.GET("/types", rbac.RequirePerm("cmdb:read"), m.listTypes)
	g.GET("/business-systems", rbac.RequirePerm("cmdb:read"), m.listBusinessNodes)
	g.POST("/business-systems", rbac.RequirePerm("cmdb:biz"), m.createBusinessNode)
	g.PUT("/resources/:uid/business", rbac.RequirePerm("cmdb:biz"), m.assignResource)
	g.GET("/changes", rbac.RequirePerm("cmdb:read"), m.listInventoryChanges)
	g.POST("/changes/decide", rbac.RequirePerm("cmdb:confirm"), m.decideInventoryChanges)
	g.POST("/import", rbac.RequirePerm("cmdb:write"), m.importInventory)
	g.GET("/lookup", rbac.RequirePerm("cmdb:read"), m.lookup)
	g.GET("/relations", rbac.RequirePerm("cmdb:read"), m.listRelations)
	g.POST("/relations", rbac.RequirePerm("cmdb:write"), m.createRelation)
	g.DELETE("/relations/:id", rbac.RequirePerm("cmdb:write"), m.deleteRelation)
	g.POST("/discover", rbac.RequirePerm("cmdb:source", "host:read"), m.discover)
	if m.discovery != nil {
		g.POST("/discovery/:source/reconcile", rbac.RequirePerm("cmdb:source", "cmdb:write"), m.reconcileSynthetic)
		g.GET("/discovery/removals", rbac.RequirePerm("cmdb:read", "cluster:read", "namespace:read", "workload:read"), m.listDiscoveryRemovals)
		g.POST("/discovery/removals/:id/decide", rbac.RequirePerm("cmdb:confirm", "cluster:read", "namespace:read", "workload:read"), m.decideDiscoveryRemoval)
	}
	g.POST("/resources/:uid/confirm", rbac.RequirePerm("cmdb:confirm"), m.decide("confirmed"))
	g.POST("/resources/:uid/ignore", rbac.RequirePerm("cmdb:confirm"), m.decide("ignored"))
}

// The SQL scope predicate distinguishes a nil array (all) from an empty one
// (none), mirroring Principal.CanEnv. Narrow it before fetching or counting.
func environments(p *rbac.Principal, env string) ([]string, error) {
	if p == nil {
		return nil, httpx.Unauthorized("authentication required")
	}
	if env = strings.TrimSpace(env); env != "" {
		if !p.CanEnv(env) {
			return nil, httpx.Forbidden("environment not in your scope")
		}
		return []string{env}, nil
	}
	if slices.Contains(p.EnvScope, "*") {
		return nil, nil
	}
	return p.EnvScope, nil
}

func canonicalIP(raw string) string {
	addr, err := netip.ParseAddr(strings.TrimSpace(raw))
	if err != nil || addr.Zone() != "" {
		return ""
	}
	return addr.Unmap().String()
}

func (m *Module) discover(c *gin.Context) {
	envs, err := environments(rbac.PrincipalFrom(c), c.Query("env"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	audit.SetResource(c, "cmdb_source", "hosts")
	audit.SetAction(c, "discover")
	stats, err := scanAgents(c.Request.Context(), m.db, envs)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	audit.SetDetail(c, gin.H{"env": c.Query("env"), "stats": stats})
	httpx.OK(c, stats)
}

func (m *Module) lookup(c *gin.Context) {
	if c.Query("ip") == "" {
		httpx.Fail(c, httpx.Validation("ip is required"))
		return
	}
	m.list(c)
}

func (m *Module) list(c *gin.Context) {
	envs, err := requestEnvironments(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ip := canonicalIP(c.Query("ip"))
	if c.Query("ip") != "" && ip == "" {
		httpx.Fail(c, httpx.Validation("invalid IP address"))
		return
	}
	status := c.Query("status")
	switch status {
	case "", "draft", "confirmed", "ignored", "retired":
	default:
		httpx.Fail(c, httpx.Validation("invalid resource status"))
		return
	}
	since, err := httpx.QueryTime(c, "updated_since")
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	labelKey, labelValue, hasValue := strings.Cut(c.Query("label"), "=")
	if c.Query("label") != "" && (!hasValue || labelKey == "") {
		httpx.Fail(c, httpx.Validation("label must be key=value"))
		return
	}
	page := httpx.ParsePage(c)
	items, total, err := resources(c.Request.Context(), m.db, page, envs, ip, status,
		strings.TrimSpace(c.Query("q")), c.Query("type"), since, c.Query("biz"), c.Query("team"), labelKey, labelValue)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPageResult(items, total, page))
}

func (m *Module) decide(status string) gin.HandlerFunc {
	return func(c *gin.Context) {
		uid, err := uuid.Parse(c.Param("uid"))
		if err != nil {
			httpx.Fail(c, httpx.Validation("invalid resource uid"))
			return
		}
		var version int64
		if header := c.GetHeader("If-Match"); header != "" {
			version, err = strconv.ParseInt(strings.Trim(header, `"`), 10, 64)
			if err != nil || version <= 0 {
				httpx.Fail(c, httpx.Validation("invalid resource version"))
				return
			}
		}
		p := rbac.PrincipalFrom(c)
		envs, err := environments(p, c.Query("env"))
		if err != nil {
			httpx.Fail(c, err)
			return
		}
		audit.SetResource(c, "cmdb_resource", uid.String())
		audit.SetAction(c, map[string]string{"confirmed": "confirm", "ignored": "ignore"}[status])
		item, err := decideDraft(c.Request.Context(), m.db, envs, uid.String(), version, status, p.Username)
		if err != nil {
			httpx.Fail(c, err)
			return
		}
		audit.SetDetail(c, gin.H{"env": item.Env, "from": "draft", "to": status, "version": item.Version})
		httpx.OK(c, item)
	}
}
