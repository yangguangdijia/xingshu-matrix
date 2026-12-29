// Package hosts implements host inventory and the matrix-agent channel:
// enrolment tokens, a JSON-over-WebSocket agent hub (see ./proto), facts &
// heartbeats, remote command execution (single / batch, SSE streaming) and
// small file push. Production executions are gated by approval ("hosts.exec").
package hosts

import (
	"context"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/ai"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/apidoc"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/modules/hosts/proto"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/tunnel"
)

//go:embed migrations/*.sql
var migFS embed.FS

const (
	TypeExec     = "hosts.exec"
	TypeFilePush = "hosts.file_push"

	permRead     = "host:read"
	permWrite    = "host:write"
	permExec     = "host:exec"
	permDiagnose = "host:diagnose"

	defaultTimeout = 60
	maxTimeout     = 3600
	maxBatchHosts  = 200

	sweepInterval = 60 * time.Second
)

type Module struct {
	d   *app.Deps
	st  *store
	hub *Hub
	log *slog.Logger

	relayOn  bool   // owner registry configured (DB + Crypto available)
	selfAddr string // this replica's relay base URL, "" without MATRIX_POD_IP
}

func New() *Module { return &Module{} }

func (m *Module) Name() string { return "hosts" }

func (m *Module) Migrations() fs.FS { sub, _ := fs.Sub(migFS, "migrations"); return sub }

func (m *Module) Permissions() []rbac.Permission {
	return []rbac.Permission{
		rbac.P("hosts", "host", rbac.ActionRead, "查看主机、事实信息与执行记录"),
		rbac.P("hosts", "host", rbac.ActionWrite, "管理主机与 Agent 注册令牌"),
		rbac.P("hosts", "host", rbac.ActionExec, "在主机上执行命令、推送文件"),
		rbac.P("hosts", "host", "diagnose", "运行平台固定的只读主机诊断采集"),
	}
}

func (m *Module) Register(r *gin.RouterGroup, d *app.Deps) {
	m.d, m.log = d, d.Logger
	if m.log == nil {
		m.log = slog.Default()
	}
	m.st = &store{db: d.DB}
	m.hub = newHub(m.st, m.log)
	m.initRelay(d)
	if d.HostDiagnostics == nil {
		d.HostDiagnostics = m
	}
	if d.HostDiagnosticInspector == nil {
		d.HostDiagnosticInspector = m
	}
	m.mount(r, d.Public)

	d.Approval.MustRegister(approval.TypeSpec{
		Type: TypeExec, Module: "hosts", Description: "在主机上执行命令", CreatePermission: permExec,
		Timeout: maxTimeout*time.Second + time.Minute, SanitizePayload: sanitizeExecApprovalPayload, Handler: approval.HandlerFunc(m.onExecApproved),
	})
	d.Approval.MustRegister(approval.TypeSpec{
		Type: TypeFilePush, Module: "hosts", Description: "向主机推送文件", CreatePermission: permExec,
		SanitizePayload: sanitizeFileApprovalPayload, Handler: approval.HandlerFunc(m.onFileApproved),
	})
	m.registerAITools(d.AITools)
}

