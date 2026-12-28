package cmdb

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

// InventorySource provides only synthetic, complete snapshots of an authorized
// source and environment. The default module has no source and never scans.
type InventorySource interface {
	Snapshot(ctx context.Context, source, env string) (InventorySnapshot, error)
}

type InventorySnapshot struct {
	Generation int64
	Items      []InventoryItem
}

type InventoryItem struct {
	RefID int64  `json:"ref_id"`
	Name  string `json:"name"`
	Type  string `json:"type"`
}

// NewWithInventorySource is explicit fixture wiring. Server registration uses New.
func NewWithInventorySource(source InventorySource) *Module { return &Module{inventory: source} }

func inventoryPermission(source string) string {
	switch source {
	case "cluster":
		return "cluster:read"
	case "bastion":
		return "bastion:read"
	case "middleware":
		return "middleware:read"
	default:
		return ""
	}
}

func allowedInventorySources(p *rbac.Principal) []string {
	sources := []string{}
	for _, s := range []string{"cluster", "bastion", "middleware"} {
		if p.Can(inventoryPermission(s)) {
			sources = append(sources, s)
		}
	}
	return sources
}

func validInventoryType(source, typ string) bool {
	switch source {
	case "cluster":
		return typ == "cluster"
	case "bastion":
		return typ == "host" || typ == "database"
	case "middleware":
		return typ == "middleware" || typ == "database"
	default:
		return false
	}
}

func (m *Module) importInventory(c *gin.Context) {
	start := time.Now()
	env, err := explicitEnvironment(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	source := c.Query("source")
	perm := inventoryPermission(source)
	if perm == "" {
		httpx.Fail(c, httpx.Validation("unsupported inventory source"))
		return
	}
	if !rbac.PrincipalFrom(c).Can(perm) {
		httpx.Fail(c, httpx.Forbidden("source permission required"))
		return
	}
	if m.inventory == nil {
		httpx.Fail(c, httpx.NewError(http.StatusServiceUnavailable, httpx.CodeUnavailable, "synthetic import source is not configured"))
		return
	}
	ctx := c.Request.Context()
	snapshot, err := m.inventory.Snapshot(ctx, source, env)
	if err != nil {
		httpx.Fail(c, httpx.NewError(http.StatusServiceUnavailable, httpx.CodeUnavailable, "synthetic snapshot unavailable"))
		return
	}
	if snapshot.Generation < 1 || len(snapshot.Items) > 2000 {
		httpx.Fail(c, httpx.Validation("invalid snapshot generation or item count"))
		return
	}
	items := make([]InventoryItem, 0, len(snapshot.Items))
	seen := make(map[int64]bool, len(snapshot.Items))
	for _, item := range snapshot.Items {
		item.Name = strings.TrimSpace(item.Name)
		if item.RefID < 1 || seen[item.RefID] || item.Name == "" || len(item.Name) > 128 || strings.ContainsRune(item.Name, 0) || !validInventoryType(source, item.Type) {
			httpx.Fail(c, httpx.Validation("invalid or duplicate snapshot item"))
			return
		}
		seen[item.RefID] = true
		items = append(items, item)
	}
	data, err := json.Marshal(items)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	var staged int64
	err = store.InTx(ctx, m.db, func(tx pgx.Tx) error {
		if err := lockInventory(ctx, tx, env); err != nil {
			return err
		}
		var generation int64
		err := tx.QueryRow(ctx, `INSERT INTO cmdb_inventory_generations(env,source,generation) VALUES ($1,$2,$3)
			ON CONFLICT(env,source) DO UPDATE SET generation=excluded.generation
			WHERE cmdb_inventory_generations.generation<excluded.generation RETURNING generation`, env, source, snapshot.Generation).Scan(&generation)
		if store.IsNoRows(err) {
			return httpx.Conflict("snapshot generation already applied or stale")
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO cmdb_inventory_items(env,source,ref_id) SELECT $1,$2,ref_id FROM jsonb_to_recordset($3::jsonb) AS i(ref_id bigint)
			ON CONFLICT(env,source,ref_id) DO NOTHING`, env, source, data); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE cmdb_inventory_items SET misses=CASE WHEN ref_id IN (SELECT ref_id FROM jsonb_to_recordset($3::jsonb) AS i(ref_id bigint))
			THEN 0 ELSE least(misses+1,2) END WHERE env=$1 AND source=$2`, env, source, data); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, inventoryDelta+supersedeInventory, env, source, data); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, inventoryDelta+stageInventory, env, source, data).Scan(&staged); err != nil {
			return err
		}
		return inventoryAudit(c, tx, start, "cmdb_inventory", source, "import", http.StatusOK, gin.H{"env": env, "generation": generation, "staged": staged})
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	audit.Skip(c)
	httpx.OK(c, gin.H{"generation": snapshot.Generation, "staged": staged})
}

// Source facts exclude all governance fields. The isolated key space keeps
// imported rows separate from Agent identity and suppression logic.
const inventoryDelta = `WITH incoming AS (
	SELECT ref_id,jsonb_build_object('name',name,'type',type) AS facts
	FROM jsonb_to_recordset($3::jsonb) AS i(ref_id bigint,name text,type text)
), current_facts AS (
	SELECT i.ref_id,s.facts AS after_facts,
		CASE WHEN r.status='confirmed' THEN jsonb_build_object('name',r.name,'type',r.type) END AS before_facts,
		coalesce(r.version,0) AS base_version
	FROM cmdb_inventory_items i LEFT JOIN incoming s USING(ref_id)
	LEFT JOIN cmdb_resources r ON r.env=i.env AND r.merge_key='inventory:'||i.source||':'||i.ref_id AND r.ref_module=i.source AND r.ref_id=i.ref_id
	WHERE i.env=$1 AND i.source=$2 AND (s.ref_id IS NOT NULL OR i.misses>0)
), delta AS (
	SELECT *, CASE WHEN before_facts IS NULL AND after_facts IS NOT NULL THEN 'added'
		WHEN after_facts IS NULL AND before_facts IS NOT NULL THEN 'removed'
		WHEN before_facts IS DISTINCT FROM after_facts THEN 'modified' END AS kind
	FROM current_facts
)`

const supersedeInventory = ` UPDATE cmdb_changes c SET status='superseded' FROM delta d
	WHERE c.env=$1 AND c.source=$2 AND c.ref_id=d.ref_id AND c.status='pending'
		AND NOT (c.kind IS NOT DISTINCT FROM d.kind AND c.after_facts IS NOT DISTINCT FROM d.after_facts AND c.base_version=d.base_version)`

const stageInventory = `, staged AS (
	INSERT INTO cmdb_changes(env,source,ref_id,kind,before_facts,after_facts,base_version)
	SELECT $1,$2,d.ref_id,d.kind,d.before_facts,d.after_facts,d.base_version FROM delta d
	JOIN cmdb_inventory_items i ON i.env=$1 AND i.source=$2 AND i.ref_id=d.ref_id
	WHERE d.kind IS NOT NULL AND (d.kind<>'removed' OR i.misses=2)
		AND NOT EXISTS (SELECT 1 FROM cmdb_changes c WHERE c.env=$1 AND c.source=$2 AND c.ref_id=d.ref_id AND
			(c.status='pending' OR (c.status='rejected' AND c.kind=d.kind AND c.before_facts IS NOT DISTINCT FROM d.before_facts
			 AND c.after_facts IS NOT DISTINCT FROM d.after_facts AND c.decided_at>now()-interval '30 days')))
	RETURNING id
) SELECT count(*) FROM staged`
