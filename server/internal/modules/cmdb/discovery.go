package cmdb

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

type scanStats struct {
	Scanned    int `json:"scanned"`
	Added      int `json:"added"`
	Updated    int `json:"updated"`
	Unchanged  int `json:"unchanged"`
	Ignored    int `json:"ignored"`
	Duplicates int `json:"duplicates"`
}

type agent struct {
	ID          int64           `json:"ref_id"`
	Name        string          `json:"name"`
	IP          string          `json:"ip"`
	Env         string          `json:"env"`
	Labels      json.RawMessage `json:"labels"`
	Attributes  json.RawMessage `json:"attributes"`
	MachineID   string          `json:"-"`
	CloudID     string          `json:"-"`
	ProductUUID string          `json:"-"`
	MergeKey    string          `json:"merge_key"`
}

func (a agent) key() string {
	if id := strings.TrimSpace(a.MachineID); id != "" {
		return "host:" + strings.ToLower(id)
	}
	if id := strings.TrimSpace(a.CloudID); id != "" {
		return "host:cloud:" + id
	}
	if id := strings.TrimSpace(a.ProductUUID); id != "" {
		return "host:uuid:" + strings.ToLower(id)
	}
	if a.IP != "" {
		return "host:ip:" + a.Env + "/" + a.IP
	}
	// Never merge two agents just because both lack a usable primary IP.
	return "host:agent:" + strconv.FormatInt(a.ID, 10)
}

// Agents arrive by newest heartbeat first. Environment is also part of the
// uniqueness boundary even when two cloned VMs share a machine identifier.
func uniqueAgents(agents []agent) []agent {
	type identity struct{ env, key string }
	seen := make(map[identity]bool)
	out := make([]agent, 0, len(agents))
	for _, a := range agents {
		a.IP = canonicalIP(a.IP)
		a.MergeKey = a.key()
		k := identity{a.Env, a.MergeKey}
		if !seen[k] {
			seen[k] = true
			out = append(out, a)
		}
	}
	return out
}

// Read an explicit allowlist of host facts. Neither the enrollment secret nor
// arbitrary extra fields supplied in an agent heartbeat enter the inventory.
const registeredAgents = `SELECT id,name,ip,env,labels,jsonb_strip_nulls(jsonb_build_object(
	'agent_version',agent_version,'hostname',facts->'hostname','os',facts->'os',
	'platform',facts->'platform','platform_version',facts->'platform_version',
	'arch',facts->'arch','kernel',facts->'kernel','cpu_cores',facts->'cpu_cores',
	'mem_total',facts->'mem_total')),
	coalesce(facts->>'machine_id',''),coalesce(facts->>'cloud_instance_id',''),
	coalesce(facts->>'product_uuid',''),'' AS merge_key
	FROM hosts_hosts WHERE registered_at IS NOT NULL AND ` + inScope + `
	ORDER BY last_seen_at DESC NULLS LAST,id DESC`

func scanAgents(ctx context.Context, db store.DB, envs []string) (scanStats, error) {
	var stats scanStats
	err := store.InTx(ctx, db, func(tx pgx.Tx) error {
		// Multiple replicas may receive a scan request at the same time.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('cmdb:hosts'))`); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, registeredAgents, envs)
		if err != nil {
			return err
		}
		agents, err := pgx.CollectRows(rows, pgx.RowToStructByPos[agent])
		if err != nil {
			return err
		}
		unique := uniqueAgents(agents)
		stats.Scanned = len(agents)
		stats.Duplicates = len(agents) - len(unique)
		if len(unique) == 0 {
			return nil
		}
		return tx.QueryRow(ctx, mergeAgents, unique).Scan(&stats.Added, &stats.Updated, &stats.Ignored, &stats.Unchanged)
	})
	if err != nil {
		return scanStats{}, err
	}
	return stats, nil
}

// Apply one snapshot in bulk. Rescans never write governance fields or infer
// removal from a missing row. A rejected addition is suppressed for 30 days.
const mergeAgents = `
WITH incoming AS (
	SELECT * FROM jsonb_to_recordset($1::jsonb) AS a(
		ref_id bigint,name text,ip text,env text,labels jsonb,attributes jsonb,merge_key text)
), existing AS (
	SELECT r.id, a.*,
		r.status='ignored' AND r.decided_at <= statement_timestamp() - interval '30 days' AS reopen,
		(r.name,r.ip,r.ref_id,r.labels,r.attributes) IS DISTINCT FROM
		(a.name,a.ip,a.ref_id,a.labels,a.attributes) AS changed
	FROM cmdb_resources r JOIN incoming a USING(env,merge_key)
	FOR UPDATE OF r
), added AS (
	INSERT INTO cmdb_resources(name,ip,env,merge_key,ref_id,labels,attributes)
	SELECT name,ip,env,merge_key,ref_id,labels,attributes FROM incoming
	ON CONFLICT (env,merge_key) DO NOTHING RETURNING id
), refreshed AS (
	UPDATE cmdb_resources r SET name=e.name,ip=e.ip,ref_id=e.ref_id,labels=e.labels,attributes=e.attributes,
		status=CASE WHEN e.reopen THEN 'draft' ELSE r.status END,
		decided_at=CASE WHEN e.reopen THEN NULL ELSE r.decided_at END,
		decided_by=CASE WHEN e.reopen THEN '' ELSE r.decided_by END,
		last_seen_at=statement_timestamp(),
		updated_at=CASE WHEN e.changed OR e.reopen THEN statement_timestamp() ELSE r.updated_at END,
		version=r.version+CASE WHEN e.changed OR e.reopen THEN 1 ELSE 0 END
	FROM existing e WHERE r.id=e.id
	RETURNING r.status,e.changed OR e.reopen AS changed
)
SELECT (SELECT count(*) FROM added),
	count(*) FILTER (WHERE status<>'ignored' AND changed),
	count(*) FILTER (WHERE status='ignored'),
	count(*) FILTER (WHERE status<>'ignored' AND NOT changed)
FROM refreshed`
