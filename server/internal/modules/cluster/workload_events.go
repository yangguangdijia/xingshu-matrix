package cluster

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

// WorkloadEventAccess is one Kubernetes read required for an event timeline.
// An empty Name means access to the entire resource collection in Namespace.
type WorkloadEventAccess struct {
	ClusterID                      int64
	Environment, Namespace         string
	ClusterVersion                 time.Time
	APIGroup, Resource, Verb, Name string
}

// WorkloadEventAuthorizer must resolve the caller's current grants and cluster
// version on each call. It must cover the full contents and controller references
// of any requested collection, not merely namespace visibility or the privileges
// of the shared cluster client. Return an error on denial or uncertainty.
type WorkloadEventAuthorizer func(context.Context, *rbac.Principal, WorkloadEventAccess) error

// WorkloadEventObject identifies a workload instance within the timeline's scope.
type WorkloadEventObject struct {
	Kind string    `json:"kind"`
	Name string    `json:"name"`
	UID  types.UID `json:"uid"`
}

// WorkloadTimelineEvent is one retained Kubernetes event record, not an occurrence.
type WorkloadTimelineEvent struct {
	EventRow
	EventUID  types.UID             `json:"event_uid"`
	ObjectUID types.UID             `json:"object_uid"`
	Owners    []WorkloadEventObject `json:"owners,omitempty"`
}

// DeploymentEventTimeline summarizes matching, unique records seen in a bounded
// read. Complete means neither the source scans nor the output hit their bounds;
// it does not imply historical coverage or an atomic snapshot across resources.
type DeploymentEventTimeline struct {
	ClusterID        int64                   `json:"cluster_id"`
	Namespace        string                  `json:"namespace"`
	Deployment       WorkloadEventObject     `json:"deployment"`
	RelationshipRule string                  `json:"relationship_rule"`
	Items            []WorkloadTimelineEvent `json:"items"`
	Total            int                     `json:"total"`
	Limit            int                     `json:"limit"`
	TruncatedSources []string                `json:"truncated_sources,omitempty"`
	ItemsTruncated   bool                    `json:"items_truncated"`
	Complete         bool                    `json:"complete"`
}

// ReadDeploymentEventTimeline is an internal backend entry point. It is not
// registered on the legacy event route, which does not carry the required grants.
func (m *Module) ReadDeploymentEventTimeline(ctx context.Context, clusterID int64, namespace, deployment string, limit int, authorize WorkloadEventAuthorizer) (DeploymentEventTimeline, error) {
	if clusterID <= 0 || !rbac.ValidNamespace(namespace) || len(validation.IsDNS1123Subdomain(deployment)) != 0 {
		return DeploymentEventTimeline{}, httpx.BadRequest("a cluster, namespace and Deployment name are required")
	}
	p := rbac.FromContext(ctx)
	if p == nil {
		return DeploymentEventTimeline{}, httpx.Unauthorized("authentication required")
	}
	denied := httpx.Forbidden("workload event timeline access is required")
	if authorize == nil || !p.Can(PermWorkloadRead) || !p.CanCluster(clusterID) || !p.CanNamespace(clusterID, namespace) || !p.CanIn(PermWorkloadRead, clusterID, namespace) {
		return DeploymentEventTimeline{}, denied
	}
	if m == nil || m.d == nil || m.d.DB == nil || m.d.Crypto == nil || m.clients == nil {
		return DeploymentEventTimeline{}, resourceUnavailable()
	}
	ctx, cancel := context.WithTimeout(ctx, resourceReadTimeout)
	defer cancel()
	cl, err := m.loadCluster(ctx, clusterID)
	if err != nil {
		return DeploymentEventTimeline{}, err
	}
	if cl.Env == "" || !p.CanEnv(cl.Env) {
		return DeploymentEventTimeline{}, denied
	}
	checkAccess := func() error {
		for _, access := range []WorkloadEventAccess{
			{APIGroup: "apps", Resource: "deployments", Verb: "get", Name: deployment},
			{APIGroup: "apps", Resource: "replicasets", Verb: "list"},
			{Resource: "pods", Verb: "list"},
			{Resource: "events", Verb: "list"},
		} {
			if err := ctx.Err(); err != nil {
				return resourceAPIError(err)
			}
			access.ClusterID, access.Namespace, access.Environment, access.ClusterVersion = cl.ID, namespace, cl.Env, cl.UpdatedAt
			if err := authorize(ctx, p, access); err != nil {
				return denied
			}
		}
		return nil
	}
	if err := checkAccess(); err != nil {
		return DeploymentEventTimeline{}, err
	}
	kc, err := m.kube(ctx, cl)
	if err != nil || kc == nil || kc.cs == nil {
		return DeploymentEventTimeline{}, resourceUnavailable()
	}
	timeline, readErr := readDeploymentEventTimeline(ctx, kc.cs, cl.ID, namespace, deployment, limit)
	if err := checkAccess(); err != nil {
		return DeploymentEventTimeline{}, err
	}
	if err := ctx.Err(); err != nil {
		return DeploymentEventTimeline{}, resourceAPIError(err)
	}
	if readErr != nil {
		return DeploymentEventTimeline{}, resourceAPIError(readErr)
	}
	return timeline, nil
}

