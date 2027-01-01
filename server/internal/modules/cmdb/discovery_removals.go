package cmdb

import (
	"net/http"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

func (m *Module) listDiscoveryRemovals(c *gin.Context) {
	env, err := explicitEnvironment(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	page := httpx.ParsePage(c)
	ctx := c.Request.Context()
	const where = ` FROM cmdb_discovery_removals p JOIN cmdb_resources r ON r.id=p.resource_id
	JOIN cmdb_discovery_streams s ON s.stream=p.stream WHERE r.env=$1 AND s.env=$1 AND p.status='pending'`
	var total int64
	if err := m.db.QueryRow(ctx, `SELECT count(*)`+where, env).Scan(&total); err != nil {
		httpx.Fail(c, err)
		return
	}
	rows, err := m.db.Query(ctx, `SELECT p.id::text,r.uid::text,r.name,r.type,s.cluster_id,s.namespace,p.base_version,p.created_at`+where+` ORDER BY p.created_at DESC,p.id LIMIT $2 OFFSET $3`, env, page.Limit(), page.Offset())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	type removal struct {
		ID        string    `json:"id"`
		UID       string    `json:"resource_uid"`
		Name      string    `json:"name"`
		Type      string    `json:"type"`
		ClusterID int64     `json:"cluster_id"`
		Namespace string    `json:"namespace"`
		Version   int64     `json:"base_version"`
		CreatedAt time.Time `json:"created_at"`
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[removal])
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPageResult(items, total, page))
}

func (m *Module) decideDiscoveryRemoval(c *gin.Context) {
	start := time.Now()
	env, err := explicitEnvironment(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	id, err := uuid.Parse(c.Param("id"))
	if err != nil || id == uuid.Nil {
		httpx.Fail(c, httpx.Validation("invalid removal id"))
		return
	}
	var in struct {
		Action string `json:"action" binding:"required,oneof=accept reject"`
	}
	if !httpx.Bind(c, &in) {
		return
	}
	ctx := c.Request.Context()
	status := "rejected"
	if in.Action == "accept" {
		status = "accepted"
	}
	err = store.InTx(ctx, m.db, func(tx pgx.Tx) error {
		if err := lockInventory(ctx, tx, env); err != nil {
			return err
		}
		var resourceID int64
		err := tx.QueryRow(ctx, `SELECT r.id FROM cmdb_discovery_removals p
		JOIN cmdb_resources r ON r.id=p.resource_id
		JOIN cmdb_discovery_streams s ON s.stream=p.stream
		JOIN cmdb_discovery_observations o ON o.stream=p.stream AND o.observation_key=p.observation_key
		WHERE p.id=$2::text::uuid AND p.status='pending' AND r.env=$1 AND s.env=$1
		AND r.ref_module='k8s' AND r.ref_id=s.cluster_id AND r.merge_key=o.merge_key
		AND r.status='confirmed' AND r.version=p.base_version AND o.misses=2 AND `+noLiveKubernetesObservation+` FOR UPDATE OF p,r`, env, id.String()).Scan(&resourceID)
		if store.IsNoRows(err) {
			return staleInventory()
		}
		if err != nil {
			return err
		}
		if in.Action == "accept" {
			if _, err := tx.Exec(ctx, `UPDATE cmdb_resources SET status='retired',version=version+1,updated_at=now() WHERE env=$1 AND id=$2`, env, resourceID); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE cmdb_discovery_removals SET status=$2,decided_at=now() WHERE id=$1::text::uuid`, id.String(), status); err != nil {
			return err
		}
		return inventoryAudit(c, tx, start, "cmdb_discovery_removal", id.String(), in.Action, http.StatusOK, gin.H{"env": env, "status": status})
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	audit.Skip(c)
	httpx.OK(c, gin.H{"status": status})
}
