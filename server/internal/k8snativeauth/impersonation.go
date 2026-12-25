package k8snativeauth

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	authenticationv1 "k8s.io/api/authentication/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	authenticationv1client "k8s.io/client-go/kubernetes/typed/authentication/v1"
	"k8s.io/client-go/rest"
)

const (
	upstreamTimeout  = 15 * time.Second
	maxResponseBytes = 16 << 20
	maxGroups        = 16
	allAuthenticated = "system:authenticated"
)

var _ RestrictedClientProvider = ImpersonationProvider{}

// ImpersonationProvider reads through the platform transport with Kubernetes
// impersonation, so the API server authorizes each request as the mapped
// identity. The platform credential needs only the impersonate permission for
// the mapped users and groups. Without a mapping source nothing is permitted.
type ImpersonationProvider struct {
	Mappings   IdentityMappings
	Transports TransportSource
}

// CurrentIdentity implements RestrictedClientProvider.
func (p ImpersonationProvider) CurrentIdentity(ctx context.Context, b Binding) (MappedIdentity, error) {
	if p.Mappings == nil {
		return MappedIdentity{}, fmt.Errorf("%w: no identity mapping source", ErrDenied)
	}
	set, err := p.Mappings.Mappings(ctx, b)
	if err != nil {
		return MappedIdentity{}, classify(err)
	}
	if !set.AttributionEnabled {
		return MappedIdentity{}, fmt.Errorf("%w: cluster has no controlled attribution", ErrDenied)
	}
	if len(set.Identities) == 0 {
		return MappedIdentity{}, fmt.Errorf("%w: subject has no native identity", ErrDenied)
	}
	if len(set.Identities) > 1 {
		return MappedIdentity{}, fmt.Errorf("%w: subject mapping is ambiguous", ErrDenied)
	}
	identity := set.Identities[0]
	if err := validateIdentity(identity); err != nil {
		return MappedIdentity{}, err
	}
	groups := slices.Clone(identity.Groups)
	slices.Sort(groups)
	identity.Groups = slices.Compact(groups)
	return MappedIdentity{Identity: identity, Version: set.Version}, nil
}

// RestrictedReader implements RestrictedClientProvider.
func (p ImpersonationProvider) RestrictedReader(ctx context.Context, b Binding, id MappedIdentity) (RestrictedReader, error) {
	if p.Transports == nil {
		return nil, fmt.Errorf("%w: no cluster transport", ErrDenied)
	}
	if err := validateIdentity(id.Identity); err != nil {
		return nil, err
	}
	base, err := p.Transports.Transport(ctx, b.ClusterID, b.Generation)
	if err != nil {
		return nil, classify(err)
	}
	if base == nil {
		return nil, fmt.Errorf("%w: cluster transport is empty", ErrUnavailable)
	}
	cfg := rest.CopyConfig(base)
	cfg.Impersonate = rest.ImpersonationConfig{UserName: id.Identity.Username, Groups: slices.Clone(id.Identity.Groups)}
	if cfg.Timeout <= 0 || cfg.Timeout > upstreamTimeout {
		cfg.Timeout = upstreamTimeout
	}
	rt, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("%w: build cluster transport: %w", ErrUnavailable, err)
	}
	// Following a redirect would replay impersonation headers and the platform
	// credential against whatever host the response names.
	client := &http.Client{Transport: boundedTransport{rt}, Timeout: cfg.Timeout, CheckRedirect: refuseRedirect}
	auth, err := authenticationv1client.NewForConfigAndClient(cfg, client)
	if err != nil {
		return nil, fmt.Errorf("%w: build identity client: %w", ErrUnavailable, err)
	}
	if err := verifyIdentity(ctx, auth, id.Identity); err != nil {
		return nil, err
	}
	dyn, err := dynamic.NewForConfigAndClient(cfg, client)
	if err != nil {
		return nil, fmt.Errorf("%w: build read client: %w", ErrUnavailable, err)
	}
	return impersonatedReader{dyn: dyn}, nil
}

func validateIdentity(id NativeIdentity) error {
	if !validSubjectName(id.Username) || strings.HasPrefix(id.Username, "system:") {
		return fmt.Errorf("%w: mapped user is not an acceptable restricted identity", ErrDenied)
	}
	if len(id.Groups) > maxGroups {
		return fmt.Errorf("%w: mapped identity has too many groups", ErrDenied)
	}
	for _, g := range id.Groups {
		if !validSubjectName(g) || strings.HasPrefix(g, "system:") {
			return fmt.Errorf("%w: mapped group is not acceptable", ErrDenied)
		}
	}
	return nil
}

func validSubjectName(s string) bool {
	return s != "" && len(s) <= 253 && utf8.ValidString(s) && strings.TrimSpace(s) == s &&
		strings.IndexFunc(s, unicode.IsControl) < 0
}

// verifyIdentity proves impersonation actually took effect. A proxy that drops
// the headers would otherwise run the read as the platform credential.
func verifyIdentity(ctx context.Context, c authenticationv1client.SelfSubjectReviewsGetter, want NativeIdentity) error {
	review, err := c.SelfSubjectReviews().Create(ctx, &authenticationv1.SelfSubjectReview{}, metav1.CreateOptions{})
	if err != nil {
		if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) {
			return fmt.Errorf("%w: cluster cannot attribute requests to the mapped identity", ErrDenied)
		}
		return fmt.Errorf("%w: verify restricted identity: %w", ErrUnavailable, err)
	}
	got := review.Status.UserInfo
	if got.Username != want.Username || !sameGroups(got.Groups, want.Groups) {
		return fmt.Errorf("%w: effective identity differs from the mapping", ErrDenied)
	}
	return nil
}

func sameGroups(got, want []string) bool {
	seen := map[string]bool{}
	for _, g := range got {
		if g != allAuthenticated {
			seen[g] = true
		}
	}
	if len(seen) != len(want) {
		return false
	}
	for _, g := range want {
		if !seen[g] {
			return false
		}
	}
	return true
}

func refuseRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// boundedTransport fails oversized responses instead of truncating them.
type boundedTransport struct{ next http.RoundTripper }

func (t boundedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := t.next.RoundTrip(r)
	if err != nil {
		return nil, err
	}
	resp.Body = http.MaxBytesReader(nil, resp.Body, maxResponseBytes)
	return resp, nil
}

type impersonatedReader struct{ dyn dynamic.Interface }

func (r impersonatedReader) Get(ctx context.Context, gvr schema.GroupVersionResource, namespace, name string) (*unstructured.Unstructured, error) {
	return r.dyn.Resource(gvr).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
}

func (r impersonatedReader) List(ctx context.Context, gvr schema.GroupVersionResource, namespace string, opts metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return r.dyn.Resource(gvr).Namespace(namespace).List(ctx, opts)
}