func readDeploymentEventTimeline(ctx context.Context, cs kubernetes.Interface, clusterID int64, namespace, name string, limit int) (DeploymentEventTimeline, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	deployment, err := cs.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return DeploymentEventTimeline{}, err
	}
	if deployment == nil || deployment.UID == "" || deployment.Namespace != namespace || deployment.Name != name {
		return DeploymentEventTimeline{}, errors.New("Kubernetes did not return the requested Deployment identity")
	}
	root := WorkloadEventObject{Kind: "Deployment", Name: deployment.Name, UID: deployment.UID}
	out := DeploymentEventTimeline{
		ClusterID: clusterID, Namespace: namespace, Deployment: root, Limit: limit,
		RelationshipRule: "k8s-controller-owner-uid/v1", Items: []WorkloadTimelineEvent{},
	}
	replicas, rsTruncated, err := readResourcePages(ctx, metav1.ListOptions{}, func(ctx context.Context, opts metav1.ListOptions) ([]appsv1.ReplicaSet, string, error) {
		list, err := cs.AppsV1().ReplicaSets(namespace).List(ctx, opts)
		if err != nil {
			return nil, "", err
		}
		if list == nil {
			return nil, "", errors.New("nil Kubernetes ReplicaSet list")
		}
		return list.Items, list.Continue, nil
	})
	if err != nil {
		return DeploymentEventTimeline{}, err
	}
	if rsTruncated {
		out.TruncatedSources = append(out.TruncatedSources, "replicasets")
	}
	objects := map[types.UID]WorkloadEventObject{root.UID: root}
	owners := map[types.UID][]WorkloadEventObject{}
	for _, rs := range replicas {
		if rs.Namespace == namespace && rs.UID != "" && rs.Name != "" && controllerMatches(rs.OwnerReferences, root) {
			objects[rs.UID] = WorkloadEventObject{Kind: "ReplicaSet", Name: rs.Name, UID: rs.UID}
			owners[rs.UID] = []WorkloadEventObject{root}
		}
	}
	if len(owners) != 0 {
		pods, podsTruncated, err := readResourcePages(ctx, metav1.ListOptions{}, func(ctx context.Context, opts metav1.ListOptions) ([]corev1.Pod, string, error) {
			list, err := cs.CoreV1().Pods(namespace).List(ctx, opts)
			if err != nil {
				return nil, "", err
			}
			if list == nil {
				return nil, "", errors.New("nil Kubernetes Pod list")
			}
			return list.Items, list.Continue, nil
		})
		if err != nil {
			return DeploymentEventTimeline{}, err
		}
		if podsTruncated {
			out.TruncatedSources = append(out.TruncatedSources, "pods")
		}
		for _, pod := range pods {
			if pod.Namespace != namespace || pod.UID == "" || pod.Name == "" {
				continue
			}
			if owner, ok := controllerReference(pod.OwnerReferences); ok {
				if rs, found := objects[owner.UID]; found && rs.Kind == "ReplicaSet" && ownerRefMatches(owner, rs) {
					objects[pod.UID] = WorkloadEventObject{Kind: "Pod", Name: pod.Name, UID: pod.UID}
					owners[pod.UID] = []WorkloadEventObject{root, rs}
				}
			}
		}
	}
	events, eventsTruncated, err := readResourcePages(ctx, metav1.ListOptions{}, func(ctx context.Context, opts metav1.ListOptions) ([]corev1.Event, string, error) {
		return listNamespaceEvents(ctx, cs, namespace, opts)
	})
	if err != nil {
		return DeploymentEventTimeline{}, err
	}
	if eventsTruncated {
		out.TruncatedSources = append(out.TruncatedSources, "events")
	}
	seen := map[types.UID]WorkloadTimelineEvent{}
	for _, event := range events {
		ref := event.InvolvedObject
		obj, found := objects[ref.UID]
		if event.Namespace != namespace || event.UID == "" || ref.Namespace != namespace || !found || ref.Kind != obj.Kind || ref.Name != obj.Name || !eventGroupMatches(ref.APIVersion, obj.Kind) {
			continue
		}
		row := workloadTimelineEvent(event, owners[ref.UID])
		if prior, ok := seen[row.EventUID]; !ok || compareWorkloadTimelineEvents(row, prior) < 0 {
			seen[row.EventUID] = row
		}
	}
	for _, item := range seen {
		out.Items = append(out.Items, item)
	}
	slices.SortFunc(out.Items, compareWorkloadTimelineEvents)
	out.Total = len(out.Items)
	out.ItemsTruncated = out.Total > limit
	if out.ItemsTruncated {
		out.Items = out.Items[:limit]
	}
	out.Complete = len(out.TruncatedSources) == 0 && !out.ItemsTruncated
	return out, nil
}

