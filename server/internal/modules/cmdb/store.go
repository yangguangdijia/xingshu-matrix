package cmdb

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

type Resource struct {
	UID            string          `json:"uid"`
	Type           string          `json:"type"`
	Name           string          `json:"name"`
	IP             string          `json:"ip"`
	Env            string          `json:"env"`
	MergeKey       string          `json:"merge_key"`
	RefModule      string          `json:"ref_module"`
	RefID          int64           `json:"ref_id"`
	Labels         json.RawMessage `json:"labels"`
	Attributes     json.RawMessage `json:"attributes"`
	BusinessSystem string          `json:"business_system"`
	OwnerTeam      string          `json:"owner_team"`
	Criticality    string          `json:"criticality"`
	Status         string          `json:"status"`
	DecidedBy      string          `json:"decided_by"`
	DecidedAt      *time.Time      `json:"decided_at"`
	FirstSeenAt    time.Time       `json:"first_seen_at"`
	LastSeenAt     time.Time       `json:"last_seen_at"`
	UpdatedAt      time.Time       `json:"updated_at"`
	Version        int64           `json:"version"`
}

const columns = `uid::text,type,name,ip,env,merge_key,ref_module,ref_id,labels,attributes,
	business_system,owner_team,criticality,status,decided_by,decided_at,
	first_seen_at,last_seen_at,updated_at,version`

// $1 is always the caller's allowed environments.
const inScope = `($1::text[] IS NULL OR env = ANY($1))`

func resources(ctx context.Context, db store.DB, page httpx.Page, envs []string, ip, status, q, typ string, since time.Time, biz, team, labelKey, labelValue string) ([]Resource, int64, error) {
	const where = ` FROM cmdb_resources WHERE ` + inScope + `
		AND ($2='' OR ip=$2) AND ($3='' OR status=$3)
		AND ($4='' OR name ILIKE '%'||$4||'%' OR ip ILIKE '%'||$4||'%')
		AND ($5='' OR type=$5) AND updated_at >= $6
		AND ($7='' OR business_system=$7) AND ($8='' OR owner_team=$8)
		AND ($9='' OR labels->>$9=$10)`
	args := []any{envs, ip, status, q, typ, since, biz, team, labelKey, labelValue}
	var total int64
	if err := db.QueryRow(ctx, `SELECT count(*)`+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := db.Query(ctx, `SELECT `+columns+where+` ORDER BY updated_at DESC,id DESC LIMIT $11 OFFSET $12`,
		append(args, page.Limit(), page.Offset())...)
	if err != nil {
		return nil, 0, err
	}
	items, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Resource])
	return items, total, err
}

func decideDraft(ctx context.Context, db store.DB, envs []string, uid string, version int64, status, username string) (Resource, error) {
	rows, err := db.Query(ctx, `UPDATE cmdb_resources SET status=$3,decided_by=$4,decided_at=now(),
		updated_at=now(),version=version+1 WHERE `+inScope+` AND uid=$2::uuid
		AND status='draft' AND ($5::bigint=0 OR version=$5) RETURNING `+columns, envs, uid, status, username, version)
	if err != nil {
		return Resource{}, err
	}
	item, err := pgx.CollectOneRow(rows, pgx.RowToStructByPos[Resource])
	if errors.Is(err, pgx.ErrNoRows) {
		// A stale version, a prior decision and an inaccessible UID must not
		// expose whether a resource exists outside the caller's scope.
		return Resource{}, httpx.Conflict("draft unavailable or changed; refresh and try again")
	}
	return item, err
}
