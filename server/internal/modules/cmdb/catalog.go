package cmdb

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

func (m *Module) listTypes(c *gin.Context) {
	type resourceType struct {
		Code        string `json:"code"`
		Layer       string `json:"layer"`
		Persistable bool   `json:"persistable"`
	}
	rows, err := m.db.Query(c.Request.Context(), `SELECT code,layer,persistable FROM cmdb_types ORDER BY layer,code`)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[resourceType])
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, items)
}

type businessNode struct {
	ID       int64  `json:"id"`
	ParentID *int64 `json:"parent_id"`
	Env      string `json:"env"`
	Code     string `json:"code"`
	Name     string `json:"name"`
	Level    string `json:"level"`
	Depth    int16  `json:"depth"`
}

func requestEnvironments(c *gin.Context) ([]string, error) {
	p := rbac.PrincipalFrom(c)
	if p != nil && p.Scopes != nil && p.Scopes.Restricted {
		return nil, httpx.Forbidden("CMDB requires an environment-level grant")
	}
	return environments(p, c.Query("env"))
}

func explicitEnvironment(c *gin.Context) (string, error) {
	env := strings.TrimSpace(c.Query("env"))
	if env == "" || env == "*" || len(env) > 64 || strings.ContainsRune(env, 0) {
		return "", httpx.Validation("one concrete env is required")
	}
	envs, err := requestEnvironments(c)
	if err != nil {
		return "", err
	}
	return envs[0], nil
}

func (m *Module) listBusinessNodes(c *gin.Context) {
	envs, err := requestEnvironments(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	rows, err := m.db.Query(c.Request.Context(), `SELECT id,parent_id,env,code,name,level,depth FROM cmdb_business_systems WHERE `+inScope+` ORDER BY env,depth,code`, envs)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[businessNode])
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, items)
}

