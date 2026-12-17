package bastion

// complete_postgres_test.go：v1.34 补完功能在真实 PostgreSQL 上的验收（需 MATRIX_TEST_DATABASE_URL）：
// 非交互执行审批兑现（本人 / 命令哈希 / 只能一次）、
// 登录审批去重。

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const approvalTicketsDDL = `CREATE TABLE IF NOT EXISTS approval_tickets (
    id BIGSERIAL PRIMARY KEY, type TEXT NOT NULL, title TEXT NOT NULL, env TEXT NOT NULL DEFAULT '',
    reason TEXT NOT NULL DEFAULT '', payload JSONB NOT NULL DEFAULT '{}'::jsonb, status TEXT NOT NULL DEFAULT 'pending',
    applicant_id BIGINT NOT NULL, applicant_name TEXT NOT NULL DEFAULT '', approver_id BIGINT,
    approver_name TEXT NOT NULL DEFAULT '', comment TEXT NOT NULL DEFAULT '', result JSONB, error TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(), updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_at TIMESTAMPTZ, executed_at TIMESTAMPTZ)`

func completeTestModule(t *testing.T) (*Module, *pgxpool.Pool) {
	t.Helper()
	db := bastionTestDB(t)
	if _, err := db.Exec(context.Background(), approvalTicketsDDL); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := New()
	m.d = &app.Deps{DB: db, Logger: log, Approval: approval.New(&approval.PgRepo{DB: db}, nil, log)}
	gin.SetMode(gin.TestMode)
	m.Register(gin.New().Group("/api/v1"), m.d)
	return m, db
}

func principal(id int64, perms ...string) *rbac.Principal {
	return &rbac.Principal{UserID: id, Username: "u" + itoa(id), Permissions: perms}
}

func ginCtx(p *rbac.Principal, method, target, body string) (*gin.Context, *httptest.ResponseRecorder) {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(method, target, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	if p != nil {
		rbac.SetPrincipal(c, p)
	}
	return c, w
}

func httpStatus(err error) int {
	var he *httpx.Error
	if errors.As(err, &he) {
		return he.Status
	}
	return 0
}

func TestLegacyQueryTokenRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	t.Setenv("MATRIX_BASTION_WS_ACCESS_TOKEN", "")
	c, w := ginCtx(nil, http.MethodGet, "/api/v1/bastion/sessions/ssh/ws?access_token=abc", "")
	if !rejectLegacyQueryToken(c) || w.Code != http.StatusUnauthorized {
		t.Fatalf("?access_token= on a WebSocket must be refused: %d", w.Code)
	}
	c, _ = ginCtx(nil, http.MethodGet, "/api/v1/bastion/sessions/ssh/ws", "")
	c.Request.Header.Set("Authorization", "Bearer x") // 平台票据兑现后的请求
	if rejectLegacyQueryToken(c) {
		t.Fatal("ticket-authenticated requests must pass")
	}
	t.Setenv("MATRIX_BASTION_WS_ACCESS_TOKEN", "true")
	c, _ = ginCtx(nil, http.MethodGet, "/api/v1/bastion/sessions/ssh/ws?access_token=abc", "")
	if rejectLegacyQueryToken(c) {
		t.Fatal("compat switch must allow the legacy token")
	}
}

