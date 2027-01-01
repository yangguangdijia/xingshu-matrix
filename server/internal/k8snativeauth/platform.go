package k8snativeauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

// SubjectAuthority returns the caller's platform authority as it is right now,
// bypassing caches. It returns ErrUnauthenticated once the session, token,
// credential or account behind the caller stops being valid.
type SubjectAuthority interface {
	CurrentPrincipal(ctx context.Context) (*rbac.Principal, error)
}

// FreshUserAuthority reloads a user's roles and data scopes without caches.
type FreshUserAuthority interface {
	FreshUserPrincipal(ctx context.Context, userID int64, username string) (*rbac.Principal, error)
}

// CredentialLiveness reports whether the session or API token that
// authenticated p is still live.
type CredentialLiveness interface {
	CheckPrincipalLive(ctx context.Context, p *rbac.Principal) error
}

var (
	_ FreshUserAuthority = (*rbac.Service)(nil)
	_ SubjectAuthority   = CallerAuthority{}
)

// CallerAuthority is the SubjectAuthority of a session or API-token caller. The
// permissions of the original authentication remain a ceiling, so a token never
// gains rights that its scopes exclude.
type CallerAuthority struct {
	Caller   *rbac.Principal
	Users    FreshUserAuthority
	Liveness CredentialLiveness
}

// CurrentPrincipal implements SubjectAuthority.
func (a CallerAuthority) CurrentPrincipal(ctx context.Context) (*rbac.Principal, error) {
	if a.Caller == nil || a.Caller.UserID <= 0 {
		return nil, ErrUnauthenticated
	}
	if a.Users == nil || a.Liveness == nil {
		return nil, fmt.Errorf("%w: caller authority is not configured", ErrUnavailable)
	}
	if err := a.Liveness.CheckPrincipalLive(ctx, a.Caller); err != nil {
		return nil, ClassifyAuthError(err)
	}
	fresh, err := a.Users.FreshUserPrincipal(ctx, a.Caller.UserID, a.Caller.Username)
	if err != nil {
		return nil, ClassifyAuthError(err)
	}
	if fresh == nil || fresh.UserID != a.Caller.UserID {
		return nil, fmt.Errorf("%w: principal reload returned another subject", ErrUnavailable)
	}
	p := *fresh
	p.Permissions = rbac.Intersect(fresh.Permissions, a.Caller.Permissions)
	p.SessionID = a.Caller.SessionID
	p.AuthMethod = a.Caller.AuthMethod
	p.TokenID = a.Caller.TokenID
	p.TokenName = a.Caller.TokenName
	p.MustChangePassword = a.Caller.MustChangePassword
	p.ServiceAccount = a.Caller.ServiceAccount
	return &p, nil
}

// ClassifyAuthError maps a platform authentication error: 401 and 403 mean the
// caller may no longer act, anything else means the state is unknown.
func ClassifyAuthError(err error) error {
	var he *httpx.Error
	if errors.As(err, &he) && (he.Status == http.StatusUnauthorized || he.Status == http.StatusForbidden) {
		return ErrUnauthenticated
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

// TenantID identifies the tenant that owns a namespace.
type TenantID int64

// TenantResolver resolves the owning tenant from trusted platform records and
// returns ErrDenied when a namespace has no single owner.
type TenantResolver interface {
	NamespaceTenant(ctx context.Context, clusterID int64, namespace string) (TenantID, error)
}

var _ TenantResolver = WorkspaceTenants{}

// WorkspaceTenants treats the workspace that holds (cluster, namespace) as the
// tenant; workspace_projects is unique on that pair.
type WorkspaceTenants struct{ DB store.DB }

// NamespaceTenant implements TenantResolver.
func (t WorkspaceTenants) NamespaceTenant(ctx context.Context, clusterID int64, namespace string) (TenantID, error) {
	if t.DB == nil {
		return 0, fmt.Errorf("%w: tenant store is not configured", ErrUnavailable)
	}
	var id int64
	err := t.DB.QueryRow(ctx, `SELECT workspace_id FROM workspace_projects WHERE cluster_id=$1 AND namespace=$2`,
		clusterID, namespace).Scan(&id)
	if store.IsNoRows(err) {
		return 0, fmt.Errorf("%w: namespace has no owning tenant", ErrDenied)
	}
	if err != nil {
		return 0, fmt.Errorf("%w: resolve tenant: %w", ErrUnavailable, err)
	}
	return TenantID(id), nil
}

// platformAllows requires the environment and the cluster, and binds the read
// permission and the namespace to the same grant (rbac.Principal.CanIn).
func platformAllows(p *rbac.Principal, c ClusterRecord, namespace string, r Resource) bool {
	if p.MustChangePassword || strings.TrimSpace(c.Env) == "" || !p.CanEnv(c.Env) {
		return false
	}
	for _, perm := range r.Permissions {
		if p.CanIn(perm, c.ID, namespace) {
			return true
		}
	}
	return false
}

// authzVersion fingerprints everything a decision used, so continuation tokens
// and post-read checks notice any change in authority.
func authzVersion(p *rbac.Principal, b Binding, id MappedIdentity) string {
	var grants []string
	if p.Scopes != nil {
		for _, g := range p.Scopes.Grants {
			namespaces := make([]string, 0, len(g.Namespaces))
			for _, n := range g.Namespaces {
				namespaces = append(namespaces, n.String())
			}
			slices.Sort(namespaces)
			perms := slices.Clone(g.Permissions)
			slices.Sort(perms)
			grants = append(grants, fmt.Sprintf("%q %d %d %q %q", g.Type, g.ClusterID, g.WorkspaceID, namespaces, perms))
		}
		slices.Sort(grants)
	}
	env := slices.Clone(p.EnvScope)
	slices.Sort(env)
	perms := slices.Clone(p.Permissions)
	slices.Sort(perms)
	data, _ := json.Marshal(struct {
		Binding    Binding
		Identity   MappedIdentity
		Restricted bool
		EnvAll     bool
		Env        []string
		Perms      []string
		Grants     []string
	}{b, id, p.Restricted(), p.EnvScope == nil, env, perms, grants})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
