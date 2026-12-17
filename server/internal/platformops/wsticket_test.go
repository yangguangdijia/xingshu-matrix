package platformops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

type memTickets struct {
	mu sync.Mutex
	m  map[string]Ticket
}

func (s *memTickets) Create(_ context.Context, t Ticket) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[t.Hash] = t
	return nil
}

func (s *memTickets) Redeem(_ context.Context, hash string) (*Ticket, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.m[hash]
	delete(s.m, hash)
	if !ok || !t.ExpiresAt.After(time.Now()) {
		return nil, nil
	}
	return &t, nil
}

type plainSealer struct{}

func (plainSealer) Encrypt(s string) (string, error) { return "sealed:" + s, nil }
func (plainSealer) Decrypt(s string) (string, error) {
	if !strings.HasPrefix(s, "sealed:") {
		return "", errors.New("bad envelope")
	}
	return strings.TrimPrefix(s, "sealed:"), nil
}

// fakeAuth：token "tok-<session>" 属于用户 7 的登录会话 <session>；"revoked" 已失效。
type fakeAuth struct{}

func (fakeAuth) Authenticate(_ context.Context, tok string) (*rbac.Principal, error) {
	if !strings.HasPrefix(tok, "tok-") {
		return nil, errors.New("unauthorized")
	}
	return &rbac.Principal{UserID: 7, SessionID: strings.TrimPrefix(tok, "tok-")}, nil
}

func ticketEngine(t *testing.T, store TicketStore) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	o := &Ops{cfg: Config{WSTicketTTL: 30 * time.Second}, auth: fakeAuth{}, seal: plainSealer{}, tickets: store}
	e := gin.New()
	api := e.Group("/api/v1")
	api.Use(o.WSTicketAuth())
	authed := api.Group("")
	authed.Use(func(c *gin.Context) { // 认证中间件替身：只认 Authorization: Bearer
		h := c.GetHeader("Authorization")
		p, err := fakeAuth{}.Authenticate(c, strings.TrimPrefix(h, "Bearer "))
		if err != nil {
			c.AbortWithStatus(http.StatusUnauthorized)
			return
		}
		rbac.SetPrincipal(c, p)
	})
	o.RegisterRoutes(authed)
	authed.GET("/ws", func(c *gin.Context) {
		c.String(http.StatusOK, "via-ticket=%v query=%s", ViaTicket(c), c.Request.URL.RawQuery)
	})
	return e
}

