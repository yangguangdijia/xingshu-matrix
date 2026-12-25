package k8snativeauth

import (
	"fmt"
	"slices"

	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

// Verb is a Kubernetes semantic verb. Only get and list are accepted.
type Verb string

const (
	VerbGet  Verb = "get"
	VerbList Verb = "list"
)

const (
	DefaultPageSize = 100
	MaxPageSize     = 500

	maxSelectorLen = 1024
	maxContinueLen = 4096
)

// Resource is a namespaced resource the product admits for native reads.
type Resource struct {
	GVR  schema.GroupVersionResource
	Kind string
	// Permissions lists platform permissions; holding any one of them in the
	// target namespace satisfies the platform check.
	Permissions []string
}

// Secrets, ConfigMaps, service accounts, RBAC objects, events, cluster-scoped,
// custom and aggregated resources are deliberately absent. The permission
// mapping mirrors the platform's existing read routes.
var catalog = []Resource{
	workload("", "v1", "pods", "Pod"),
	workload("", "v1", "services", "Service"),
	{
		GVR:         schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"},
		Kind:        "PersistentVolumeClaim",
		Permissions: []string{"workload:read", "storage:read"},
	},
	workload("apps", "v1", "deployments", "Deployment"),
	workload("apps", "v1", "statefulsets", "StatefulSet"),
	workload("apps", "v1", "daemonsets", "DaemonSet"),
	workload("apps", "v1", "replicasets", "ReplicaSet"),
	workload("batch", "v1", "jobs", "Job"),
	workload("batch", "v1", "cronjobs", "CronJob"),
	workload("autoscaling", "v2", "horizontalpodautoscalers", "HorizontalPodAutoscaler"),
	workload("networking.k8s.io", "v1", "ingresses", "Ingress"),
	workload("networking.k8s.io", "v1", "networkpolicies", "NetworkPolicy"),
	workload("discovery.k8s.io", "v1", "endpointslices", "EndpointSlice"),
	workload("policy", "v1", "poddisruptionbudgets", "PodDisruptionBudget"),
}

func workload(group, version, resource, kind string) Resource {
	return Resource{
		GVR:         schema.GroupVersionResource{Group: group, Version: version, Resource: resource},
		Kind:        kind,
		Permissions: []string{"workload:read"},
	}
}

// LookupResource returns the admitted resource for gvr.
func LookupResource(gvr schema.GroupVersionResource) (Resource, bool) {
	for _, r := range catalog {
		if r.GVR == gvr {
			r.Permissions = slices.Clone(r.Permissions)
			return r, true
		}
	}
	return Resource{}, false
}

// ReadRequest is everything a server-side caller may choose. Tenant, subject,
// cluster generation and native identity are always resolved by the service.
type ReadRequest struct {
	ClusterID int64
	Namespace string
	Resource  schema.GroupVersionResource
	Verb      Verb
	Name      string // get only

	// The fields below apply to list only.
	Limit         int64  // 0 means DefaultPageSize
	Continue      string // upstream token; never give it to a client unsealed
	LabelSelector string
	FieldSelector string

	// Expect, when set, denies the read unless the resolved binding equals it.
	Expect *Binding
}

func admit(clusterID int64, namespace string, gvr schema.GroupVersionResource, verb Verb) (Resource, error) {
	if clusterID <= 0 {
		return Resource{}, fmt.Errorf("%w: no target cluster", ErrDenied)
	}
	if !rbac.ValidNamespace(namespace) {
		return Resource{}, fmt.Errorf("%w: an explicit namespace is required", ErrDenied)
	}
	if verb != VerbGet && verb != VerbList {
		return Resource{}, fmt.Errorf("%w: only get and list are supported", ErrDenied)
	}
	r, ok := LookupResource(gvr)
	if !ok {
		return Resource{}, fmt.Errorf("%w: resource is not admitted", ErrDenied)
	}
	return r, nil
}

func normalize(req ReadRequest) (ReadRequest, Resource, error) {
	r, err := admit(req.ClusterID, req.Namespace, req.Resource, req.Verb)
	if err != nil {
		return req, Resource{}, err
	}
	if req.Expect != nil {
		expected := *req.Expect
		req.Expect = &expected
	}
	if req.Verb == VerbGet {
		if len(validation.IsDNS1123Subdomain(req.Name)) != 0 || req.Limit != 0 || req.Continue != "" ||
			req.LabelSelector != "" || req.FieldSelector != "" {
			return req, Resource{}, fmt.Errorf("%w: invalid get request", ErrDenied)
		}
		return req, r, nil
	}
	if req.Limit == 0 {
		req.Limit = DefaultPageSize
	}
	if req.Name != "" || req.Limit < 0 || req.Limit > MaxPageSize || len(req.Continue) > maxContinueLen ||
		!validSelectors(req.LabelSelector, req.FieldSelector) {
		return req, Resource{}, fmt.Errorf("%w: invalid list request", ErrDenied)
	}
	return req, r, nil
}

func validSelectors(label, field string) bool {
	if len(label) > maxSelectorLen || len(field) > maxSelectorLen {
		return false
	}
	if _, err := labels.Parse(label); err != nil {
		return false
	}
	_, err := fields.ParseSelector(field)
	return err == nil
}
