package k8snativeauth

import (
	"context"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
)

// NativeIdentity is the Kubernetes user and groups a request runs as.
type NativeIdentity struct {
	Username string
	Groups   []string
}

// MappedIdentity is a subject's unique native identity and the version of the
// mapping that produced it.
type MappedIdentity struct {
	Identity NativeIdentity
	Version  string
}

// RestrictedReader reads as one mapped identity; Kubernetes authorizes every
// call against that identity.
type RestrictedReader interface {
	Get(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error)
	List(ctx context.Context, gvr schema.GroupVersionResource, namespace string, opts metav1.ListOptions) (*unstructured.UnstructuredList, error)
}

// RestrictedClientProvider is the only way the service reaches a cluster.
// Implementations must never return a reader with more authority than the
// mapped identity, and must fail instead of falling back.
type RestrictedClientProvider interface {
	// CurrentIdentity returns the subject's unique mapping right now.
	CurrentIdentity(ctx context.Context, b Binding) (MappedIdentity, error)
	// RestrictedReader returns a reader bound to exactly id.
	RestrictedReader(ctx context.Context, b Binding, id MappedIdentity) (RestrictedReader, error)
}

// MappingSet is what the cluster owner's server-side registry holds for one
// subject in one cluster generation.
type MappingSet struct {
	// AttributionEnabled records that the cluster owner accepted per-subject
	// impersonation and native audit attribution for this cluster.
	AttributionEnabled bool
	Version            string
	Identities         []NativeIdentity
}

// IdentityMappings is the server-controlled subject-to-identity registry.
// Nothing supplied by a client may select or add a mapping.
type IdentityMappings interface {
	Mappings(ctx context.Context, b Binding) (MappingSet, error)
}

// TransportSource returns the platform's transport to one cluster generation.
// ImpersonationProvider is its only user and always adds impersonation.
type TransportSource interface {
	Transport(ctx context.Context, clusterID int64, generation string) (*rest.Config, error)
}