func (m *Module) mount(r, public *gin.RouterGroup) {
	g := r.Group("/hosts")
	d.APIDoc.Handle(g, http.MethodGet, "", apidoc.Op{
		Stability: apidoc.Stable, Resp: httpx.PageResult[Host]{}, NonNullItems: true, Errors: []int{500},
		Params: apidoc.PageParams(apidoc.Query("env", "string"), apidoc.Query("keyword", "string"), apidoc.Query("online", "boolean")),
	}, rbac.RequirePerm(permRead), m.listHosts)
	g.POST("", rbac.RequirePerm(permWrite), m.createHost)
	g.POST("/batch-exec", rbac.RequirePerm(permExec), m.batchExec)
	g.GET("/enroll-tokens", rbac.RequirePerm(permWrite), m.listTokens)
	g.POST("/enroll-tokens", rbac.RequirePerm(permWrite), m.createToken)
	g.DELETE("/enroll-tokens/:id", rbac.RequirePerm(permWrite), m.deleteToken)
	g.GET("/tasks", rbac.RequirePerm(permRead), m.listBatchTasks)
	g.GET("/tasks/:id", rbac.RequirePerm(permRead), m.getTask)
	g.GET("/tasks/:id/stream", rbac.RequirePerm(permRead), m.streamTask)
	g.GET("/:id", rbac.RequirePerm(permRead), m.getHost)
	g.PUT("/:id", rbac.RequirePerm(permWrite), m.updateHost)
	g.DELETE("/:id", rbac.RequirePerm(permWrite), m.deleteHost)
	g.GET("/:id/tasks", rbac.RequirePerm(permRead), m.listHostTasks)
	g.POST("/:id/exec", rbac.RequirePerm(permExec), m.exec)
	g.POST("/:id/files", rbac.RequirePerm(permExec), m.pushFile)
	if public != nil {
		public.GET("/agent/ws", m.hub.ServeWS)
		public.POST(relayPath, m.hub.ServeRelay)
	}
}

// initRelay enables multi-replica routing of host agent tasks. Without a DB or
// cipher the hub stays single-replica (local connections only).
func (m *Module) initRelay(d *app.Deps) {
	if d.DB == nil || d.Crypto == nil {
		return
	}
	listen := ""
	if d.Cfg != nil {
		listen = d.Cfg.Server.Listen
	}
	selfAddr := tunnel.SelfAddrFromEnv(listen)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	key, err := hostsRelayKey(ctx, d.DB, d.Crypto)
	if err != nil {
		m.log.Error("host agent relay key unavailable; cross-replica forwarding disabled", "err", err)
		key = nil
	}
	m.hub.configureRelay(pgOwnerRegistry{db: d.DB}, selfAddr, key)
	m.relayOn, m.selfAddr = true, m.hub.relay.selfAddr
	if selfAddr == "" {
		m.log.Warn("MATRIX_POD_IP is not set; peer replicas cannot forward host agent tasks to agents connected here")
	}
}

func (m *Module) Start(ctx context.Context, d *app.Deps) error {
	if !m.relayOn {
		// Single-instance hub: no agent is connected to us yet.
		if err := m.st.resetOnline(ctx); err != nil {
			return fmt.Errorf("hosts: reset online: %w", err)
		}
		go func() { <-ctx.Done(); m.hub.Close() }()
		return nil
	}
	// Multi-replica: keep hosts whose agent holds a fresh claim on another replica.
	if err := m.st.resetOnlineAtStart(ctx, m.selfAddr); err != nil {
		return fmt.Errorf("hosts: reset online: %w", err)
	}
	go func() {
		t := time.NewTicker(sweepInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				m.hub.Close()
				return
			case <-t.C:
				sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
				if err := m.st.sweep(sctx); err != nil {
					m.log.Warn("host agent sweep failed", "err", err)
				}
				cancel()
			}
		}
	}()
	return nil
}

// ---- execution service -------------------------------------------------------

type execRequest struct {
	HostIDs    []int64 `json:"host_ids"`
	Command    string  `json:"command"`
	TimeoutSec int     `json:"timeout_sec"`
}

type fileRequest struct {
	HostID        int64  `json:"host_id"`
	Path          string `json:"path"`
	ContentBase64 string `json:"content_base64"`
	Mode          uint32 `json:"mode"`
}

type execApprovalPayload struct {
	Env              string  `json:"env"`
	HostIDs          []int64 `json:"host_ids"`
	EncryptedCommand string  `json:"encrypted_command,omitempty"`
	CommandRedacted  bool    `json:"command_redacted,omitempty"`
	TimeoutSec       int     `json:"timeout_sec"`
}

type fileApprovalPayload struct {
	Env              string `json:"env"`
	HostID           int64  `json:"host_id"`
	Path             string `json:"path"`
	EncryptedContent string `json:"encrypted_content,omitempty"`
	ContentRedacted  bool   `json:"content_redacted,omitempty"`
	Mode             uint32 `json:"mode"`
}

