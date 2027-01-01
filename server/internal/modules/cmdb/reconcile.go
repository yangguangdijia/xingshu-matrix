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

	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

// SyntheticDiscoverySource is wired only by a fixture caller. Neither its
// configuration nor any transport is exposed by the default server module.
type SyntheticDiscoverySource interface {
	Read(context.Context, DiscoveryScope) (DiscoveryBatch, error)
}

type DiscoveryScope struct {
	Env, Source, Namespace, MonitorUID string
	ClusterID                          int64
}

type DiscoveryBatch struct {
	Scope      DiscoveryScope
	Generation int64
	Mode       string
	Objects    []KubernetesObject
	Targets    []PrometheusTarget
}

type KubernetesObject struct {
	Namespace, Kind, Name string
	IP                    string
	Links                 []KubernetesLink
}

type discoveryObservation struct {
	Key      string `json:"key"`
	MergeKey string `json:"merge_key"`
	Type     string `json:"type,omitempty"`
	Name     string `json:"name,omitempty"`
	IP       string `json:"ip,omitempty"`
	Job      string `json:"job,omitempty"`
}

func NewWithSyntheticDiscovery(source SyntheticDiscoverySource) *Module {
	return &Module{discovery: source}
}

func (s DiscoveryScope) stream() string {
	return s.Source + ":" + strconv.FormatInt(s.ClusterID, 10) + ":" + strconv.Itoa(len(s.Env)) + ":" + s.Env + ":" + s.Namespace + ":" + s.MonitorUID
}

func nameParts(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	for _, part := range strings.Split(s, ".") {
		if !rbac.ValidNamespace(part) {
			return false
		}
	}
	return true
}

func kubernetesKey(clusterID int64, object KubernetesObject) (string, string, bool) {
	root := "k8s:" + strconv.FormatInt(clusterID, 10)
	if !nameParts(object.Name) {
		return "", "", false
	}
	var typ string
	switch object.Kind {
	case "Cluster":
		if object.Namespace == "" {
			return root, "cluster", true
		}
	case "Namespace":
		if object.Namespace == "" && rbac.ValidNamespace(object.Name) {
			return root + "//Namespace/" + object.Name, "namespace", true
		}
	case "Node":
		if object.Namespace == "" {
			return root + "//Node/" + object.Name, "node", true
		}
	case "Deployment", "StatefulSet", "DaemonSet", "CronJob":
		typ = "workload"
	case "Service":
		typ = "service"
	case "Ingress":
		typ = "ingress"
	case "PersistentVolumeClaim":
		typ = "pvc"
	}
	if typ == "" || !rbac.ValidNamespace(object.Namespace) {
		return "", "", false
	}
	return root + "/" + object.Namespace + "/" + object.Kind + "/" + object.Name, typ, true
}

func normalizeKubernetes(scope DiscoveryScope, objects []KubernetesObject) ([]discoveryObservation, error) {
	items := make([]discoveryObservation, 0, len(objects))
	seen := make(map[string]bool, len(objects))
	for _, object := range objects {
		key, typ, ok := kubernetesKey(scope.ClusterID, object)
		ns := object.Namespace
		if object.Kind == "Namespace" {
			ns = object.Name
		}
		if !ok || seen[key] || (scope.Namespace != "" && scope.Namespace != ns) {
			return nil, httpx.Validation("duplicate, unsupported or out-of-scope Kubernetes object")
		}
		ip := canonicalIP(object.IP)
		if object.IP != "" && (typ != "node" || ip == "") {
			return nil, httpx.Validation("invalid Kubernetes node IP")
		}
		seen[key] = true
		items = append(items, discoveryObservation{Key: key, MergeKey: key, Type: typ, Name: object.Name, IP: ip})
	}
	return items, nil
}

