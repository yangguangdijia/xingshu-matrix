package cmdb

import (
	"context"
	"net"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

// PrometheusTarget carries selected facts only, not discovered labels,
// a scrape URL, or credentials. Kubernetes identity is optional.
type PrometheusTarget struct {
	Job, Instance string
	Object        *KubernetesObject
}

func normalizePrometheus(s DiscoveryScope, targets []PrometheusTarget) ([]discoveryObservation, error) {
	items := make([]discoveryObservation, 0, len(targets))
	seen := map[string]bool{}
	for _, target := range targets {
		job := strings.TrimSpace(target.Job)
		if job == "" || len(job) > 128 || strings.ContainsRune(job, 0) {
			return nil, httpx.Validation("invalid target job")
		}
		host, port, err := net.SplitHostPort(target.Instance)
		n, portErr := strconv.ParseUint(port, 10, 16)
		if err != nil || portErr != nil || n == 0 {
			return nil, httpx.Validation("target instance must be IP:port")
		}
		ip := canonicalIP(host)
		if ip == "" {
			return nil, httpx.Validation("target instance must contain a canonicalizable IP")
		}
		key := strconv.Itoa(len(job)) + ":" + job + ":" + net.JoinHostPort(ip, strconv.FormatUint(n, 10))
		item := discoveryObservation{Key: key, IP: ip, Job: job}
		if target.Object != nil {
			object := *target.Object
			ns := object.Namespace
			if object.Kind == "Namespace" {
				ns = object.Name
			}
			k, _, ok := kubernetesKey(s.ClusterID, object)
			if !ok || (s.Namespace != "" && s.Namespace != ns) {
				return nil, httpx.Validation("out-of-scope or invalid target object")
			}
			item.MergeKey = k
		} else if s.Namespace != "" {
			return nil, httpx.Validation("namespace target requires Kubernetes object identity")
		}
		if seen[key] {
			return nil, httpx.Validation("duplicate target identity")
		}
		seen[key] = true
		items = append(items, item)
	}
	return items, nil
}

func resolvePrometheus(ctx context.Context, tx pgx.Tx, s DiscoveryScope, items []discoveryObservation) error {
	p := rbac.FromContext(ctx)
	permitHost := p.Can("host:read")
	for i := range items {
		key := items[i].MergeKey
		alias := ""
		if key == "k8s:"+strconv.FormatInt(s.ClusterID, 10) {
			alias = inventoryClusterKey(s.ClusterID)
		}
		type candidate struct {
			Key     string
			Allowed bool
		}
		rows, err := tx.Query(ctx, `SELECT merge_key, (ref_module<>'k8s' OR ref_id=$5) FROM cmdb_resources WHERE env=$1 AND status='confirmed' AND (
   ($2<>'' AND (merge_key=$2 OR ($6<>'' AND merge_key=$6))) OR ($2='' AND ip=$3 AND (
      ($4 AND ref_module='hosts' AND type='host') OR (ref_module='k8s' AND type='node')
   ))) ORDER BY merge_key LIMIT 2`, s.Env, key, items[i].IP, permitHost, s.ClusterID, alias)
		if err != nil {
			return err
		}
		keys, err := pgx.CollectRows(rows, pgx.RowToStructByPos[candidate])
		if err != nil {
			return err
		}
		items[i].MergeKey = ""
		if len(keys) == 1 && keys[0].Allowed {
			items[i].MergeKey = keys[0].Key
		}
	}
	return nil
}

func stageExporterDrafts(ctx context.Context, tx pgx.Tx, s DiscoveryScope, data []byte) error {
	// Exporter ports identify the scraper endpoint, not a database address.
	// Keep one candidate per recognized exporter and resolved CMDB asset.
	_, err := tx.Exec(ctx, `INSERT INTO cmdb_resources(type,name,ip,env,merge_key,ref_module,ref_id,labels,attributes)
	SELECT DISTINCT 'database', x.job||' / '||x.ip, '', $1,
	    'prom-exporter:'||x.job||':'||r.merge_key,'prometheus',$2,'{}',
	    jsonb_build_object('exporter',x.job,'target_merge_key',r.merge_key)
	FROM jsonb_to_recordset($3::jsonb) x(job text,ip text,merge_key text)
	JOIN cmdb_resources r ON r.env=$1 AND r.merge_key=x.merge_key AND r.status='confirmed'
	WHERE x.job IN ('mysqld_exporter','postgres_exporter','redis_exporter','mongodb_exporter')
	AND r.type IN ('host','node','workload','service')
	ORDER BY 5,2
	ON CONFLICT(env,merge_key) DO NOTHING`, s.Env, s.ClusterID, data)
	return err
}

func reconcileMonitors(ctx context.Context, tx pgx.Tx, s DiscoveryScope, generation int64, complete bool) error {
	var monitorID int64
	err := tx.QueryRow(ctx, `SELECT id FROM cmdb_resources WHERE env=$1 AND uid=$2::text::uuid AND type='app_service' AND status='confirmed' FOR SHARE`, s.Env, s.MonitorUID).Scan(&monitorID)
	if err == pgx.ErrNoRows {
		return httpx.Conflict("confirmed CMDB monitor is unavailable")
	}
	if err != nil {
		return err
	}
	stream := s.stream()
	const targets = `SELECT DISTINCT r.id FROM cmdb_discovery_observations o
 JOIN cmdb_resources r ON r.env=$3 AND r.merge_key=o.merge_key AND r.status='confirmed'
 WHERE o.stream=$1 AND o.last_seen_generation=$4 AND r.id<>$2`
	if _, err = tx.Exec(ctx, `INSERT INTO cmdb_discovery_monitors(stream,target_id) SELECT $1,id FROM (`+targets+`) targets
 ON CONFLICT(stream,target_id) DO UPDATE SET misses=0`, stream, monitorID, s.Env, generation); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO cmdb_relations(from_id,to_id,type,source_id,inferred,evidence,confidence)
 SELECT $2,id,'monitors',$1,true,'{"source":"synthetic-prometheus"}'::jsonb,1 FROM (`+targets+`) targets
 ON CONFLICT (from_id,to_id,type,source_id) DO UPDATE SET last_seen_at=now()`, stream, monitorID, s.Env, generation); err != nil {
		return err
	}
	if !complete {
		return nil
	}
	// An unresolved target may be an ambiguous address or temporarily unavailable
	// resource. Do not use a snapshot containing one as evidence of absence.
	var unresolved bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM cmdb_discovery_observations WHERE stream=$1 AND last_seen_generation=$2 AND merge_key='')`, stream, generation).Scan(&unresolved); err != nil || unresolved {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE cmdb_discovery_monitors m SET misses=least(misses+1,2)
 WHERE stream=$1 AND misses<2 AND NOT EXISTS(SELECT 1 FROM (`+targets+`) current_targets WHERE id=m.target_id)`, stream, monitorID, s.Env, generation); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `DELETE FROM cmdb_relations e USING cmdb_discovery_monitors m
 WHERE e.from_id=$2 AND e.to_id=m.target_id AND e.type='monitors' AND e.source_id=$1 AND m.stream=$1 AND m.misses=2`, stream, monitorID)
	return err
}
