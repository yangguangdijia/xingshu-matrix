package bastion

// exec_api.go：供 Warden / 自动化调用的非交互执行接口。
//
//	POST /bastion/exec                    bastion:connect（会话登录或 API Token / 服务账号均可）
//	GET  /bastion/exec/approvals/:id      bastion:connect（查询本人提交的执行审批单状态）
//	MCP 工具 bastion_exec                  bastion:connect + 资产授权
//
// 执行全部复用 RemoteExec：资产授权、环境范围、登录 ACL、命令过滤、输出脱敏与 256 KiB 截断、
// 会话录像与命令审计、退出码。命中 approve 规则时提交命令审批单（bastion.command），
// 审批通过后携带 approval_ticket_id 用同一资产 / 账号 / 命令重新调用，审批单只能兑现一次。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/ai"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

// execApprovalPayload 是非交互执行提交的命令审批单内容（在 commandApprovalPayload 基础上增加账号与命令摘要）。
type execApprovalPayload struct {
	commandApprovalPayload
	AccountID     int64  `json:"account_id"`
	Account       string `json:"account"`
	Mode          string `json:"mode"` // "exec"
	CommandSHA256 string `json:"command_sha256"`
}

func commandDigest(cmd string) string {
	h := sha256.Sum256([]byte(strings.TrimSpace(cmd)))
	return hex.EncodeToString(h[:])
}