func execApprovalAAD(env string, hostIDs []int64) []byte {
	ids, _ := json.Marshal(hostIDs)
	return []byte(fmt.Sprintf("hosts:exec:%s:%s", env, ids))
}

func fileApprovalAAD(payload *fileApprovalPayload) []byte {
	return []byte(fmt.Sprintf("hosts:file:%s:%d:%s", payload.Env, payload.HostID, payload.Path))
}

func (m *Module) encryptExecApproval(env string, req execRequest) (execApprovalPayload, error) {
	payload := execApprovalPayload{Env: env, HostIDs: append([]int64(nil), req.HostIDs...), TimeoutSec: normTimeout(req.TimeoutSec)}
	if m == nil || m.d == nil || m.d.Crypto == nil {
		return payload, httpx.NewError(http.StatusServiceUnavailable, httpx.CodeUnavailable, "主机命令审批加密服务不可用，执行已拒绝")
	}
	encrypted, err := m.d.Crypto.EncryptBytes([]byte(req.Command), execApprovalAAD(env, payload.HostIDs))
	if err != nil {
		return payload, httpx.Internal(err)
	}
	payload.EncryptedCommand = encrypted
	return payload, nil
}

func (m *Module) decryptExecApproval(payload *execApprovalPayload) (string, error) {
	if payload == nil || payload.EncryptedCommand == "" || m == nil || m.d == nil || m.d.Crypto == nil {
		return "", httpx.NewError(http.StatusServiceUnavailable, httpx.CodeUnavailable, "主机命令审批数据不可解密，执行已拒绝")
	}
	plain, err := m.d.Crypto.DecryptBytes(payload.EncryptedCommand, execApprovalAAD(payload.Env, payload.HostIDs))
	if err != nil {
		return "", httpx.Conflict("主机命令审批数据校验失败，执行已拒绝")
	}
	return string(plain), nil
}

func sanitizeExecApprovalPayload(raw json.RawMessage) json.RawMessage {
	var payload execApprovalPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return json.RawMessage(`{}`)
	}
	payload.EncryptedCommand = ""
	payload.CommandRedacted = true
	safe, err := json.Marshal(payload)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return safe
}

func sanitizeFileApprovalPayload(raw json.RawMessage) json.RawMessage {
	var payload fileApprovalPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return json.RawMessage(`{}`)
	}
	payload.EncryptedContent = ""
	payload.ContentRedacted = true
	safe, err := json.Marshal(payload)
	if err != nil {
		return json.RawMessage(`{}`)
	}
	return safe
}

func normTimeout(t int) int {
	if t <= 0 {
		return defaultTimeout
	}
	if t > maxTimeout {
		return maxTimeout
	}
	return t
}

// startExec creates one task per host and dispatches it. Offline hosts get a failed task.
func (m *Module) startExec(ctx context.Context, req execRequest, by string, ticketID *int64, batchID string) ([]*Task, error) {
	req.TimeoutSec = normTimeout(req.TimeoutSec)
	tasks := make([]*Task, 0, len(req.HostIDs))
	for _, hid := range req.HostIDs {
		t := &Task{HostID: hid, Kind: "exec", BatchID: batchID, Command: req.Command, TimeoutSec: req.TimeoutSec, TriggeredBy: by, TicketID: ticketID}
		if err := m.st.createTask(ctx, t); err != nil {
			return tasks, err
		}
		err := m.hub.Dispatch(hid, t.ID, proto.TypeExec, proto.Exec{TaskID: t.ID, Command: req.Command, TimeoutSec: req.TimeoutSec}, time.Duration(req.TimeoutSec)*time.Second)
		if err != nil {
			_ = m.st.finishTask(ctx, t.ID, StatusFailed, nil, "", err.Error())
			t.Status, t.Error = StatusFailed, err.Error()
		}
		tasks = append(tasks, t)
	}
	return tasks, nil
}