func issue(t *testing.T, e *gin.Engine, bearer string) (string, int) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/auth/ws-ticket", nil)
	r.Header.Set("Authorization", "Bearer "+bearer)
	e.ServeHTTP(w, r)
	var env struct {
		Data struct {
			Ticket string `json:"ticket"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	return env.Data.Ticket, w.Code
}

func connect(e *gin.Engine, ticket string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	e.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/ws?x=1&ticket="+ticket, nil))
	return w
}

func TestWSTicketOneShot(t *testing.T) {
	store := &memTickets{m: map[string]Ticket{}}
	e := ticketEngine(t, store)
	tk, code := issue(t, e, "tok-s1")
	if code != http.StatusOK || len(tk) != ticketLen {
		t.Fatalf("issue: %d %q", code, tk)
	}
	for h := range store.m {
		if h == tk || strings.Contains(store.m[h].TokenEnc, "tok-s1") && !strings.HasPrefix(store.m[h].TokenEnc, "sealed:") {
			t.Fatal("only the digest and the sealed token may be stored")
		}
	}
	w := connect(e, tk)
	body := w.Body.String()
	_, query, _ := strings.Cut(body, "query=")
	if w.Code != http.StatusOK || !strings.Contains(body, "via-ticket=true") || strings.Contains(query, "ticket=") {
		t.Fatalf("first use: %d %s", w.Code, w.Body.String())
	}
	if w := connect(e, tk); w.Code != http.StatusUnauthorized {
		t.Fatalf("second use must be refused: %d", w.Code)
	}
}

func TestWSTicketExpired(t *testing.T) {
	store := &memTickets{m: map[string]Ticket{}}
	e := ticketEngine(t, store)
	tk, _ := issue(t, e, "tok-s1")
	for h, v := range store.m {
		v.ExpiresAt = time.Now().Add(-time.Second)
		store.m[h] = v
	}
	if w := connect(e, tk); w.Code != http.StatusUnauthorized {
		t.Fatalf("expired ticket must be refused: %d", w.Code)
	}
	if len(store.m) != 0 {
		t.Fatal("an expired ticket is still deleted on presentation")
	}
}

func TestWSTicketRejections(t *testing.T) {
	store := &memTickets{m: map[string]Ticket{}}
	e := ticketEngine(t, store)
	if w := connect(e, "short"); w.Code != http.StatusUnauthorized {
		t.Fatalf("malformed ticket: %d", w.Code)
	}
	forged, _, _ := newTicket()
	if w := connect(e, forged); w.Code != http.StatusUnauthorized {
		t.Fatalf("unknown ticket: %d", w.Code)
	}
	// 会话被注销后，未用的票据不能复活它
	tk, _ := issue(t, e, "tok-s2")
	for h, v := range store.m {
		v.TokenEnc = "sealed:revoked"
		store.m[h] = v
	}
	if w := connect(e, tk); w.Code == http.StatusOK {
		t.Fatal("a revoked session must not be resumed through a ticket")
	}
	// 票据与会话不匹配
	tk, _ = issue(t, e, "tok-s3")
	for h, v := range store.m {
		v.SessionID = "other"
		store.m[h] = v
	}
	if w := connect(e, tk); w.Code != http.StatusUnauthorized {
		t.Fatalf("session mismatch: %d", w.Code)
	}
}

// TestPgTicketStoreOneShotAndExpiry 在真实 PostgreSQL 上验证原子删除（并发只有一个兑现成功）与过期。
func TestPgTicketStoreOneShotAndExpiry(t *testing.T) {
	dsn := os.Getenv("MATRIX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set MATRIX_TEST_DATABASE_URL")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	_, hash, _ := newTicket()
	schema := "wst_test_" + hash[:12]
	q := pgx.Identifier{schema}.Sanitize()
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+q); err != nil {
		t.Fatal(err)
	}
	defer admin.Exec(ctx, "DROP SCHEMA "+q+" CASCADE")
	cfg, _ := pgxpool.ParseConfig(dsn)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(ctx, `CREATE TABLE ws_tickets (ticket_hash TEXT PRIMARY KEY, user_id BIGINT NOT NULL,
		session_id TEXT NOT NULL, token_enc TEXT NOT NULL, expires_at TIMESTAMPTZ NOT NULL, created_at TIMESTAMPTZ NOT NULL DEFAULT now())`); err != nil {
		t.Fatal(err)
	}
	s := &pgTicketStore{db: db}
	if err := s.Create(ctx, Ticket{Hash: "h1", UserID: 1, SessionID: "s", TokenEnc: "e", ExpiresAt: time.Now().Add(30 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	var wins int
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if tk, err := s.Redeem(ctx, "h1"); err == nil && tk != nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("exactly one concurrent redemption may succeed, got %d", wins)
	}
	_ = s.Create(ctx, Ticket{Hash: "h2", UserID: 1, SessionID: "s", TokenEnc: "e", ExpiresAt: time.Now().Add(-time.Second)})
	if tk, err := s.Redeem(ctx, "h2"); err != nil || tk != nil {
		t.Fatalf("expired ticket must not redeem: %v %v", tk, err)
	}
	var n int
	_ = db.QueryRow(ctx, `SELECT count(*) FROM ws_tickets`).Scan(&n)
	if n != 0 {
		t.Fatalf("redeemed / expired tickets must be deleted, %d left", n)
	}
}