func (m *Module) submitExecApproval(ctx context.Context, p *rbac.Principal, asset *Asset, acc *Account, sessionID int64, rawCmd, shownCmd string, ruleID int64, rule string) (int64, error) {
	if m.d.Approval == nil {
		return 0, httpx.Conflict("approval service is unavailable")
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	t, err := m.d.Approval.CreateOwned(cctx, p, approval.CreateInput{
		Type:   CommandApprovalType,
		Title:  fmt.Sprintf("堡垒机命令审批（远程执行）：%s", asset.Name),
		Env:    asset.Env,
		Reason: shownCmd,
		Payload: execApprovalPayload{
			commandApprovalPayload: commandApprovalPayload{SessionID: sessionID, AssetID: asset.ID, Asset: asset.Name, Command: shownCmd, RuleID: ruleID, Rule: rule},
			AccountID:              acc.ID, Account: acc.Username, Mode: "exec", CommandSHA256: commandDigest(rawCmd),
		},
	})
	if err != nil {
		return 0, err
	}
	return t.ID, nil
}

// checkExecApprovalTicket verifies that ticket t authorizes running cmd as acc on asset for p.
func checkExecApprovalTicket(t *approval.Ticket, p *rbac.Principal, assetID, accountID int64, cmd string) error {
	if t.Type != CommandApprovalType {
		return httpx.Validation("approval ticket is not a bastion command approval")
	}
	if t.ApplicantID != p.UserID {
		return httpx.Forbidden("approval ticket belongs to another user")
	}
	var pl execApprovalPayload
	if err := t.DecodePayload(&pl); err != nil || pl.Mode != "exec" {
		return httpx.Validation("approval ticket was not submitted by remote exec")
	}
	if pl.AssetID != assetID || pl.AccountID != accountID || pl.CommandSHA256 != commandDigest(cmd) {
		return httpx.Validation("approval ticket does not match this asset, account and command")
	}
	switch t.Status {
	case approval.StatusApproved, approval.StatusExecuted:
		return nil
	case approval.StatusPending:
		return httpx.Conflict(fmt.Sprintf("approval ticket #%d is still pending", t.ID))
	}
	return httpx.Conflict(fmt.Sprintf("approval ticket #%d was not approved (%s)", t.ID, t.Status))
}

// verifyExecApproval 校验审批单可用于本次执行（本人、同资产 / 账号 / 命令哈希、已通过、未兑现），不消耗它。
func (m *Module) verifyExecApproval(ctx context.Context, p *rbac.Principal, id, assetID, accountID int64, cmd string) error {
	if m.d.Approval == nil {
		return httpx.Conflict("approval service is unavailable")
	}
	t, err := m.d.Approval.Get(ctx, p, id)
	if err != nil {
		return err
	}
	if err := checkExecApprovalTicket(t, p, assetID, accountID, cmd); err != nil {
		return err
	}
	var used bool
	if err := m.d.DB.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM bastion_exec_approvals WHERE ticket_id=$1)`, id).Scan(&used); err != nil {
		return err
	}
	if used {
		return httpx.Conflict(fmt.Sprintf("approval ticket #%d has already been used", id))
	}
	return nil
}

// claimExecApproval 原子地兑现审批单（只能一次），在真正执行前调用；sessionID 记录兑现它的会话。
func (m *Module) claimExecApproval(ctx context.Context, id, userID, sessionID int64) error {
	tag, err := m.d.DB.Exec(ctx, `INSERT INTO bastion_exec_approvals (ticket_id,user_id,session_id) VALUES ($1,$2,$3) ON CONFLICT DO NOTHING`, id, userID, sessionID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return httpx.Conflict(fmt.Sprintf("approval ticket #%d has already been used", id))
	}
	return nil
}

type execIn struct {
	AssetID          int64  `json:"asset_id"`
	AccountID        int64  `json:"account_id"`
	Command          string `json:"command"`
	TimeoutSeconds   int    `json:"timeout_seconds"`
	Reason           string `json:"reason"`
	ApprovalTicketID int64  `json:"approval_ticket_id"`
}

func (in execIn) request() (app.RemoteExecRequest, error) {
	if in.AssetID <= 0 {
		return app.RemoteExecRequest{}, httpx.Validation("asset_id is required")
	}
	if in.TimeoutSeconds < 0 || in.TimeoutSeconds > int(remoteExecMaxTimeout/time.Second) {
		return app.RemoteExecRequest{}, httpx.Validation("timeout_seconds must be 0-1800")
	}
	return app.RemoteExecRequest{AssetID: in.AssetID, AccountID: in.AccountID, Command: in.Command,
		Timeout: time.Duration(in.TimeoutSeconds) * time.Second, Reason: in.Reason,
		RequestApproval: true, ApprovalTicketID: in.ApprovalTicketID}, nil
}

func execResponse(r app.RemoteExecResult) gin.H {
	status := "ok"
	switch {
	case r.ApprovalStatus == "pending":
		status = "pending_approval"
	case r.Blocked != "":
		status = "blocked"
	}
	out := gin.H{"status": status, "session_id": r.SessionID, "exit_code": r.ExitCode, "output": r.Output,
		"truncated": r.Truncated, "blocked": r.Blocked, "duration_ms": r.Duration.Milliseconds()}
	if r.ApprovalTicketID > 0 {
		out["approval_ticket_id"], out["approval_status"] = r.ApprovalTicketID, r.ApprovalStatus
	}
	if status != "ok" {
		out["exit_code"] = nil
	}
	return out
}

func (m *Module) execHTTP(c *gin.Context) {
	var in execIn
	if err := c.ShouldBindJSON(&in); err != nil {
		httpx.Fail(c, httpx.Validation("invalid request body"))
		return
	}
	req, err := in.request()
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	audit.SetResource(c, "bastion_asset", itoa(in.AssetID))
	res, err := m.RemoteExec(c.Request.Context(), rbac.PrincipalFrom(c), req)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ok(c, execResponse(res))
}

func (m *Module) execApprovalStatus(c *gin.Context) {
	id, okk := httpx.ParamID(c, "id")
	if !okk {
		return
	}
	if m.d.Approval == nil {
		httpx.Fail(c, httpx.Conflict("approval service is unavailable"))
		return
	}
	p := rbac.PrincipalFrom(c)
	t, err := m.d.Approval.Get(c, p, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if t.Type != CommandApprovalType || t.ApplicantID != p.UserID {
		httpx.Fail(c, httpx.NotFound("not found"))
		return
	}
	var used bool
	_ = m.d.DB.QueryRow(c, `SELECT EXISTS(SELECT 1 FROM bastion_exec_approvals WHERE ticket_id=$1)`, id).Scan(&used)
	ok(c, gin.H{"id": t.ID, "status": t.Status, "approver": t.ApproverName, "comment": t.Comment, "used": used})
}

const bastionExecSchema = `{"type":"object","required":["asset_id","command"],"properties":{
 "asset_id":{"type":"integer","description":"堡垒机资产 ID（SSH 资产）"},
 "account_id":{"type":"integer","description":"系统账号 ID；不填则用调用者在该资产上有授权的默认账号"},
 "command":{"type":"string","description":"要执行的命令（非交互，无 PTY，最长 16 KiB）"},
 "timeout_seconds":{"type":"integer","description":"超时秒数，默认 300，最大 1800"},
 "reason":{"type":"string","description":"执行原因，写入会话记录"},
 "approval_ticket_id":{"type":"integer","description":"命中需审批规则时，审批通过后带上之前返回的审批单号重新调用"}}}`

func (m *Module) registerAITools(reg *ai.ToolRegistry) {
	if reg == nil {
		return
	}
	if _, exists := reg.Get("bastion_exec"); exists {
		return
	}
	reg.MustRegister(ai.Tool{
		Name: "bastion_exec", Module: "bastion", Permission: PermConnect, RequiresConfirmation: true,
		Description: "通过堡垒机在已授权的 SSH 资产上以托管系统账号非交互执行一条命令，返回退出码与输出（已脱敏，最多 256 KiB）。" +
			"受资产授权、登录 ACL 与命令过滤约束：禁止的命令返回 blocked；需审批的命令返回 pending_approval 与审批单号，审批通过后带 approval_ticket_id 重试。每次执行都有会话录像与命令审计。" +
			"AI 对话与外部 MCP 调用都需在平台内确认后才会执行。",
		Parameters: json.RawMessage(bastionExecSchema),
		Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var in execIn
			if err := json.Unmarshal(args, &in); err != nil {
				return nil, httpx.Validation("invalid arguments")
			}
			req, err := in.request()
			if err != nil {
				return nil, err
			}
			res, err := m.RemoteExec(ctx, rbac.FromContext(ctx), req)
			if err != nil {
				return nil, err
			}
			return execResponse(res), nil
		},
	})
}