func TestPostgresExecApprovalRedeem(t *testing.T) {
	m, db := completeTestModule(t)
	ctx := context.Background()
	owner := principal(11, PermConnect)
	other := principal(12, PermConnect)
	asset := &Asset{ID: 5, Name: "web-1", Env: "prod"}
	acc := &Account{ID: 9, Username: "deploy"}
	const cmd = "systemctl restart nginx"

	id, err := m.submitExecApproval(ctx, owner, asset, acc, 0, cmd, cmd, 3, "restart")
	if err != nil || id == 0 {
		t.Fatalf("submit: %d %v", id, err)
	}
	if err := m.verifyExecApproval(ctx, owner, id, asset.ID, acc.ID, cmd); httpStatus(err) != http.StatusConflict {
		t.Fatalf("pending ticket must not be redeemable: %v", err)
	}
	if _, err := db.Exec(ctx, `UPDATE approval_tickets SET status='executed', approver_name='lead' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if err := m.verifyExecApproval(ctx, other, id, asset.ID, acc.ID, cmd); err == nil {
		t.Fatal("another user must not redeem the ticket")
	}
	if err := m.verifyExecApproval(ctx, owner, id, asset.ID, acc.ID, cmd+" ; rm -rf /"); httpStatus(err) != http.StatusBadRequest {
		t.Fatalf("a different command (hash mismatch) must be refused: %v", err)
	}
	if err := m.verifyExecApproval(ctx, owner, id, asset.ID, acc.ID+1, cmd); httpStatus(err) != http.StatusBadRequest {
		t.Fatalf("a different account must be refused: %v", err)
	}
	if err := m.verifyExecApproval(ctx, owner, id, asset.ID, acc.ID, "  "+cmd+"\n"); err != nil {
		t.Fatalf("surrounding whitespace is not a different command: %v", err)
	}
	if err := m.claimExecApproval(ctx, id, owner.UserID, 77); err != nil {
		t.Fatalf("first claim: %v", err)
	}
	if err := m.claimExecApproval(ctx, id, owner.UserID, 78); httpStatus(err) != http.StatusConflict {
		t.Fatalf("second claim must fail: %v", err)
	}
	if err := m.verifyExecApproval(ctx, owner, id, asset.ID, acc.ID, cmd); httpStatus(err) != http.StatusConflict {
		t.Fatalf("a used ticket must not verify again: %v", err)
	}
	var sid int64
	_ = db.QueryRow(ctx, `SELECT session_id FROM bastion_exec_approvals WHERE ticket_id=$1`, id).Scan(&sid)
	if sid != 77 {
		t.Fatalf("redeeming session not recorded: %d", sid)
	}
	// 交互式终端提交的普通命令审批单（无 mode=exec）不能被非交互执行兑现
	t2, err := m.d.Approval.CreateOwned(ctx, owner, approval.CreateInput{Type: CommandApprovalType, Title: "t", Env: "prod",
		Payload: commandApprovalPayload{AssetID: asset.ID, Command: cmd}})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = db.Exec(ctx, `UPDATE approval_tickets SET status='approved' WHERE id=$1`, t2.ID)
	if err := m.verifyExecApproval(ctx, owner, t2.ID, asset.ID, acc.ID, cmd); httpStatus(err) != http.StatusBadRequest {
		t.Fatalf("interactive approval must not be redeemable by exec: %v", err)
	}
}

func TestPostgresLoginApprovalDedup(t *testing.T) {
	m, db := completeTestModule(t)
	ctx := context.Background()
	var assetID int64
	if err := db.QueryRow(ctx, `INSERT INTO bastion_assets (name,host,port,protocol,env) VALUES ('db-1','10.0.0.1',22,'ssh','prod') RETURNING id`).Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	p := principal(21, PermConnect)
	hit := &LoginACL{ID: 4, Name: "夜间需审批", Action: "review"}
	count := func() int {
		var n int
		_ = db.QueryRow(ctx, `SELECT count(*) FROM approval_tickets WHERE type=$1`, LoginApprovalType).Scan(&n)
		return n
	}
	msg1, err := m.reviewLogin(ctx, p, hit, assetID, "root")
	if err != nil || !strings.Contains(msg1, "已提交审批单") {
		t.Fatalf("first attempt: %q %v", msg1, err)
	}
	msg2, err := m.reviewLogin(ctx, p, hit, assetID, "root")
	if err != nil || !strings.Contains(msg2, "仍在等待处理") || count() != 1 {
		t.Fatalf("retry must reuse the pending ticket: %q %v (tickets=%d)", msg2, err, count())
	}
	// 并发重试也只产生一张
	done := make(chan struct{}, 4)
	for i := 0; i < 4; i++ {
		go func() { _, _ = m.reviewLogin(ctx, p, hit, assetID, "root"); done <- struct{}{} }()
	}
	for i := 0; i < 4; i++ {
		<-done
	}
	if count() != 1 {
		t.Fatalf("concurrent retries created duplicates: %d", count())
	}
	// 其他账号 / 用户各自一张
	if _, err := m.reviewLogin(ctx, p, hit, assetID, "admin"); err != nil || count() != 2 {
		t.Fatalf("another account must get its own ticket (tickets=%d, %v)", count(), err)
	}
	// 被拒绝后可以重新提交
	_, _ = db.Exec(ctx, `UPDATE approval_tickets SET status='rejected' WHERE type=$1`, LoginApprovalType)
	if msg, err := m.reviewLogin(ctx, p, hit, assetID, "root"); err != nil || !strings.Contains(msg, "已提交审批单") || count() != 3 {
		t.Fatalf("after rejection a new ticket is allowed: %q %v (tickets=%d)", msg, err, count())
	}
}
