// Package investigationhttp exposes opt-in investigation handlers. No routes
// are installed at startup and no identity or authorization fallback is supplied.
package investigationhttp

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	ai "github.com/yangguangdijia/xingshu-matrix/server/internal/auditinvestigation"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	iv "github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
	ih "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationhandoff"
	wf "github.com/yangguangdijia/xingshu-matrix/server/internal/investigationworkflow"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

// Session comes exclusively from the authenticated server context. Its values
// must not be copied from client-supplied headers or used as authorization.
type Session struct {
	UserID    int64
	SessionID string
}

// Projection pins the admitted corpus, verified relationships and exact read
// grants. It is an internal read snapshot, not a serializable response.
type Projection struct {
	Version   uint64
	Dataset   *ai.Dataset
	Relations []ai.Relation
	Authorize iv.ReadAuthorizer
}

// Authority bridges the authenticated session to an investigation tenant and
// subject. Every ledger lock must recheck that binding and action under tx;
// LockProjection must pin current session validity, data and visibility until
// commit. Its Authorize callback must fail closed for unmatched scopes and
// access to any relationship or underlying evidence. The adapter must never
// commit the supplied transaction. Token and environment-level access are not
// substitutes for these explicit investigation grants.
type Authority interface {
	ih.LedgerAuthority
	ActorForSession(context.Context, Session) (wf.Actor, error)
	LockProjection(context.Context, pgx.Tx, wf.Actor) (Projection, error)
}

type Service struct {
	pool        *pgxpool.Pool
	ledger      *ih.Ledger
	auth        Authority
	citationKey [32]byte
}

// New requires explicit opt-in even for an isolated synthetic mount. The
// caller must supply its authenticated router group and origin/CSRF controls.
func New(enabled bool, pool *pgxpool.Pool, auth Authority) (*Service, error) {
	if !enabled || auth == nil {
		return nil, wf.ErrUnavailable
	}
	ledger, err := ih.NewLedger(pool, auth)
	if err != nil {
		return nil, err
	}
	s := &Service{pool: pool, ledger: ledger, auth: auth}
	if _, err := rand.Read(s.citationKey[:]); err != nil {
		return nil, wf.ErrUnavailable
	}
	return s, nil
}

// Register installs only inquiry and human workflow endpoints on a group
// explicitly supplied by the caller. It has no case/bootstrap or execution API.
func (s *Service) Register(group *gin.RouterGroup) error {
	if group == nil || s == nil || s.ledger == nil || s.auth == nil || s.pool == nil {
		return wf.ErrUnavailable
	}
	g := group.Group("/investigations", s.authenticate)
	g.GET("/projection", s.projection)
	g.GET("/scopes/:scope/work/:work", s.local)
	g.POST("/scopes/:scope/work/:work/actions", s.localAction)
	g.GET("/cases/:case/review", s.review)
	g.POST("/cases/:case/close", s.close)
	g.POST("/cases/:case/reopen", s.reopen)
	return nil
}

const actorKey = "investigationhttp.actor"

func (s *Service) authenticate(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	p := rbac.FromContext(c.Request.Context())
	if p == nil || p.UserID <= 0 || p.SessionID == "" || p.AuthMethod != "session" || p.ServiceAccount || p.ViaToken() || p.MustChangePassword {
		httpx.Fail(c, httpx.Unauthorized("investigation session required"))
		return
	}
	a, err := s.auth.ActorForSession(c.Request.Context(), Session{UserID: p.UserID, SessionID: p.SessionID})
	if err != nil || !validID(a.Tenant) || !validID(a.Subject) {
		fail(c, wf.ErrUnavailable)
		return
	}
	c.Set(actorKey, a)
	c.Next()
}

func actor(c *gin.Context) wf.Actor {
	v, _ := c.Get(actorKey)
	a, _ := v.(wf.Actor)
	return a
}

func (s *Service) projection(c *gin.Context) {
	offset, ok := pageNumber(c, "offset", 0, 100000)
	limit, valid := pageNumber(c, "limit", 50, 100)
	if !ok || !valid || limit == 0 {
		fail(c, wf.ErrInvalid)
		return
	}
	a := actor(c)
	ctx := c.Request.Context()
	var page iv.Page
	err := store.InTx(ctx, s.pool, func(tx pgx.Tx) error {
		snap, err := s.auth.LockProjection(ctx, tx, a)
		if err != nil || snap.Version == 0 || snap.Dataset == nil || snap.Authorize == nil {
			return wf.ErrUnavailable
		}
		reader := iv.Reader{Tenant: a.Tenant, Subject: a.Subject}
		failed := false
		page, err = snap.Dataset.Project(ctx, reader, func(ctx context.Context, current iv.Reader, scope iv.Scope) (bool, error) {
			if current != reader || scope.Tenant != reader.Tenant {
				return false, nil
			}
			allowed, err := snap.Authorize(ctx, current, scope)
			if err != nil {
				failed = true
			}
			return allowed, err
		}, snap.Relations, iv.PageRequest{Offset: offset, Limit: limit})
		if err != nil || failed {
			return wf.ErrUnavailable
		}
		return ctx.Err()
	})
	if err != nil || ctx.Err() != nil {
		fail(c, wf.ErrUnavailable)
		return
	}
	// The provider version is a freshness gate, never a global counter in a
	// response; paging and counts come solely from the scoped projection.
	httpx.OK(c, page)
}

func pageNumber(c *gin.Context, name string, fallback, max int) (int, bool) {
	values, ok := c.Request.URL.Query()[name]
	if !ok {
		return fallback, true
	}
	if len(values) != 1 || len(values[0]) > 6 {
		return 0, false
	}
	n, err := strconv.Atoi(values[0])
	return n, err == nil && n >= 0 && n <= max && strconv.Itoa(n) == values[0]
}

func validID(v string) bool {
	if len(v) == 0 || len(v) > 128 {
		return false
	}
	for i := 0; i < len(v); i++ {
		b := v[i]
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' {
			continue
		}
		if i == 0 || (b != '.' && b != '_' && b != ':' && b != '-') {
			return false
		}
	}
	return true
}

func decode(c *gin.Context, dst any) bool {
	media, _, err := mime.ParseMediaType(c.GetHeader("Content-Type"))
	if err != nil || media != "application/json" || c.Request.Body == nil {
		fail(c, wf.ErrInvalid)
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, 8<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		fail(c, wf.ErrInvalid)
		return false
	}
	if err := dec.Decode(new(json.RawMessage)); err != io.EOF {
		fail(c, wf.ErrInvalid)
		return false
	}
	return true
}

func fail(c *gin.Context, err error) {
	switch {
	case errors.Is(err, wf.ErrInvalid):
		httpx.Fail(c, httpx.BadRequest("invalid investigation request"))
	case errors.Is(err, wf.ErrConflict):
		httpx.Fail(c, httpx.Conflict("investigation revision conflict"))
	case errors.Is(err, wf.ErrUnavailable):
		httpx.Fail(c, httpx.NotFound("investigation unavailable"))
	default:
		httpx.Fail(c, httpx.NewError(http.StatusServiceUnavailable, httpx.CodeUnavailable, "investigation operation unavailable"))
	}
}
