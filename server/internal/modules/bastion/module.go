// Package bastion implements the 堡垒机 module: assets, system accounts,
// authorization rules, command filters, a WebSocket SSH terminal proxy with
// asciicast v2 recording and per-command audit, plus a guacd health probe.
package bastion

import (
	"context"
	"embed"
	"io/fs"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/apidoc"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/app"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

//go:embed migrations/*.sql
var migFS embed.FS

const (
	PermRead    = "bastion:read"
	PermManage  = "bastion:manage"
	PermConnect = "bastion:connect"
	PermRequest = "bastion:request"
	PermAudit   = "bastion:audit"
	PermKill    = "bastion:kill"
)

type Module struct {
	d         *app.Deps
	recordDir string
	guacdAddr string

	mu        sync.Mutex
	active    map[int64]*liveSession
	owner     string
	stopping  bool
	workers   sync.WaitGroup
	sessions  sync.WaitGroup
	stop      context.CancelFunc
	store     lifecycleStore
	storageID string
	// localRecording 允许录像目录不在 NFS 上，仅用于单副本部署（MATRIX_BASTION_RECORDING_MODE=local）。
	// 多副本时会话可能被不同副本接管，必须使用共享 NFS。
	localRecording bool

	// bus 跨实例会话消息（Redis pub/sub 或 PostgreSQL LISTEN/NOTIFY）；nil 表示单实例。
	bus    sessionBus
	remote remoteWatch

	// s3 非 nil 时录像在会话结束后归档到对象存储；s3Err 为配置错误（启动时记日志，不启用）。
	s3    *s3Client
	s3Err error
}

type liveSession struct {
	cancel context.CancelFunc
	ref    sessionRef
	reason string
	liveExtra
}

func New() *Module {
	dir := os.Getenv("MATRIX_RECORD_DIR")
	if dir == "" {
		dir = "./data/recordings"
	}
	ga := os.Getenv("MATRIX_GUACD_ADDR")
	if ga == "" {
		ga = "127.0.0.1:4822"
	}
	m := &Module{recordDir: dir, guacdAddr: ga, active: map[int64]*liveSession{},
		owner: newToken(), storageID: os.Getenv("MATRIX_BASTION_RECORDING_STORAGE_ID"),
		localRecording: os.Getenv("MATRIX_BASTION_RECORDING_MODE") == "local"}
	if cfg, err := s3ConfigFromEnv(nil); err != nil {
		m.s3Err = err
	} else if cfg != nil {
		m.s3, m.s3Err = newS3Client(*cfg)
	}
	return m
}

func (m *Module) Name() string { return "bastion" }

func (m *Module) Migrations() fs.FS { sub, _ := fs.Sub(migFS, "migrations"); return sub }

func (m *Module) Permissions() []rbac.Permission {
	return []rbac.Permission{
		rbac.P("bastion", "bastion", "read", "查看堡垒机资产与账号"),
		rbac.P("bastion", "bastion", "manage", "管理资产、系统账号、授权规则、命令过滤"),
		rbac.P("bastion", "bastion", "connect", "通过堡垒机连接已授权资产"),
		rbac.P("bastion", "bastion", "request", "申请 SSH 资产临时访问授权"),
		rbac.P("bastion", "bastion", "audit", "查看会话、命令审计与录像"),
		rbac.P("bastion", "bastion", "kill", "强制断开在线会话"),
	}
}

func (m *Module) Register(r *gin.RouterGroup, d *app.Deps) {
	m.d = d
	if d.RemoteExec == nil {
		d.RemoteExec = m
	}
	g := r.Group("/bastion")

	d.APIDoc.Handle(g, http.MethodGet, "/assets", apidoc.Op{
		Stability: apidoc.Stable, Resp: httpx.PageResult[Asset]{}, NonNullItems: true, Errors: []int{500},
		Params: apidoc.PageParams(apidoc.Query("q", "string"), apidoc.Query("protocol", "string"), apidoc.Query("env", "string"), apidoc.Query("node_id", "string")),
	}, rbac.RequirePerm(PermRead), m.listAssets)
	d.APIDoc.Handle(g, http.MethodPost, "/assets", apidoc.Op{
		Stability: apidoc.Internal, Req: assetIn{}, Resp: Asset{}, Status: http.StatusCreated, Errors: []int{400, 409, 500},
	}, rbac.RequirePerm(PermManage), m.createAsset)
	d.APIDoc.Handle(g, http.MethodGet, "/assets/:id", apidoc.Op{
		Stability: apidoc.Stable, Resp: Asset{}, Errors: []int{400, 404, 500},
	}, rbac.RequirePerm(PermRead), m.getAsset)
	g.PUT("/assets/:id", rbac.RequirePerm(PermManage), m.updateAsset)
	g.DELETE("/assets/:id", rbac.RequirePerm(PermManage), m.deleteAsset)

	g.GET("/accounts", rbac.RequirePerm(PermRead), m.listAccounts)
	g.POST("/accounts", rbac.RequirePerm(PermManage), m.createAccount)
	g.PUT("/accounts/:id", rbac.RequirePerm(PermManage), m.updateAccount)
	g.DELETE("/accounts/:id", rbac.RequirePerm(PermManage), m.deleteAccount)

	g.GET("/rules", rbac.RequirePerm(PermRead), m.listRules)
	g.POST("/rules", rbac.RequirePerm(PermManage), m.createRule)
	g.PUT("/rules/:id", rbac.RequirePerm(PermManage), m.updateRule)
	g.DELETE("/rules/:id", rbac.RequirePerm(PermManage), m.deleteRule)

	g.GET("/filters", rbac.RequirePerm(PermRead), m.listFilters)
	g.POST("/filters", rbac.RequirePerm(PermManage), m.createFilter)
	g.PUT("/filters/:id", rbac.RequirePerm(PermManage), m.updateFilter)
	g.DELETE("/filters/:id", rbac.RequirePerm(PermManage), m.deleteFilter)
	g.GET("/settings", rbac.RequirePerm(PermRead), m.getSettings)
	g.PUT("/settings", rbac.RequirePerm(PermManage), m.putSettings)
	g.POST("/command-filters/ai-draft", rbac.RequirePerm(PermManage), m.aiDraftFilter)

	g.GET("/mask-rules", rbac.RequirePerm(PermRead), m.listMasks)
	g.POST("/mask-rules", rbac.RequirePerm(PermManage), m.createMask)
	g.POST("/mask-rules/preview", rbac.RequirePerm(PermRead), m.previewMask)
	g.PUT("/mask-rules/:id", rbac.RequirePerm(PermManage), m.updateMask)
	g.DELETE("/mask-rules/:id", rbac.RequirePerm(PermManage), m.deleteMask)
	g.POST("/assets/:id/test", rbac.RequirePerm(PermManage), m.testAsset)

	g.GET("/my/assets", rbac.RequirePerm(PermConnect), m.myAssets)
	// Auth: the authenticated group accepts "Authorization: Bearer" or ?access_token=.
	g.GET("/sessions/ssh/ws", rbac.RequirePerm(PermConnect), m.sshWS)
	// RDP / VNC（guacd）图形会话：尚未实现，返回 501
	g.GET("/sessions/guac/ws", rbac.RequirePerm(PermConnect), m.guacWS)
	// 在线会话注册表与旁观
	g.GET("/sessions/online", rbac.RequirePerm(PermAudit), m.listOnline)
	g.GET("/sessions/:id/watch/ws", rbac.RequirePerm(PermAudit), m.watchWS)
	g.GET("/sessions/:id/watches", rbac.RequirePerm(PermAudit), m.listWatches)
	// 文件面板（绑定调用者本人的在线 SSH 会话）与文件传输审计
	g.GET("/sessions/:id/files", rbac.RequirePerm(PermConnect), m.listFiles)
	g.GET("/sessions/:id/files/download", rbac.RequirePerm(PermConnect), m.downloadFile)
	g.POST("/sessions/:id/files/upload", rbac.RequirePerm(PermConnect), m.uploadFile)
	g.POST("/sessions/:id/files/mkdir", rbac.RequirePerm(PermConnect), m.fileOp("mkdir"))
	g.POST("/sessions/:id/files/rename", rbac.RequirePerm(PermConnect), m.fileOp("rename"))
	g.POST("/sessions/:id/files/remove", rbac.RequirePerm(PermConnect), m.fileOp("remove"))
	g.GET("/file-transfers", rbac.RequirePerm(PermAudit), m.listFileTransfers)
	g.GET("/file-transfers/:id/sha256", rbac.RequirePerm(PermAudit), m.downloadTransferHash)

	g.GET("/sessions", rbac.RequirePerm(PermAudit), m.listSessions)
	g.GET("/sessions/:id", rbac.RequirePerm(PermAudit), m.getSession)
	g.GET("/sessions/:id/commands", rbac.RequirePerm(PermAudit), m.listCommands)
	g.GET("/sessions/:id/recording", rbac.RequirePerm(PermAudit), m.downloadRecording)
	g.GET("/sessions/:id/recording/url", rbac.RequirePerm(PermAudit), m.recordingURL)
	g.POST("/sessions/:id/kill", rbac.RequirePerm(PermKill), m.killSession)

	g.GET("/guacd/health", rbac.RequirePerm(PermRead), m.guacdHealth)
	// 非交互执行（API Token / 服务账号可调用，供 Warden 等自动化使用）
	g.POST("/exec", rbac.RequirePerm(PermConnect), m.execHTTP)
	g.GET("/exec/approvals/:id", rbac.RequirePerm(PermConnect), m.execApprovalStatus)
	m.registerAITools(d.AITools)
	m.registerRotation(g)

	// 控制台总览
	g.GET("/overview", rbac.RequirePerm(PermRead), m.overview)
	// 资产树节点
	d.APIDoc.Handle(g, http.MethodGet, "/nodes", apidoc.Op{
		Stability: apidoc.Stable, Resp: []Node{}, NonNullData: true, Errors: []int{500},
	}, rbac.RequirePerm(PermRead), m.listNodes)
	g.POST("/nodes", rbac.RequirePerm(PermManage), m.saveNode)
	g.PUT("/nodes/:id", rbac.RequirePerm(PermManage), m.saveNode)
	g.DELETE("/nodes/:id", rbac.RequirePerm(PermManage), m.deleteNode)
	// 平台
	g.GET("/platforms", rbac.RequirePerm(PermRead), m.listPlatforms)
	g.POST("/platforms", rbac.RequirePerm(PermManage), m.savePlatform)
	g.PUT("/platforms/:id", rbac.RequirePerm(PermManage), m.savePlatform)
	g.DELETE("/platforms/:id", rbac.RequirePerm(PermManage), m.deletePlatform)
	// 账号连通性验证
	g.POST("/accounts/:id/verify", rbac.RequirePerm(PermManage), m.verifyAccount)
	// 登录 ACL 与登录日志
	g.GET("/login-acls", rbac.RequirePerm(PermRead), m.listACLs)
	g.POST("/login-acls", rbac.RequirePerm(PermManage), m.saveACL)
	g.PUT("/login-acls/:id", rbac.RequirePerm(PermManage), m.saveACL)
	g.DELETE("/login-acls/:id", rbac.RequirePerm(PermManage), m.deleteACL)
	g.GET("/acl-exemptions", rbac.RequirePerm(PermRead), m.listExemptions)
	g.POST("/acl-exemptions/:id/revoke", rbac.RequirePerm(PermManage), m.revokeExemption)
	g.GET("/login-logs", rbac.RequirePerm(PermAudit), m.listLoginLogs)
	// 全局命令记录
	g.GET("/commands", rbac.RequirePerm(PermAudit), m.listAllCommands)
	// 数据库控制台
	g.GET("/my/databases", rbac.RequirePerm(PermConnect), m.myDatabases)
	g.POST("/db/connect", rbac.RequirePerm(PermConnect), m.dbConnect)
	g.POST("/db/query", rbac.RequirePerm(PermConnect), m.dbQuery)
	g.GET("/my/db-queries", rbac.RequirePerm(PermConnect), func(c *gin.Context) { m.listDBQueries(c, true) })
	g.GET("/db/queries", rbac.RequirePerm(PermAudit), func(c *gin.Context) { m.listDBQueries(c, false) })
	if d.Approval != nil {
		d.Approval.MustRegister(approval.TypeSpec{
			Type: AccessRequestType, Module: "bastion", Description: "申请 SSH 资产临时访问授权",
			CreatePermission: PermRequest, ApproverPermission: "approval:approve", PolicyIndependent: true,
			Handler: approval.HandlerFunc(m.approveAccessRequest),
		})
		d.Approval.MustRegister(approval.TypeSpec{
			Type: CommandApprovalType, Module: "bastion", Description: "堡垒机命令执行审批（命中需审批的命令过滤规则）",
			CreatePermission: PermConnect, ApproverPermission: "approval:approve", PolicyIndependent: true,
			Handler: approval.HandlerFunc(func(context.Context, *approval.Ticket) (any, error) { return gin.H{"released": true}, nil }),
		})
		d.Approval.MustRegister(approval.TypeSpec{
			Type: SQLApprovalType, Module: "bastion", Description: "堡垒机数据库变更审批（数据库控制台提交的写操作 / 高危 SQL）",
			CreatePermission: PermConnect, ApproverPermission: "approval:approve", PolicyIndependent: true, Timeout: 6 * time.Minute,
			Handler: sqlApprovalHandler{m: m}, SanitizePayload: sanitizeSQLPayload,
		})
		d.Approval.MustRegister(approval.TypeSpec{
			Type: LoginApprovalType, Module: "bastion", Description: "堡垒机登录审批（命中需审批的登录 ACL，通过后在免审窗口内可直接连接）",
			CreatePermission: PermConnect, ApproverPermission: "approval:approve", PolicyIndependent: true,
			Handler: approval.HandlerFunc(m.approveLoginRequest),
		})
		g.GET("/requestable-assets", rbac.RequirePerm(PermRequest), m.listRequestableAssets)
		g.POST("/access-requests", rbac.RequirePerm(PermRequest), m.createAccessRequest)
	}
}

// Start only recovers expired leases. A healthy replica's sessions are untouched.
func (m *Module) Start(ctx context.Context, d *app.Deps) error {
	m.d = d
	m.store = &pgLifecycleStore{db: d.DB}
	run, cancel := context.WithCancel(ctx)
	m.stop = cancel
	m.startBus(run)
	if m.s3Err != nil && d.Logger != nil {
		d.Logger.Warn("bastion: object storage for recordings disabled (invalid configuration); recordings stay local", "error", m.s3Err)
	}
	if err := m.recordingReady(); err != nil {
		d.Logger.Warn("bastion: SSH disabled until shared recording storage is ready", "error", err)
	}
	if err := m.store.reap(ctx); err != nil {
		return err
	}
	m.workers.Add(1)
	go func() {
		defer m.workers.Done()
		m.rotationLoop(run)
	}()
	m.workers.Add(1)
	go func() {
		defer m.workers.Done()
		tick := time.NewTicker(heartbeatInterval)
		defer tick.Stop()
		for {
			select {
			case <-run.Done():
				m.cancelOwned("shutdown")
				return
			case <-tick.C:
				check, cancel := context.WithTimeout(run, databaseTimeout)
				err := m.store.reap(check)
				cancel()
				if err != nil && run.Err() == nil {
					d.Logger.Warn("bastion: stale session recovery failed")
				}
			}
		}
	}()
	return nil
}

func (m *Module) Stop(ctx context.Context) error {
	m.cancelOwned("shutdown")
	if m.stop != nil {
		m.stop()
	}
	done := make(chan struct{})
	go func() { m.workers.Wait(); m.sessions.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Module) guacdHealth(c *gin.Context) {
	start := time.Now()
	conn, err := net.DialTimeout("tcp", m.guacdAddr, 3*time.Second)
	res := gin.H{"addr": m.guacdAddr, "reachable": err == nil, "latency_ms": time.Since(start).Milliseconds()}
	if err != nil {
		res["error"] = err.Error()
	} else {
		conn.Close()
	}
	ok(c, res)
}

func (m *Module) register(ref sessionRef, cancel context.CancelFunc) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopping {
		return false
	}
	m.sessions.Add(1)
	m.active[ref.ID] = &liveSession{cancel: cancel, ref: ref}
	return true
}

func (m *Module) unregister(id int64) (reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.active[id]; s != nil {
		reason = s.reason
		s.closeLiveLocked()
		m.sessions.Done()
		if s.watcherCount > 0 || time.Now().Before(s.remoteUntil) {
			go m.publish(busCtl, busMsg{Kind: "end", Session: id})
		}
	}
	delete(m.active, id)
	return
}

// guacWS：RDP / VNC 经 guacd 的图形会话尚未实现，入口先返回 501，前端保持隐藏。
func (m *Module) guacWS(c *gin.Context) {
	httpx.Fail(c, httpx.NewError(http.StatusNotImplemented, httpx.CodeBadRequest, "图形会话（RDP/VNC 经 guacd）尚未开放"))
}

func (m *Module) kill(id int64) bool {
	return m.cancelSession(id, "killed")
}

func (m *Module) cancelSession(id int64, reason string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.active[id]
	if s == nil {
		return false
	}
	if s.reason != "" {
		return s.reason == reason
	}
	s.reason = reason
	s.cancel()
	return true
}

func (m *Module) cancelOwned(reason string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopping = true
	for _, s := range m.active {
		if s.ref.Owner == m.owner && s.reason == "" {
			s.reason = reason
			s.cancel()
		}
	}
}

func (m *Module) sessionReason(id int64) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.active[id]; s != nil {
		return s.reason
	}
	return ""
}

func itoa(v int64) string { return strconv.FormatInt(v, 10) }

// validProtocol 报告协议是否有可用连接器：SSH 走 Web 终端，MySQL / PostgreSQL 走数据库控制台。
func validProtocol(p string) bool {
	switch strings.ToLower(p) {
	case "ssh", "mysql", "postgres":
		return true
	}
	return false
}
