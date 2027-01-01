package cmdb

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

type inventoryChange struct {
	ID          string          `json:"id"`
	Env         string          `json:"env"`
	Source      string          `json:"source"`
	RefID       int64           `json:"ref_id"`
	Kind        string          `json:"kind"`
	Before      json.RawMessage `json:"before"`
	After       json.RawMessage `json:"after"`
	BaseVersion int64           `json:"base_version"`
	Status      string          `json:"status"`
	CreatedAt   time.Time       `json:"created_at"`
	DecidedBy   string          `json:"decided_by"`
	DecidedAt   *time.Time      `json:"decided_at"`
	Comment     string          `json:"comment"`
}

const changeColumns = `id::text,env,source,ref_id,kind,before_facts,after_facts,base_version,status,created_at,decided_by,decided_at,comment`

func (m *Module) listInventoryChanges(c *gin.Context) {
	envs, err := requestEnvironments(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	status := c.DefaultQuery("status", "pending")
	switch status {
	case "pending", "accepted", "rejected", "superseded":
	default:
		httpx.Fail(c, httpx.Validation("invalid change status"))
		return
	}
	page := httpx.ParsePage(c)
	const where = ` FROM cmdb_changes WHERE ` + inScope + ` AND source=ANY($2::text[]) AND ($3='' OR source=$3)
		AND status=$4 AND ($5='' OR coalesce(after_facts,before_facts)->>'type'=$5)`
	ctx := c.Request.Context()
	args := []any{envs, allowedInventorySources(rbac.PrincipalFrom(c)), c.Query("source"), status, c.Query("type")}
	var total int64
	if err := m.db.QueryRow(ctx, `SELECT count(*)`+where, args...).Scan(&total); err != nil {
		httpx.Fail(c, err)
		return
	}
	rows, err := m.db.Query(ctx, `SELECT `+changeColumns+where+` ORDER BY created_at DESC,id LIMIT $6 OFFSET $7`, append(args, page.Limit(), page.Offset())...)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[inventoryChange])
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPageResult(items, total, page))
}

func (m *Module) decideInventoryChanges(c *gin.Context) {
	start := time.Now()
	env, err := explicitEnvironment(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	var in struct {
		IDs     []string `json:"ids" binding:"required,min=1,max=100"`
		Action  string   `json:"action" binding:"required,oneof=accept reject"`
		Comment string   `json:"comment" binding:"max=512"`
	}
	if !httpx.Bind(c, &in) {
		return
	}
	in.Comment = strings.TrimSpace(in.Comment)
	if strings.ContainsRune(in.Comment, 0) {
		httpx.Fail(c, httpx.Validation("invalid decision comment"))
		return
	}
	ids := make([]pgtype.UUID, 0, len(in.IDs))
	seen := make(map[uuid.UUID]bool, len(in.IDs))
	for _, raw := range in.IDs {
		id, err := uuid.Parse(raw)
		if err != nil || id == uuid.Nil || seen[id] {
			httpx.Fail(c, httpx.Validation("invalid or duplicate change id"))
			return
		}
		seen[id] = true
		ids = append(ids, pgtype.UUID{Bytes: id, Valid: true})
	}
	p := rbac.PrincipalFrom(c)
	status := "rejected"
	if in.Action == "accept" {
		status = "accepted"
	}
	ctx := c.Request.Context()
	err = store.InTx(ctx, m.db, func(tx pgx.Tx) error {
		if err := lockInventory(ctx, tx, env); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `SELECT `+changeColumns+` FROM cmdb_changes WHERE env=$1 AND source=ANY($2::text[]) AND id=ANY($3::uuid[]) AND status='pending' ORDER BY id FOR UPDATE`, env, allowedInventorySources(p), ids)
		if err != nil {
			return err
		}
		changes, err := pgx.CollectRows(rows, pgx.RowToStructByPos[inventoryChange])
		if err != nil {
			return err
		}
		if len(changes) != len(ids) {
			return staleInventory()
		}
		for _, ch := range changes {
			if in.Action == "accept" {
				if err := applyInventoryChange(ctx, tx, ch, p.Username); err != nil {
					return err
				}
			} else if err := checkInventoryVersion(ctx, tx, ch); err != nil {
				return err
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE cmdb_changes SET status=$3,decided_by=$4,decided_at=now(),comment=$5 WHERE env=$1 AND id=ANY($2::uuid[])`, env, ids, status, p.Username, in.Comment); err != nil {
			return err
		}
		return inventoryAudit(c, tx, start, "cmdb_change", "", in.Action, http.StatusOK, gin.H{"env": env, "ids": ids, "status": status})
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	audit.Skip(c)
	httpx.OK(c, gin.H{"status": status, "count": len(ids)})
}

func staleInventory() error {
	return httpx.Conflict("change unavailable or resource version changed; refresh the snapshot")
}

func checkInventoryVersion(ctx context.Context, tx pgx.Tx, ch inventoryChange) error {
	var version int64
	err := tx.QueryRow(ctx, `SELECT version FROM cmdb_resources WHERE env=$1 AND merge_key=$2 FOR UPDATE`, ch.Env, inventoryKey(ch)).Scan(&version)
	if store.IsNoRows(err) && ch.BaseVersion == 0 {
		return nil
	}
	if store.IsNoRows(err) || (err == nil && version != ch.BaseVersion) {
		return staleInventory()
	}
	return err
}

func inventoryKey(ch inventoryChange) string {
	return "inventory:" + ch.Source + ":" + strconv.FormatInt(ch.RefID, 10)
}

func applyInventoryChange(ctx context.Context, tx pgx.Tx, ch inventoryChange, username string) error {
	key := inventoryKey(ch)
	if ch.Kind == "added" && ch.BaseVersion == 0 {
		tag, err := tx.Exec(ctx, `INSERT INTO cmdb_resources(env,merge_key,ref_module,ref_id,type,name,ip,labels,attributes,status,decided_by,decided_at)
			VALUES ($1,$2,$3,$4,$5::jsonb->>'type',$5::jsonb->>'name','','{}','{}','confirmed',$6,now()) ON CONFLICT(env,merge_key) DO NOTHING`, ch.Env, key, ch.Source, ch.RefID, ch.After, username)
		if err == nil && tag.RowsAffected() != 1 {
			return staleInventory()
		}
		return err
	}
	// Changing source facts never touches business assignment, ownership, or
	// criticality. Status changes are explicit human add/remove decisions only.
	tag, err := tx.Exec(ctx, `UPDATE cmdb_resources SET
		name=coalesce($6::jsonb->>'name',name),type=coalesce($6::jsonb->>'type',type),
		status=CASE $7 WHEN 'removed' THEN 'retired' WHEN 'added' THEN 'confirmed' ELSE status END,
		decided_by=$8,decided_at=now(),last_seen_at=CASE WHEN $7='removed' THEN last_seen_at ELSE now() END,
		updated_at=now(),version=version+1
		WHERE env=$1 AND merge_key=$2 AND ref_module=$3 AND ref_id=$4 AND version=$5
		AND status=CASE WHEN $7='added' THEN 'retired' ELSE 'confirmed' END`, ch.Env, key, ch.Source, ch.RefID, ch.BaseVersion, ch.After, ch.Kind, username)
	if err == nil && tag.RowsAffected() != 1 {
		return staleInventory()
	}
	return err
}