func (m *Module) startFilePush(ctx context.Context, req fileRequest, by string, ticketID *int64) (*Task, error) {
	t := &Task{HostID: req.HostID, Kind: "file_push", Command: req.Path, TimeoutSec: 60, TriggeredBy: by, TicketID: ticketID}
	if err := m.st.createTask(ctx, t); err != nil {
		return nil, err
	}
	err := m.hub.Dispatch(req.HostID, t.ID, proto.TypeFilePush, proto.FilePush{TaskID: t.ID, Path: req.Path, ContentBase64: req.ContentBase64, Mode: req.Mode}, time.Minute)
	if err != nil {
		_ = m.st.finishTask(ctx, t.ID, StatusFailed, nil, "", err.Error())
		t.Status, t.Error = StatusFailed, err.Error()
	}
	return t, nil
}

// waitAll waits for tasks and reloads their final rows.
func (m *Module) waitAll(ctx context.Context, tasks []*Task) []*Task {
	out := make([]*Task, 0, len(tasks))
	for _, t := range tasks {
		_ = m.hub.Wait(ctx, t.ID)
		if ft, err := m.st.getTask(context.Background(), t.ID); err == nil {
			t = ft
		}
		out = append(out, t)
	}
	return out
}

func (m *Module) onExecApproved(ctx context.Context, t *approval.Ticket) (any, error) {
	var payload execApprovalPayload
	if err := t.DecodePayload(&payload); err != nil {
		return nil, err
	}
	if payload.Env != t.Env || len(payload.HostIDs) == 0 || len(payload.HostIDs) > maxBatchHosts {
		return nil, httpx.Conflict("host approval target is invalid or has changed")
	}
	principal, err := m.approvedApplicant(ctx, t, permExec, t.Env)
	if err != nil {
		return nil, err
	}
	for _, hostID := range payload.HostIDs {
		host, err := m.st.getHost(ctx, hostID)
		if err != nil {
			return nil, err
		}
		if host.Env != t.Env || !principal.CanEnv(host.Env) {
			return nil, httpx.Forbidden("approval host environment changed")
		}
	}
	command, err := m.decryptExecApproval(&payload)
	if err != nil {
		return nil, err
	}
	req := execRequest{HostIDs: payload.HostIDs, Command: command, TimeoutSec: normTimeout(payload.TimeoutSec)}
	id := t.ID
	tasks, err := m.startExec(ctx, req, t.ApplicantName, &id, fmt.Sprintf("ticket-%d", t.ID))
	if err != nil {
		return nil, err
	}
	return summarize(m.waitAll(ctx, tasks), 4096), nil
}

func (m *Module) onFileApproved(ctx context.Context, t *approval.Ticket) (any, error) {
	var payload fileApprovalPayload
	if err := t.DecodePayload(&payload); err != nil {
		return nil, err
	}
	if payload.Env != t.Env || payload.HostID < 1 || payload.Path == "" {
		return nil, httpx.Conflict("file approval target is invalid or has changed")
	}
	if _, err := m.approvedApplicant(ctx, t, permExec, t.Env); err != nil {
		return nil, err
	}
	host, err := m.st.getHost(ctx, payload.HostID)
	if err != nil {
		return nil, err
	}
	if host.Env != t.Env {
		return nil, httpx.Forbidden("approval host environment changed")
	}
	if payload.EncryptedContent == "" || m.d == nil || m.d.Crypto == nil {
		return nil, httpx.NewError(http.StatusServiceUnavailable, httpx.CodeUnavailable, "文件审批数据不可解密，推送已拒绝")
	}
	content, err := m.d.Crypto.DecryptBytes(payload.EncryptedContent, fileApprovalAAD(&payload))
	if err != nil {
		return nil, httpx.Conflict("文件审批数据校验失败，推送已拒绝")
	}
	req := fileRequest{HostID: payload.HostID, Path: payload.Path, ContentBase64: base64.StdEncoding.EncodeToString(content), Mode: payload.Mode}
	id := t.ID
	task, err := m.startFilePush(ctx, req, t.ApplicantName, &id)
	if err != nil {
		return nil, err
	}
	return summarize(m.waitAll(ctx, []*Task{task}), 1024), nil
}

