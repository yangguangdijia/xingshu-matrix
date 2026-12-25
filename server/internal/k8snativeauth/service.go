package k8snativeauth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const (
	grantLifetime         = 30 * time.Second
	lastAppliedAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
)

// ClusterRecord is the server's current record of one cluster.
type ClusterRecord struct {
	ID  int64
	Env string
	// Generation changes whenever the cluster's identity, connection or
	// credential binding changes.
	Generation string
}

// ClusterDirectory returns current cluster records and ErrDenied for unknown
// clusters.
type ClusterDirectory interface {
	ClusterRecord(ctx context.Context, clusterID int64) (ClusterRecord, error)
}

// Binding is the server-resolved target of a read.
type Binding struct {
	Tenant     TenantID
	SubjectID  int64
	ClusterID  int64
	Generation string
	Namespace  string
}

// Service admits and runs single-namespace native reads. Every field is
// required; a partly configured service reports ErrUnavailable.
type Service struct {
	Tenants    TenantResolver
	Clusters   ClusterDirectory
	Identities RestrictedClientProvider
}

type decision struct {
	binding  Binding
	username string
	identity MappedIdentity
	authz    string
}

// Grant admits exactly one read and expires quickly.
type Grant struct {
	svc      *Service
	subject  SubjectAuthority
	req      ReadRequest
	resource Resource
	decided  decision
	reader   RestrictedReader
	deadline time.Time
	used     atomic.Bool
}

// Binding is the target the grant was issued for.
func (g *Grant) Binding() Binding { return g.decided.binding }

// AuthzVersion fingerprints the authority the grant was issued under.
func (g *Grant) AuthzVersion() string { return g.decided.authz }

// PlatformUsername is the subject's platform login, for audit records.
func (g *Grant) PlatformUsername() string { return g.decided.username }

// NativeUsername is the Kubernetes user the read runs as, for audit records.
func (g *Grant) NativeUsername() string { return g.decided.identity.Identity.Username }

// Result holds exactly one of Object or List.
type Result struct {
	Binding      Binding
	AuthzVersion string
	Object       *unstructured.Unstructured
	List         *unstructured.UnstructuredList
	// Continue is the upstream token, removed from List. Seal it before it
	// leaves the server.
	Continue string
}

// Check decides one resource and verb without contacting the cluster. Passing
// it does not mean native RBAC allows the read.
func (s *Service) Check(ctx context.Context, subject SubjectAuthority, clusterID int64, namespace string, gvr schema.GroupVersionResource, verb Verb) (Binding, error) {
	r, err := admit(clusterID, namespace, gvr, verb)
	if err != nil {
		return Binding{}, err
	}
	d, err := s.decide(ctx, subject, ReadRequest{ClusterID: clusterID, Namespace: namespace, Resource: gvr, Verb: verb}, r)
	if err != nil {
		return Binding{}, err
	}
	return d.binding, nil
}

// Authorize evaluates req against current state and prepares a reader bound to
// the mapped restricted identity.
func (s *Service) Authorize(ctx context.Context, subject SubjectAuthority, req ReadRequest) (*Grant, error) {
	req, r, err := normalize(req)
	if err != nil {
		return nil, err
	}
	d, err := s.decide(ctx, subject, req, r)
	if err != nil {
		return nil, err
	}
	reader, err := s.Identities.RestrictedReader(ctx, d.binding, d.identity)
	if err != nil {
		return nil, classify(err)
	}
	if reader == nil {
		return nil, fmt.Errorf("%w: no restricted reader", ErrUnavailable)
	}
	return &Grant{svc: s, subject: subject, req: req, resource: r, decided: d, reader: reader,
		deadline: time.Now().Add(grantLifetime)}, nil
}

func (s *Service) decide(ctx context.Context, subject SubjectAuthority, req ReadRequest, r Resource) (decision, error) {
	if s == nil || s.Tenants == nil || s.Clusters == nil || s.Identities == nil {
		return decision{}, fmt.Errorf("%w: service is not configured", ErrUnavailable)
	}
	if subject == nil {
		return decision{}, ErrUnauthenticated
	}
	p, err := subject.CurrentPrincipal(ctx)
	if err != nil {
		return decision{}, classify(err)
	}
	if p == nil || p.UserID <= 0 {
		return decision{}, ErrUnauthenticated
	}
	cluster, err := s.Clusters.ClusterRecord(ctx, req.ClusterID)
	if err != nil {
		return decision{}, classify(err)
	}
	if cluster.ID != req.ClusterID || cluster.Generation == "" {
		return decision{}, fmt.Errorf("%w: incomplete cluster record", ErrUnavailable)
	}
	if !platformAllows(p, cluster, req.Namespace, r) {
		return decision{}, fmt.Errorf("%w: platform authority", ErrDenied)
	}
	tenant, err := s.Tenants.NamespaceTenant(ctx, cluster.ID, req.Namespace)
	if err != nil {
		return decision{}, classify(err)
	}
	if tenant <= 0 {
		return decision{}, fmt.Errorf("%w: namespace has no owning tenant", ErrDenied)
	}
	binding := Binding{Tenant: tenant, SubjectID: p.UserID, ClusterID: cluster.ID,
		Generation: cluster.Generation, Namespace: req.Namespace}
	if req.Expect != nil && binding != *req.Expect {
		return decision{}, ErrStale
	}
	identity, err := s.Identities.CurrentIdentity(ctx, binding)
	if err != nil {
		return decision{}, classify(err)
	}
	return decision{binding: binding, username: p.Username, identity: identity, authz: authzVersion(p, binding, identity)}, nil
}

