// Package k8sreadgateway mediates bounded, single-namespace reads. It does not
// issue credentials, accept HTTP requests or expose a general Kubernetes proxy.
package k8sreadgateway

import (
	"context"
	"errors"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	native "github.com/yangguangdijia/xingshu-matrix/server/internal/k8snativeauth"
)

var ErrIncomplete = errors.New("gateway: list exceeds the single-page limit")

type Query struct {
	Namespace string
	Resource  schema.GroupVersionResource
	Verb      native.Verb
	Name      string
	Limit     int64
}

// Access is a server-owned decision for the exact query, not client input.
// CredentialID is a non-secret record ID. Version must change on any change
// in membership, credential scope, data policy or cluster attribution.
type Access struct {
	CredentialID string
	Version      string
	ExpiresAt    time.Time
	Binding      native.Binding
	Resource     schema.GroupVersionResource
	Verb         native.Verb
	Allowed      bool
}

// Authority is bound to an authenticated request. Current must check the
// gateway audience, live credential and subject, tenant membership and scope
// against authoritative records. It must deny partial-object or partial-list
// access: selectors and response filtering cannot stand in for authorization.
type Authority interface {
	native.SubjectAuthority
	Current(context.Context, Query) (Access, error)
}

type Event struct {
	RequestID    string
	CredentialID string
	Version      string
	Binding      native.Binding
	Resource     schema.GroupVersionResource
	Verb         native.Verb
	Outcome      string
}

// Audit must durably append the event or return an error.
type Audit interface {
	Append(context.Context, Event) error
}

type Gateway struct {
	Native *native.Service
	Audit  Audit
}

type Response struct {
	Object *unstructured.Unstructured
	List   *unstructured.UnstructuredList
}

// Read accepts a server-generated request ID. No client credentials, headers,
// upstream URLs, selectors or raw Kubernetes continuation tokens are forwarded.
func (g *Gateway) Read(ctx context.Context, requestID string, authority Authority, q Query) (Response, error) {
	if g == nil || g.Native == nil || g.Audit == nil || requestID == "" {
		return Response{}, native.ErrUnavailable
	}
	event := Event{RequestID: requestID}
	fail := func(err error) (Response, error) {
		code, outcome := failure(err)
		event.Outcome = outcome
		if g.Audit.Append(ctx, event) != nil {
			return Response{}, native.ErrUnavailable
		}
		return Response{}, code
	}
	if authority == nil {
		return fail(native.ErrUnauthenticated)
	}
	if _, ok := native.LookupResource(q.Resource); !ok ||
		(q.Verb != native.VerbGet && q.Verb != native.VerbList) {
		return fail(native.ErrDenied)
	}
	event.Resource, event.Verb = q.Resource, q.Verb
	access, err := current(ctx, authority, q)
	if err != nil {
		return fail(err)
	}
	event.CredentialID, event.Version, event.Binding = access.CredentialID, access.Version, access.Binding
	event.Outcome = "started"
	if g.Audit.Append(ctx, event) != nil {
		return Response{}, native.ErrUnavailable
	}
	readCtx, cancel := context.WithDeadline(ctx, access.ExpiresAt)
	defer cancel()
	grant, err := g.Native.Authorize(readCtx, authority, native.ReadRequest{
		ClusterID: access.Binding.ClusterID, Namespace: q.Namespace, Resource: q.Resource,
		Verb: q.Verb, Name: q.Name, Limit: q.Limit, Expect: &access.Binding,
	})
	if err != nil {
		return fail(err)
	}
	if err := recheck(readCtx, authority, q, access); err != nil {
		return fail(err)
	}
	result, readErr := grant.Read(readCtx)
	if err := recheck(readCtx, authority, q, access); err != nil {
		return fail(err)
	}
	if readErr != nil {
		return fail(readErr)
	}
	if result.Continue != "" {
		return fail(ErrIncomplete)
	}
	event.Outcome = "read"
	if g.Audit.Append(ctx, event) != nil {
		return Response{}, native.ErrUnavailable
	}
	// Durable audit can block long enough for a credential to be revoked.
	if err := recheck(readCtx, authority, q, access); err != nil {
		return fail(err)
	}
	return Response{Object: result.Object, List: result.List}, nil
}

func current(ctx context.Context, authority Authority, q Query) (Access, error) {
	if err := ctx.Err(); err != nil {
		return Access{}, err
	}
	a, err := authority.Current(ctx, q)
	if err != nil {
		switch {
		case errors.Is(err, native.ErrUnauthenticated):
			return Access{}, native.ErrUnauthenticated
		case errors.Is(err, native.ErrDenied):
			return Access{}, native.ErrDenied
		default:
			return Access{}, native.ErrUnavailable
		}
	}
	if a.CredentialID == "" || !time.Now().Before(a.ExpiresAt) {
		return Access{}, native.ErrUnauthenticated
	}
	b := a.Binding
	if !a.Allowed || a.Version == "" || b.ClusterID <= 0 || b.Generation == "" ||
		b.Tenant <= 0 || b.SubjectID <= 0 || b.Namespace == "" || b.Namespace != q.Namespace ||
		a.Verb != q.Verb || a.Resource != q.Resource {
		return Access{}, native.ErrDenied
	}
	return a, ctx.Err()
}

func recheck(ctx context.Context, authority Authority, q Query, before Access) error {
	now, err := current(ctx, authority, q)
	if err != nil {
		return err
	}
	if now != before {
		return native.ErrDenied
	}
	return nil
}

func failure(err error) (error, string) {
	switch {
	case errors.Is(err, native.ErrUnauthenticated):
		return native.ErrUnauthenticated, "unauthenticated"
	case errors.Is(err, native.ErrDenied), errors.Is(err, native.ErrStale):
		return native.ErrDenied, "denied"
	case errors.Is(err, native.ErrNotFound):
		return native.ErrNotFound, "not_found"
	case errors.Is(err, native.ErrThrottled):
		return native.ErrThrottled, "throttled"
	case errors.Is(err, native.ErrTimeout), errors.Is(err, context.DeadlineExceeded):
		return native.ErrTimeout, "timeout"
	case errors.Is(err, ErrIncomplete):
		return ErrIncomplete, "incomplete"
	default:
		return native.ErrUnavailable, "unavailable"
	}
}