func (m *Module) approvedApplicant(ctx context.Context, ticket *approval.Ticket, permission, env string) (*rbac.Principal, error) {
	if m == nil || m.d == nil || m.d.RBAC == nil || ticket == nil || ticket.ApplicantID < 1 {
		return nil, httpx.Conflict("RBAC service unavailable")
	}
	_, permissions, envScope, err := m.d.RBAC.UserAccess(ctx, ticket.ApplicantID)
	if err != nil {
		return nil, err
	}
	principal := &rbac.Principal{UserID: ticket.ApplicantID, Username: ticket.ApplicantName, Permissions: permissions, EnvScope: envScope}
	if !principal.Can(permission) || !principal.CanEnv(env) {
		return nil, httpx.Forbidden("applicant permission or environment scope was revoked")
	}
	return principal, nil
}

type taskSummary struct {
	TaskID   int64  `json:"task_id"`
	HostID   int64  `json:"host_id"`
	Status   string `json:"status"`
	ExitCode *int   `json:"exit_code"`
	Output   string `json:"output"`
	Error    string `json:"error,omitempty"`
}

func summarize(ts []*Task, maxOut int) []taskSummary {
	out := make([]taskSummary, 0, len(ts))
	for _, t := range ts {
		o := t.Output
		if len(o) > maxOut {
			o = o[len(o)-maxOut:] // keep the tail, usually most relevant
		}
		out = append(out, taskSummary{t.ID, t.HostID, t.Status, t.ExitCode, o, t.Error})
	}
	return out
}

// gateGroups checks env scope and opens approval tickets per environment.
// It returns the hosts allowed to run now and the pending tickets.
func (m *Module) gateGroups(ctx context.Context, p *rbac.Principal, hosts []Host, req execRequest) (now []int64, pending []*approval.Ticket, err error) {
	if m.d.Approval == nil {
		return nil, nil, httpx.NewError(http.StatusServiceUnavailable, httpx.CodeUnavailable, "审批服务不可用，批量执行已拒绝")
	}
	byEnv := map[string][]int64{}
	var order []string
	for _, h := range hosts {
		if _, ok := byEnv[h.Env]; !ok {
			order = append(order, h.Env)
		}
		byEnv[h.Env] = append(byEnv[h.Env], h.ID)
	}
	for _, env := range order {
		ids := byEnv[env]
		payload, err := m.encryptExecApproval(env, execRequest{HostIDs: ids, Command: req.Command, TimeoutSec: req.TimeoutSec})
		if err != nil {
			return nil, nil, err
		}
		t, isPending, err := m.d.Approval.Gate(ctx, p, approval.CreateInput{
			Type: TypeExec, Env: env, Payload: payload,
			Title: fmt.Sprintf("在 %d 台 %s 主机执行命令", len(ids), env),
		})
		if err != nil {
			return nil, nil, err
		}
		if isPending {
			pending = append(pending, t)
		} else {
			now = append(now, ids...)
		}
	}
	return now, pending, nil
}

