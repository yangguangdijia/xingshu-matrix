package cmdb

import (
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
	"strconv"
	"strings"
)

type relation struct {
	ID         int64   `json:"id"`
	From       string  `json:"from"`
	To         string  `json:"to"`
	Type       string  `json:"type"`
	Source     string  `json:"source_id"`
	Inferred   bool    `json:"inferred"`
	Confidence float64 `json:"confidence"`
}

const relationColumns = `r.id, a.uid::text, b.uid::text, r.type, r.source_id, r.inferred, r.confidence`
const scopedRelations = ` FROM cmdb_relations r JOIN cmdb_resources a ON a.id=r.from_id JOIN cmdb_resources b ON b.id=r.to_id WHERE a.status='confirmed' AND b.status='confirmed' AND ($1::text[] IS NULL OR (a.env=ANY($1) AND b.env=ANY($1)))`

func (m *Module) listRelations(c *gin.Context) {
	envs, err := environments(rbac.PrincipalFrom(c), c.Query("env"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	page := httpx.ParsePage(c)
	var total int64
	if err = m.db.QueryRow(c.Request.Context(), `SELECT count(*)`+scopedRelations, envs).Scan(&total); err != nil {
		httpx.Fail(c, err)
		return
	}
	rows, err := m.db.Query(c.Request.Context(), `SELECT `+relationColumns+scopedRelations+` ORDER BY r.id LIMIT $2 OFFSET $3`, envs, page.Limit(), page.Offset())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[relation])
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	httpx.OK(c, httpx.NewPageResult(items, total, page))
}
func (m *Module) createRelation(c *gin.Context) {
	var in struct {
		From string `json:"from"`
		To   string `json:"to"`
		Type string `json:"type"`
	}
	if !httpx.Bind(c, &in) {
		return
	}
	in.Type = strings.TrimSpace(in.Type)
	valid := map[string]bool{"runs_in": true, "hosts": true, "depends_on": true, "exposes": true, "monitors": true, "deploys": true, "connects_to": true, "belongs_to": true, "backup_of": true}
	a, ea := uuid.Parse(in.From)
	b, eb := uuid.Parse(in.To)
	if ea != nil || eb != nil || a == b || !valid[in.Type] {
		httpx.Fail(c, httpx.Validation("invalid relation"))
		return
	}
	envs, err := environments(rbac.PrincipalFrom(c), c.Query("env"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	var id int64
	err = m.db.QueryRow(c.Request.Context(), `INSERT INTO cmdb_relations(from_id,to_id,type) SELECT a.id,b.id,$4 FROM cmdb_resources a,cmdb_resources b WHERE a.uid=$2 AND b.uid=$3 AND a.status='confirmed' AND b.status='confirmed' AND ($1::text[] IS NULL OR (a.env=ANY($1) AND b.env=ANY($1))) RETURNING id`, envs, a, b, in.Type).Scan(&id)
	if err != nil {
		if pgx.ErrNoRows == err {
			httpx.Fail(c, httpx.NotFound("resources unavailable"))
		} else if store.IsUniqueViolation(err) {
			httpx.Fail(c, httpx.Conflict("relation already exists"))
		} else {
			httpx.Fail(c, err)
		}
		return
	}
	audit.SetResource(c, "cmdb_relation", strconv.FormatInt(id, 10))
	audit.SetAction(c, "create")
	audit.SetDetail(c, gin.H{"from": a.String(), "to": b.String(), "type": in.Type})
	httpx.Created(c, gin.H{"id": id})
}
func (m *Module) deleteRelation(c *gin.Context) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id <= 0 {
		httpx.Fail(c, httpx.Validation("invalid relation id"))
		return
	}
	envs, err := environments(rbac.PrincipalFrom(c), c.Query("env"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	tag, err := m.db.Exec(c.Request.Context(), `DELETE FROM cmdb_relations r USING cmdb_resources a,cmdb_resources b WHERE r.id=$2 AND r.source_id='' AND a.id=r.from_id AND b.id=r.to_id AND a.status='confirmed' AND b.status='confirmed' AND ($1::text[] IS NULL OR (a.env=ANY($1) AND b.env=ANY($1)))`, envs, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if tag.RowsAffected() == 0 {
		httpx.Fail(c, httpx.NotFound("relation unavailable"))
		return
	}
	audit.SetResource(c, "cmdb_relation", strconv.FormatInt(id, 10))
	audit.SetAction(c, "delete")
	httpx.OK(c, gin.H{"deleted": true})
}