func controllerReference(refs []metav1.OwnerReference) (metav1.OwnerReference, bool) {
	var owner metav1.OwnerReference
	found := false
	for _, ref := range refs {
		if ref.Controller != nil && *ref.Controller {
			if found {
				return metav1.OwnerReference{}, false
			}
			owner, found = ref, true
		}
	}
	return owner, found
}

func controllerMatches(refs []metav1.OwnerReference, obj WorkloadEventObject) bool {
	owner, ok := controllerReference(refs)
	return ok && ownerRefMatches(owner, obj)
}

func ownerRefMatches(owner metav1.OwnerReference, obj WorkloadEventObject) bool {
	return owner.UID == obj.UID && owner.Kind == obj.Kind && owner.Name == obj.Name && eventGroupMatches(owner.APIVersion, obj.Kind)
}

func eventGroupMatches(version, kind string) bool {
	if kind == "Pod" {
		return version == "v1"
	}
	gv, err := schema.ParseGroupVersion(version)
	return err == nil && gv.Group == "apps" && gv.Version != ""
}

func workloadTimelineEvent(e corev1.Event, owners []WorkloadEventObject) WorkloadTimelineEvent {
	src := e.Source.Component
	if src == "" {
		src = e.ReportingController
	}
	count := e.Count
	var last time.Time
	if e.Series != nil {
		last = e.Series.LastObservedTime.Time
		if e.Series.Count > 0 {
			count = e.Series.Count
		}
	}
	if count <= 0 {
		count = 1
	}
	first := e.FirstTimestamp.Time
	if first.IsZero() {
		first = e.EventTime.Time
	}
	for _, timestamp := range []time.Time{e.LastTimestamp.Time, e.EventTime.Time, first, e.CreationTimestamp.Time} {
		if last.IsZero() {
			last = timestamp
		}
	}
	return WorkloadTimelineEvent{
		EventRow: EventRow{Namespace: e.Namespace, Type: e.Type, Reason: e.Reason, Message: e.Message,
			Kind: e.InvolvedObject.Kind, Name: e.InvolvedObject.Name, Source: src, Count: count,
			FirstSeen: first, LastSeen: last},
		EventUID: e.UID, ObjectUID: e.InvolvedObject.UID, Owners: owners,
	}
}

func compareWorkloadTimelineEvents(a, b WorkloadTimelineEvent) int {
	return cmp.Or(b.LastSeen.Compare(a.LastSeen), cmp.Compare(a.EventUID, b.EventUID),
		b.FirstSeen.Compare(a.FirstSeen), cmp.Compare(b.Count, a.Count), cmp.Compare(a.ObjectUID, b.ObjectUID),
		cmp.Compare(a.Type, b.Type), cmp.Compare(a.Reason, b.Reason), cmp.Compare(a.Message, b.Message), cmp.Compare(a.Source, b.Source))
}