func trunc(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func who(p *rbac.Principal) string {
	if p == nil {
		return ""
	}
	return p.Username
}

// ---- AI tools ----------------------------------------------------------------

func (m *Module) registerAITools(reg *ai.ToolRegistry) {
	if reg == nil {
		return
	}
	reg.MustRegister(ai.Tool{
		Name: "hosts_list", Module: "hosts", Permission: permRead,
		Description: "列出受管主机（名称、IP、环境、标签、操作系统、在线状态、CPU/内存/磁盘使用率）。",
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"env":{"type":"string","description":"按环境过滤，如 prod/test"},
			"keyword":{"type":"string","description":"按名称/IP/主机名模糊匹配"},
			"online_only":{"type":"boolean"}}}`),
		Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var a struct {
				Env, Keyword string
				OnlineOnly   bool `json:"online_only"`
			}
			_ = json.Unmarshal(args, &a)
			hs, total, err := m.st.listHosts(ctx, hostFilter{Env: a.Env, Keyword: a.Keyword, OnlineOnly: a.OnlineOnly}, httpx.Page{Page: 1, Size: 100})
			if err != nil {
				return nil, err
			}
			items := make([]gin.H, 0, len(hs))
			for _, h := range hs {
				items = append(items, gin.H{"id": h.ID, "name": h.Name, "ip": h.IP, "env": h.Env, "labels": h.Labels, "online": h.Online,
					"os": strings.TrimSpace(h.Facts.Platform + " " + h.Facts.PlatformVersion), "kernel": h.Facts.Kernel,
					"cpu_cores": h.Facts.CPUCores, "cpu_percent": h.Facts.CPUPercent, "mem_percent": h.Facts.MemPercent, "disks": h.Facts.Disks})
			}
			return gin.H{"total": total, "items": items}, nil
		},
	})
	reg.MustRegister(ai.Tool{
		Name: "hosts_exec", Module: "hosts", Permission: permExec, RequiresConfirmation: true,
		Description: "在一台或多台主机上通过 /bin/sh -c 执行 shell 命令并返回输出。生产环境需要审批。",
		Parameters: json.RawMessage(`{"type":"object","required":["host_ids","command"],"properties":{
			"host_ids":{"type":"array","items":{"type":"integer"},"description":"主机 ID 列表（来自 hosts_list）"},
			"command":{"type":"string"},
			"timeout_sec":{"type":"integer","description":"超时秒数，默认 60，最大 300"}}}`),
		Handler: func(ctx context.Context, args json.RawMessage) (any, error) {
			var req execRequest
			if err := json.Unmarshal(args, &req); err != nil || len(req.HostIDs) == 0 || strings.TrimSpace(req.Command) == "" {
				return nil, httpx.Validation("host_ids and command are required")
			}
			if req.TimeoutSec <= 0 || req.TimeoutSec > 300 {
				req.TimeoutSec = min(normTimeout(req.TimeoutSec), 300)
			}
			p := rbac.FromContext(ctx)
			if p == nil {
				return nil, httpx.Unauthorized("no principal")
			}
			res, err := m.execForPrincipal(ctx, p, req, "")
			if err != nil {
				return nil, err
			}
			tasks := m.waitAll(ctx, res.Tasks)
			return gin.H{"results": summarize(tasks, 8192), "pending_approvals": res.Pending}, nil
		},
	})
}

type execResult struct {
	BatchID string             `json:"batch_id,omitempty"`
	Tasks   []*Task            `json:"tasks"`
	Pending []*approval.Ticket `json:"pending_approvals"`
}

// execForPrincipal loads the hosts, applies env scope + approval gate and starts the runnable part.
func (m *Module) execForPrincipal(ctx context.Context, p *rbac.Principal, req execRequest, batchID string) (*execResult, error) {
	req.HostIDs = uniqIDs(req.HostIDs)
	if len(req.HostIDs) > maxBatchHosts {
		return nil, httpx.Validation(fmt.Sprintf("at most %d hosts per batch", maxBatchHosts))
	}
	hosts, _, err := m.st.listHosts(ctx, hostFilter{IDs: req.HostIDs}, httpx.Page{Page: 1, Size: maxBatchHosts})
	if err != nil {
		return nil, err
	}
	if len(hosts) != len(req.HostIDs) {
		return nil, httpx.NotFound("some hosts do not exist")
	}
	for _, h := range hosts {
		if !p.CanEnv(h.Env) {
			return nil, httpx.Forbidden("environment not in your scope: " + h.Env)
		}
	}
	now, pending, err := m.gateGroups(ctx, p, hosts, req)
	if err != nil {
		return nil, err
	}
	res := &execResult{BatchID: batchID, Tasks: []*Task{}, Pending: pending}
	if len(now) > 0 {
		req.HostIDs = now
		if res.Tasks, err = m.startExec(ctx, req, who(p), nil, batchID); err != nil {
			return nil, err
		}
	}
	return res, nil
}

func uniqIDs(ids []int64) []int64 {
	seen := map[int64]bool{}
	out := ids[:0:0]
	for _, id := range ids {
		if id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