func (m *Module) resourceDetail(c *gin.Context) {
	uid, err := uuid.Parse(c.Param("uid"))
	if err != nil {
		httpx.Fail(c, httpx.Validation("invalid resource uid"))
		return
	}
	envs, err := requestEnvironments(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ctx := c.Request.Context()
	rows, err := m.db.Query(ctx, `SELECT `+columns+`,component_id,owner_user FROM cmdb_resources WHERE `+inScope+` AND uid=$2`, envs, uid)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	detail, err := pgx.CollectOneRow(rows, func(row pgx.CollectableRow) (resourceDetail, error) {
		var d resourceDetail
		if err := row.Scan(&d.UID, &d.Type, &d.Name, &d.IP, &d.Env, &d.MergeKey, &d.RefModule, &d.RefID, &d.Labels, &d.Attributes, &d.BusinessSystem, &d.OwnerTeam, &d.Criticality, &d.Status, &d.DecidedBy, &d.DecidedAt, &d.FirstSeenAt, &d.LastSeenAt, &d.UpdatedAt, &d.Version, &d.ComponentID, &d.OwnerUser); err != nil {
			return d, err
		}
		return d, nil
	})
	if store.IsNoRows(err) {
		httpx.Fail(c, httpx.ErrNotFound)
		return
	}
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	// The reference is opaque. Following it still requires the original module's authorization.
	detail.SyntheticSource = strings.HasPrefix(detail.MergeKey, "inventory:") || detail.RefModule == "k8s" || detail.RefModule == "prometheus"
	httpx.OK(c, detail)
}

type resourceDetail struct {
	Resource
	ComponentID     *int64 `json:"component_id"`
	OwnerUser       string `json:"owner_user"`
	SyntheticSource bool   `json:"synthetic_source"`
}

func (m *Module) createBusinessNode(c *gin.Context) {
	start := time.Now()
	env, err := explicitEnvironment(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	var in struct {
		ParentID *int64 `json:"parent_id"`
		Code     string `json:"code" binding:"required,alphanum,max=64"`
		Name     string `json:"name" binding:"required,max=128"`
		Level    string `json:"level" binding:"required,oneof=system subsystem component"`
	}
	if !httpx.Bind(c, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || strings.ContainsRune(in.Name, 0) || (in.Level == "system") != (in.ParentID == nil) {
		httpx.Fail(c, httpx.Validation("invalid name or parent"))
		return
	}
	var id int64
	ctx := c.Request.Context()
	err = store.InTx(ctx, m.db, func(tx pgx.Tx) error {
		if in.ParentID == nil {
			err = tx.QueryRow(ctx, `INSERT INTO cmdb_business_systems(env,code,name,level,depth) VALUES ($1,$2,$3,'system',0) RETURNING id`, env, in.Code, in.Name).Scan(&id)
		} else {
			err = tx.QueryRow(ctx, `INSERT INTO cmdb_business_systems(env,code,name,level,parent_id,depth)
			SELECT env,$2,$3,$4,id,depth+1 FROM cmdb_business_systems WHERE env=$1 AND id=$5 AND level<>'component' AND depth<CASE WHEN $4='subsystem' THEN 4 ELSE 5 END RETURNING id`, env, in.Code, in.Name, in.Level, *in.ParentID).Scan(&id)
		}
		if store.IsNoRows(err) {
			return httpx.Validation("parent unavailable or depth limit reached")
		}
		if store.IsUniqueViolation(err) {
			return httpx.Conflict("business code already exists in env")
		}
		if err != nil {
			return err
		}
		return inventoryAudit(c, tx, start, "cmdb_business_system", strconv.FormatInt(id, 10), "create", http.StatusCreated, gin.H{"env": env})
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	audit.Skip(c)
	httpx.Created(c, gin.H{"id": id})
}

func (m *Module) assignResource(c *gin.Context) {
	start := time.Now()
	env, err := explicitEnvironment(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	uid, err := uuid.Parse(c.Param("uid"))
	if err != nil {
		httpx.Fail(c, httpx.Validation("invalid resource uid"))
		return
	}
	var in struct {
		Version     int64   `json:"version" binding:"required,min=1"`
		ComponentID int64   `json:"component_id" binding:"required,min=1"`
		OwnerTeam   *string `json:"owner_team" binding:"omitempty,max=128"`
		OwnerUser   *string `json:"owner_user" binding:"omitempty,max=128"`
		Criticality *string `json:"criticality" binding:"omitempty,oneof=P0 P1 P2 P3"`
	}
	if !httpx.Bind(c, &in) {
		return
	}
	const assign = `WITH RECURSIVE ancestors AS (
		SELECT id,parent_id,code,level FROM cmdb_business_systems WHERE env=$1 AND id=$3 AND level='component'
		UNION ALL SELECT b.id,b.parent_id,b.code,b.level FROM cmdb_business_systems b JOIN ancestors a ON b.id=a.parent_id WHERE b.env=$1
	) UPDATE cmdb_resources SET component_id=$3,business_system=a.code,
		owner_team=coalesce($5,owner_team),owner_user=coalesce($6,owner_user),criticality=coalesce($7,criticality),
		version=version+1,updated_at=now() FROM ancestors a
		WHERE env=$1 AND uid=$2 AND version=$4 AND status='confirmed' AND a.level='system' RETURNING version`
	ctx := c.Request.Context()
	var version int64
	err = store.InTx(ctx, m.db, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, assign, env, uid, in.ComponentID, in.Version, in.OwnerTeam, in.OwnerUser, in.Criticality).Scan(&version)
		if store.IsNoRows(err) {
			return httpx.Conflict("resource or component unavailable or changed")
		}
		if err != nil {
			return err
		}
		return inventoryAudit(c, tx, start, "cmdb_resource", uid.String(), "assign", http.StatusOK, gin.H{"env": env, "component_id": in.ComponentID, "version": version})
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	audit.Skip(c)
	httpx.OK(c, gin.H{"version": version})
}

func inventoryAudit(c *gin.Context, tx pgx.Tx, start time.Time, resource, id, action string, status int, detail gin.H) error {
	audit.SetResource(c, resource, id)
	audit.SetAction(c, action)
	audit.SetDetail(c, detail)
	e := audit.FromGin(c, start)
	e.StatusCode = status
	_, err := audit.WriteChained(c.Request.Context(), tx, e)
	return err
}

func lockInventory(ctx context.Context, tx pgx.Tx, env string) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('cmdb:inventory:'||$1,0))`, env)
	return err
}