func (m *Module) reconcileSynthetic(c *gin.Context) {
	start := time.Now()
	env, err := explicitEnvironment(c)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	s := DiscoveryScope{Env: env, Source: c.Param("source"), Namespace: c.Query("namespace")}
	s.ClusterID, err = strconv.ParseInt(c.Query("cluster_id"), 10, 64)
	if err != nil || s.ClusterID < 1 || (s.Namespace != "" && !rbac.ValidNamespace(s.Namespace)) {
		httpx.Fail(c, httpx.Validation("invalid cluster or namespace scope"))
		return
	}
	p := rbac.PrincipalFrom(c)
	switch s.Source {
	case "k8s":
		if !p.Can("cluster:read") || !p.Can("namespace:read") || !p.Can("workload:read") {
			httpx.Fail(c, httpx.Forbidden("Kubernetes fixture requires environment-level cluster, namespace and workload read grants"))
			return
		}
	case "prometheus":
		if !p.Can("cluster:read") || !p.Can("datasource:read") || !p.Can("metrics:read") || !p.Can("host:read") {
			httpx.Fail(c, httpx.Forbidden("Prometheus fixture requires environment-level cluster, datasource, metrics and host read grants"))
			return
		}
		monitor, err := uuid.Parse(c.Query("monitor_uid"))
		if err != nil || monitor == uuid.Nil {
			httpx.Fail(c, httpx.Validation("invalid fixture monitor uid"))
			return
		}
		s.MonitorUID = monitor.String()
	default:
		httpx.Fail(c, httpx.Validation("unsupported discovery source"))
		return
	}
	ctx := c.Request.Context()
	batch, err := m.discovery.Read(ctx, s)
	if err != nil {
		httpx.Fail(c, httpx.NewError(http.StatusServiceUnavailable, httpx.CodeUnavailable, "synthetic discovery input unavailable"))
		return
	}
	if batch.Scope != s || batch.Generation < 1 || len(batch.Objects)+len(batch.Targets) > 2000 {
		httpx.Fail(c, httpx.Validation("invalid discovery scope, generation or batch size"))
		return
	}
	switch batch.Mode {
	case "complete", "partial", "delta":
	case "not_scanned", "failed":
		if len(batch.Objects)+len(batch.Targets) != 0 {
			httpx.Fail(c, httpx.Validation("unscanned or failed input must not contain observations"))
			return
		}
	default:
		httpx.Fail(c, httpx.Validation("invalid discovery mode"))
		return
	}
	var items []discoveryObservation
	switch s.Source {
	case "k8s":
		if len(batch.Targets) != 0 {
			httpx.Fail(c, httpx.Validation("mixed discovery input"))
			return
		}
		items, err = normalizeKubernetes(s, batch.Objects)
	case "prometheus":
		if len(batch.Objects) != 0 {
			httpx.Fail(c, httpx.Validation("mixed discovery input"))
			return
		}
		items, err = normalizePrometheus(s, batch.Targets)
	}
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	err = store.InTx(ctx, m.db, func(tx pgx.Tx) error {
		if err := lockInventory(ctx, tx, env); err != nil {
			return err
		}
		if err := recordDiscovery(ctx, tx, s, batch, items); err != nil {
			return err
		}
		return inventoryAudit(c, tx, start, "cmdb_discovery", s.stream(), "reconcile", http.StatusOK, gin.H{"env": env, "source": s.Source, "cluster_id": s.ClusterID, "namespace": s.Namespace, "generation": batch.Generation, "mode": batch.Mode, "observed": len(items)})
	})
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	audit.Skip(c)
	httpx.OK(c, gin.H{"generation": batch.Generation, "mode": batch.Mode, "observed": len(items)})
}

func recordDiscovery(ctx context.Context, tx pgx.Tx, s DiscoveryScope, batch DiscoveryBatch, items []discoveryObservation) error {
	stream := s.stream()
	generation := batch.Generation
	tag, err := tx.Exec(ctx, `INSERT INTO cmdb_discovery_streams(stream,env,source,cluster_id,namespace,generation,mode)
 SELECT $1,$2,$3,$4,$5,$6,$7 WHERE $7<>'delta' OR EXISTS (
 SELECT 1 FROM cmdb_discovery_streams prior WHERE prior.stream=$1 AND prior.generation=$6::bigint-1 AND prior.mode IN ('complete','partial','delta'))
 ON CONFLICT(stream) DO UPDATE SET generation=excluded.generation,mode=excluded.mode
 WHERE cmdb_discovery_streams.generation<excluded.generation
 AND (excluded.mode<>'delta' OR cmdb_discovery_streams.generation=excluded.generation-1)`, stream, s.Env, s.Source, s.ClusterID, s.Namespace, generation, batch.Mode)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return httpx.Conflict("stale, repeated or noncontiguous discovery generation")
	}
	if batch.Mode == "failed" || batch.Mode == "not_scanned" {
		return nil
	}
	if s.Source == "prometheus" {
		if err := resolvePrometheus(ctx, tx, s, items); err != nil {
			return err
		}
	}
	data, err := json.Marshal(items)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO cmdb_discovery_observations(stream,observation_key,merge_key,facts,last_seen_generation)
 SELECT $1,entry->>'key',entry->>'merge_key',entry,$2 FROM jsonb_array_elements($3::jsonb) entry
 ON CONFLICT(stream,observation_key) DO UPDATE SET merge_key=excluded.merge_key,facts=excluded.facts,
 last_seen_generation=excluded.last_seen_generation,misses=0`, stream, generation, data); err != nil {
		return err
	}
	if batch.Mode == "complete" {
		if _, err := tx.Exec(ctx, `UPDATE cmdb_discovery_observations SET misses=least(misses+1,2)
  WHERE stream=$1 AND last_seen_generation<$2 AND misses<2`, stream, generation); err != nil {
			return err
		}
	}
	if s.Source == "k8s" {
		return reconcileKubernetes(ctx, tx, s, batch, data)
	}
	if err := stageExporterDrafts(ctx, tx, s, data); err != nil {
		return err
	}
	return reconcileMonitors(ctx, tx, s, batch.Generation, batch.Mode == "complete")
}

func stageKubernetesDrafts(ctx context.Context, tx pgx.Tx, s DiscoveryScope, data []byte) error {
	_, err := tx.Exec(ctx, `INSERT INTO cmdb_resources(type,name,ip,env,merge_key,ref_module,ref_id,labels,attributes)
 SELECT x.type,x.name,coalesce(x.ip,''),$1,x.merge_key,'k8s',$2,'{}','{}'
 FROM jsonb_to_recordset($3::jsonb) x(type text,name text,ip text,merge_key text)
 WHERE x.type<>'cluster'
 ON CONFLICT(env,merge_key) DO NOTHING`, s.Env, s.ClusterID, data)
	return err
}
