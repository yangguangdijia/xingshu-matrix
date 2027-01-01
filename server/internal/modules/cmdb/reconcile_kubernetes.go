package cmdb

import (
	"context"
	"encoding/json"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
)

// KubernetesLink carries a resolved selector, placement, or declared dependency
// from the fixture. The reconciler never reads selectors from a live cluster.
type KubernetesLink struct {
	Kind, Namespace, Name string
	Relation              string
}

type discoveryLink struct {
	From string `json:"from_key"`
	To   string `json:"to_key"`
	Type string `json:"type"`
}

func inventoryClusterKey(id int64) string { return "inventory:cluster:" + strconv.FormatInt(id, 10) }

func kubernetesNamespace(object KubernetesObject) string {
	if object.Kind == "Namespace" {
		return object.Name
	}
	return object.Namespace
}

func kubernetesLinks(s DiscoveryScope, objects []KubernetesObject) ([]discoveryLink, error) {
	links := make([]discoveryLink, 0, len(objects))
	seen := make(map[discoveryLink]bool)
	add := func(from, to, typ string) error {
		if from == to {
			return httpx.Validation("self-referential Kubernetes link")
		}
		link := discoveryLink{From: from, To: to, Type: typ}
		if !seen[link] {
			seen[link] = true
			links = append(links, link)
		}
		if len(links) > 8000 {
			return httpx.Validation("too many Kubernetes links")
		}
		return nil
	}
	for _, object := range objects {
		if len(object.Links) > 32 {
			return nil, httpx.Validation("too many links on Kubernetes object")
		}
		from, typ, _ := kubernetesKey(s.ClusterID, object)
		switch {
		case object.Namespace != "":
			parent, _, _ := kubernetesKey(s.ClusterID, KubernetesObject{Kind: "Namespace", Name: object.Namespace})
			if err := add(from, parent, "runs_in"); err != nil {
				return nil, err
			}
		case s.Namespace == "" && (typ == "namespace" || typ == "node"):
			if err := add(from, inventoryClusterKey(s.ClusterID), "runs_in"); err != nil {
				return nil, err
			}
		}
		for _, ref := range object.Links {
			target := KubernetesObject{Kind: ref.Kind, Namespace: ref.Namespace, Name: ref.Name}
			to, targetType, ok := kubernetesKey(s.ClusterID, target)
			if !ok || (s.Namespace != "" && kubernetesNamespace(target) != s.Namespace) {
				return nil, httpx.Validation("invalid or out-of-scope Kubernetes link")
			}
			switch ref.Relation {
			case "hosts":
				if typ != "node" || targetType != "workload" {
					return nil, httpx.Validation("hosts requires node to workload")
				}
			case "exposes":
				if object.Namespace != ref.Namespace || !((typ == "service" && targetType == "workload") || (typ == "ingress" && targetType == "service")) {
					return nil, httpx.Validation("invalid exposes link")
				}
			case "depends_on":
				if object.Namespace == "" || ref.Namespace == "" {
					return nil, httpx.Validation("declared dependencies require namespaced objects")
				}
			default:
				return nil, httpx.Validation("unsupported Kubernetes link type")
			}
			if err := add(from, to, ref.Relation); err != nil {
				return nil, err
			}
		}
	}
	return links, nil
}

func reconcileKubernetes(ctx context.Context, tx pgx.Tx, s DiscoveryScope, batch DiscoveryBatch, data []byte) error {
	if err := stageKubernetesDrafts(ctx, tx, s, data); err != nil {
		return err
	}
	links, err := kubernetesLinks(s, batch.Objects)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(links)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `INSERT INTO cmdb_relations(from_id,to_id,type,source_id,inferred,evidence)
	SELECT DISTINCT a.id,b.id,x.type,$4,x.type<>'depends_on','{"source":"synthetic-kubernetes"}'::jsonb
	FROM jsonb_to_recordset($3::jsonb) x(from_key text,to_key text,type text)
	JOIN cmdb_resources a ON a.env=$1 AND a.merge_key=x.from_key AND a.ref_module='k8s' AND a.ref_id=$2 AND a.status='confirmed'
	JOIN cmdb_resources b ON b.env=$1 AND b.merge_key=x.to_key AND b.ref_id=$2 AND b.status='confirmed'
		AND (b.ref_module='k8s' OR (b.ref_module='cluster' AND b.type='cluster'))
	WHERE a.id<>b.id
	ON CONFLICT(from_id,to_id,type,source_id) DO UPDATE SET last_seen_at=now()`, s.Env, s.ClusterID, payload, s.stream()); err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `UPDATE cmdb_discovery_removals p SET status='superseded'
	FROM cmdb_resources r JOIN cmdb_discovery_observations o ON o.merge_key=r.merge_key
	WHERE p.resource_id=r.id AND r.env=$1 AND r.ref_module='k8s' AND r.ref_id=$2
	AND p.status='pending' AND o.stream=$3 AND o.last_seen_generation=$4`, s.Env, s.ClusterID, s.stream(), batch.Generation); err != nil {
		return err
	}
	if batch.Mode != "complete" {
		return nil
	}
	return proposeKubernetesRemovals(ctx, tx, s)
}

// A different view of the same object can disprove absence, but cannot prove
// it. Only a complete scan of the proposing stream advances that evidence.
const noLiveKubernetesObservation = `NOT EXISTS (SELECT 1 FROM cmdb_discovery_observations live
	JOIN cmdb_discovery_streams scope ON scope.stream=live.stream
	WHERE scope.source='k8s' AND scope.env=r.env AND scope.cluster_id=r.ref_id
	AND live.merge_key=r.merge_key AND live.misses<2)`

func proposeKubernetesRemovals(ctx context.Context, tx pgx.Tx, s DiscoveryScope) error {
	if _, err := tx.Exec(ctx, `UPDATE cmdb_discovery_removals p SET status='superseded'
	FROM cmdb_resources r WHERE p.resource_id=r.id AND p.stream=$1 AND p.status='pending'
	AND (r.version<>p.base_version OR r.status<>'confirmed')`, s.stream()); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `INSERT INTO cmdb_discovery_removals(resource_id,stream,observation_key,base_version)
	SELECT r.id,o.stream,o.observation_key,r.version FROM cmdb_discovery_observations o
	JOIN cmdb_resources r ON r.env=$2 AND r.merge_key=o.merge_key AND r.ref_module='k8s' AND r.ref_id=$3
	WHERE o.stream=$1 AND o.misses=2 AND r.status='confirmed' AND `+noLiveKubernetesObservation+`
	AND NOT EXISTS (SELECT 1 FROM cmdb_discovery_removals last WHERE last.resource_id=r.id
	AND last.status='rejected' AND last.decided_at>now()-interval '30 days')
	ON CONFLICT(resource_id) WHERE status='pending' DO NOTHING`, s.stream(), s.Env, s.ClusterID)
	return err
}