// Read runs the read under the restricted identity and releases the outcome,
// including "not found", only if the decision still holds afterwards.
func (g *Grant) Read(ctx context.Context) (*Result, error) {
	if g == nil || !g.used.CompareAndSwap(false, true) {
		return nil, fmt.Errorf("%w: grant already used", ErrDenied)
	}
	if time.Now().After(g.deadline) {
		return nil, fmt.Errorf("%w: grant expired", ErrDenied)
	}
	res := &Result{Binding: g.decided.binding, AuthzVersion: g.decided.authz}
	var readErr error
	if g.req.Verb == VerbGet {
		res.Object, readErr = g.reader.Get(ctx, g.resource.GVR, g.req.Namespace, g.req.Name)
	} else {
		// A non-zero Limit keeps client-go on a plain LIST even when its
		// WatchList feature is enabled.
		res.List, readErr = g.reader.List(ctx, g.resource.GVR, g.req.Namespace, metav1.ListOptions{
			Limit: g.req.Limit, Continue: g.req.Continue,
			LabelSelector: g.req.LabelSelector, FieldSelector: g.req.FieldSelector,
		})
	}
	current, err := g.svc.decide(ctx, g.subject, g.req, g.resource)
	if err != nil {
		return nil, err
	}
	if current.binding != g.decided.binding || current.authz != g.decided.authz {
		return nil, fmt.Errorf("%w: authority changed during the read", ErrDenied)
	}
	if readErr != nil {
		return nil, upstreamError(readErr)
	}
	if g.req.Verb == VerbGet {
		err = g.checkObject(res.Object)
	} else {
		res.Continue, err = g.checkList(res.List)
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (g *Grant) inScope(o *unstructured.Unstructured) bool {
	return o.GetAPIVersion() == g.resource.GVR.GroupVersion().String() && o.GetKind() == g.resource.Kind &&
		o.GetNamespace() == g.req.Namespace
}

func (g *Grant) checkObject(o *unstructured.Unstructured) error {
	if o == nil || !g.inScope(o) || o.GetName() != g.req.Name {
		return fmt.Errorf("%w: response is outside the requested target", ErrUpstream)
	}
	project(o)
	return nil
}

func (g *Grant) checkList(l *unstructured.UnstructuredList) (string, error) {
	if l == nil || l.GetAPIVersion() != g.resource.GVR.GroupVersion().String() || l.GetKind() != g.resource.Kind+"List" {
		return "", fmt.Errorf("%w: unexpected list response", ErrUpstream)
	}
	for i := range l.Items {
		if !g.inScope(&l.Items[i]) {
			return "", fmt.Errorf("%w: response is outside the requested target", ErrUpstream)
		}
		project(&l.Items[i])
	}
	next := l.GetContinue()
	// The raw cursor and cluster-wide revision counters stay server-side.
	for _, field := range []string{"continue", "remainingItemCount", "resourceVersion", "selfLink"} {
		unstructured.RemoveNestedField(l.Object, "metadata", field)
	}
	return next, nil
}

// project drops fields the platform's own resource views already withhold.
func project(o *unstructured.Unstructured) {
	unstructured.RemoveNestedField(o.Object, "metadata", "managedFields")
	unstructured.RemoveNestedField(o.Object, "metadata", "annotations", lastAppliedAnnotation)
}

// upstreamError keeps only the failure class; API server messages can name
// identities and objects.
func upstreamError(err error) error {
	var netErr net.Error
	switch {
	case apierrors.IsForbidden(err):
		return fmt.Errorf("%w: native RBAC", ErrDenied)
	case apierrors.IsUnauthorized(err):
		return fmt.Errorf("%w: cluster rejected the platform credential", ErrUnavailable)
	case apierrors.IsNotFound(err):
		return ErrNotFound
	case apierrors.IsResourceExpired(err), apierrors.IsGone(err):
		return ErrExpired
	case apierrors.IsTooManyRequests(err):
		return ErrThrottled
	case apierrors.IsBadRequest(err), apierrors.IsInvalid(err):
		return ErrInvalid
	case apierrors.IsTimeout(err), apierrors.IsServerTimeout(err), errors.Is(err, context.DeadlineExceeded),
		errors.As(err, &netErr) && netErr.Timeout():
		return ErrTimeout
	}
	return ErrUpstream
}
