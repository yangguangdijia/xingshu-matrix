package cluster

import (
	"bytes"
	"errors"
	"io"
	"sort"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

func canReadNamespace(p *rbac.Principal, id int64, ns string, perms ...string) bool {
	for _, perm := range perms {
		if p.CanIn(perm, id, ns) {
			return true
		}
	}
	return false
}

// readableNamespaces returns nil for a cluster-wide grant, otherwise only authorized namespaces.
func readableNamespaces(p *rbac.Principal, id int64, perms ...string) []string {
	if p == nil {
		return []string{}
	}
	for _, perm := range perms {
		if p.CanClusterWideIn(perm, id) {
			return nil
		}
	}
	set := map[string]bool{}
	if p.Scopes != nil {
		for _, grant := range p.Scopes.Grants {
			for _, ref := range grant.Namespaces {
				if ref.ClusterID == id && canReadNamespace(p, id, ref.Namespace, perms...) {
					set[ref.Namespace] = true
				}
			}
		}
	}
	namespaces := make([]string, 0, len(set))
	for ns := range set {
		namespaces = append(namespaces, ns)
	}
	sort.Strings(namespaces)
	return namespaces
}

func authorizeChange(p *rbac.Principal, cl *Cluster, pl changePayload) error {
	if err := resourceClusterAccess(p, cl); err != nil {
		return err
	}
	if pl.ClusterID != cl.ID || pl.Cluster != cl.Name {
		return httpx.Conflict("cluster identity changed")
	}
	perm := changePermission(pl.Action)
	if !p.Can(perm) {
		return httpx.Forbidden("change permission is required")
	}
	if !p.Restricted() {
		return nil
	}
	check := func(ns string) error {
		if ns == "" || !p.CanIn(perm, cl.ID, ns) {
			return httpx.Forbidden("namespace change permission is required")
		}
		return nil
	}
	switch pl.Action {
	case "apply":
		var params applyParams
		if err := decodeParams(pl.Params, &params); err != nil {
			return err
		}
		dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader([]byte(params.YAML)), 4096)
		count := 0
		for {
			obj := &unstructured.Unstructured{}
			if err := dec.Decode(&obj.Object); err != nil {
				if errors.Is(err, io.EOF) {
					break
				}
				return httpx.BadRequest("invalid manifest")
			}
			if len(obj.Object) == 0 {
				continue
			}
			if err := rejectSensitiveApplyKind(obj.GroupVersionKind()); err != nil {
				return err
			}
			ns := obj.GetNamespace()
			if ns == "" {
				ns = params.Namespace
			}
			if ns == "" {
				ns = "default"
			}
			if err := check(ns); err != nil {
				return err
			}
			count++
		}
		if count == 0 {
			return httpx.BadRequest("no objects in yaml")
		}
		return nil
	case "pvc_batch_delete":
		var params pvcBatchParams
		if err := decodeParams(pl.Params, &params); err != nil {
			return err
		}
		if len(params.Items) == 0 {
			return httpx.BadRequest("empty batch")
		}
		for _, item := range params.Items {
			if err := check(item.Namespace); err != nil {
				return err
			}
		}
		return nil
	case "configmap_batch_delete", "secret_batch_delete":
		var params configBatchParams
		if err := decodeParams(pl.Params, &params); err != nil {
			return err
		}
		if len(params.Items) == 0 {
			return httpx.BadRequest("empty batch")
		}
		for _, item := range params.Items {
			if err := check(item.Namespace); err != nil {
				return err
			}
		}
		return nil
	case "network_configuration_apply":
		var params networkConfigurationApplyParams
		if err := decodeParams(pl.Params, &params); err != nil {
			return err
		}
		obj, _, err := parseNetworkConfigurationManifest(params)
		if err != nil {
			return err
		}
		return check(obj.GetNamespace())
	case "rbac_apply", "backup_apply", "ns_create", "ns_delete":
		if !p.CanClusterWideIn(perm, cl.ID) {
			return httpx.Forbidden("cluster-wide change permission is required")
		}
		return nil
	default:
		if pl.Namespace != "" {
			return check(pl.Namespace)
		}
		if !p.CanClusterWideIn(perm, cl.ID) {
			return httpx.Forbidden("cluster-wide change permission is required")
		}
		return nil
	}
}
