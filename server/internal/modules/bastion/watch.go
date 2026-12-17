package bastion

// watch.go：会话实时旁观（只读）。
//
// 会话所在实例把每块（已脱敏的）输出同时交给本地旁观者；有其他实例上的旁观者时（对方每 10 秒
// 通过总线发一次 watch），在 30 秒窗口内把输出发布到总线。旁观者加入时先回放最近 64 KiB 输出，
// 便于前端终端渲染器还原当前屏幕。旁观连接不接受任何输入。
// 每次旁观写入 bastion_session_watches（开始 / 结束时间）与平台审计日志。

import (
	"context"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"golang.org/x/crypto/ssh"
)

const (
	watchTailBytes   = 64 << 10
	remoteWatchTTL   = 30 * time.Second
	remoteWatchEvery = 10 * time.Second
)

// liveExtra 保存在线会话上与旁观、文件面板相关的状态（由 m.mu 保护，fileMu 除外）。
type liveExtra struct {
	userID       int64
	client       *ssh.Client
	sftp         *SFTPClient
	fileMu       sync.Mutex
	watchers     map[chan wsMsg]struct{}
	tail         []byte
	remoteUntil  time.Time
	cols, rows   int
	watcherCount int
}

// attachClient 在 SSH 连接建立后登记客户端，供文件面板复用。
func (m *Module) attachClient(id, user int64, client *ssh.Client, cols, rows int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.active[id]; s != nil {
		s.userID, s.client, s.cols, s.rows = user, client, cols, rows
	}
}

// resizeLive 记录终端尺寸并通知本地旁观者。
func (m *Module) resizeLive(id int64, cols, rows int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.active[id]
	if s == nil {
		return
	}
	s.cols, s.rows = cols, rows
	for ch := range s.watchers {
		select {
		case ch <- wsMsg{Type: "resize", Cols: cols, Rows: rows}:
		default:
		}
	}
}

// broadcast 把一块输出交给旁观者并记入回放缓冲。
func (m *Module) broadcast(id int64, chunk []byte) {
	m.mu.Lock()
	s := m.active[id]
	if s == nil {
		m.mu.Unlock()
		return
	}
	s.tail = append(s.tail, chunk...)
	if len(s.tail) > watchTailBytes {
		s.tail = append([]byte(nil), s.tail[len(s.tail)-watchTailBytes:]...)
	}
	msg := wsMsg{Type: "output", Data: string(chunk)}
	for ch := range s.watchers {
		select {
		case ch <- msg:
		default:
		}
	}
	remote := time.Now().Before(s.remoteUntil)
	m.mu.Unlock()
	if remote {
		m.publishOutput(id, "out", chunk)
	}
}

// markRemoteWatched 开启远程广播窗口；会话不在本实例时返回 nil。首次开启时返回回放内容。
func (m *Module) markRemoteWatched(id int64) []byte {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.active[id]
	if s == nil {
		return nil
	}
	fresh := time.Now().After(s.remoteUntil)
	s.remoteUntil = time.Now().Add(remoteWatchTTL)
	if !fresh {
		return nil
	}
	return append([]byte{}, s.tail...)
}

// closeLive 在会话注销时通知旁观者并释放文件面板资源（调用方持有 m.mu）。
func (s *liveSession) closeLiveLocked() {
	for ch := range s.watchers {
		select {
		case ch <- wsMsg{Type: "closed", Data: "session ended"}:
		default:
		}
	}
	s.watchers = nil
	if s.sftp != nil {
		go s.sftp.Close()
		s.sftp = nil
	}
}

func (m *Module) addLocalWatcher(id int64, ch chan wsMsg) (tail []byte, cols, rows int, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.active[id]
	if s == nil || s.reason != "" {
		return nil, 0, 0, false
	}
	if s.watchers == nil {
		s.watchers = map[chan wsMsg]struct{}{}
	}
	s.watchers[ch] = struct{}{}
	s.watcherCount++
	return append([]byte{}, s.tail...), s.cols, s.rows, true
}

func (m *Module) removeLocalWatcher(id int64, ch chan wsMsg) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.active[id]; s != nil && s.watchers != nil {
		delete(s.watchers, ch)
	}
}

// watchWS：GET /bastion/sessions/:id/watch/ws（bastion:audit），浏览器用 ?ticket=（平台一次性票据）连接。
func (m *Module) watchWS(c *gin.Context) {
	if rejectLegacyQueryToken(c) {
		return
	}
	p := rbac.PrincipalFrom(c)
	idStr := c.Param("id")
	if idStr == "" {
		idStr = c.Query("session")
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil || id <= 0 {
		httpx.Fail(c, httpx.BadRequest("session id required"))
		return
	}
	s, err := queryOne[Session](c, m, `SELECT * FROM bastion_sessions WHERE id=$1`, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if s.Status != "active" || s.LeaseExpiresAt == nil || time.Until(*s.LeaseExpiresAt) <= 0 {
		httpx.Fail(c, httpx.Conflict("session is not online"))
		return
	}
	if s.Protocol != "ssh" {
		httpx.Fail(c, httpx.Conflict("only SSH sessions can be watched"))
		return
	}
	var watchID int64
	if err := m.d.DB.QueryRow(c, `INSERT INTO bastion_session_watches (session_id,user_id,username,client_ip)
		VALUES ($1,$2,$3,$4) RETURNING id`, id, p.UserID, p.Username, c.ClientIP()).Scan(&watchID); err != nil {
		httpx.Fail(c, httpx.Conflict("watch audit could not be created"))
		return
	}
	audit.SetResource(c, "bastion_session", itoa(id))
	audit.SetDetail(c, gin.H{"action": "watch", "watch_id": watchID, "session_owner": s.Username, "asset": s.AssetName})
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), databaseTimeout)
		_, _ = m.d.DB.Exec(ctx, `UPDATE bastion_session_watches SET ended_at=now() WHERE id=$1`, watchID)
		cancel()
	}()

	ws, err := upgrader.Upgrade(c.Writer, c.Request, nil)
	if err != nil {
		return
	}
	defer ws.Close()
	ch := make(chan wsMsg, 256)
	var wmu sync.Mutex
	send := func(msg wsMsg) error {
		wmu.Lock()
		defer wmu.Unlock()
		_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
		return ws.WriteJSON(msg)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tail, cols, rows, local := m.addLocalWatcher(id, ch)
	if local {
		defer m.removeLocalWatcher(id, ch)
	} else {
		m.remote.add(id, ch)
		defer m.remote.remove(id, ch)
		if m.bus == nil {
			_ = send(wsMsg{Type: "error", Data: "会话在其他实例上，且未配置跨实例消息通道，无法旁观"})
			return
		}
		go func() { // 定期告诉会话所在实例继续广播
			t := time.NewTicker(remoteWatchEvery)
			defer t.Stop()
			for {
				m.publish(busCtl, busMsg{Kind: "watch", Session: id})
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	_ = send(wsMsg{Type: "watch", Data: s.Username + "@" + s.AssetName + "(" + s.AccountUser + ")"})
	if cols > 0 && rows > 0 {
		_ = send(wsMsg{Type: "resize", Cols: cols, Rows: rows})
	}
	if len(tail) > 0 {
		_ = send(wsMsg{Type: "output", Data: string(tail)})
	}
	// 只读：读取并丢弃客户端消息，用于感知断开
	go func() {
		defer cancel()
		ws.SetReadLimit(4096)
		for {
			if _, _, err := ws.ReadMessage(); err != nil {
				return
			}
		}
	}()
	poll := time.NewTicker(5 * time.Second)
	defer poll.Stop()
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-ch:
			if send(msg) != nil {
				return
			}
			if msg.Type == "closed" {
				_ = ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "ended"), time.Now().Add(time.Second))
				return
			}
		case <-ping.C:
			wmu.Lock()
			err := ws.WriteControl(websocket.PingMessage, nil, time.Now().Add(5*time.Second))
			wmu.Unlock()
			if err != nil {
				return
			}
		case <-poll.C:
			var st string
			_ = m.d.DB.QueryRow(ctx, `SELECT status FROM bastion_sessions WHERE id=$1`, id).Scan(&st)
			if st != "" && st != "active" {
				_ = send(wsMsg{Type: "closed", Data: st})
				return
			}
		}
	}
}

// listOnline：GET /bastion/sessions/online（bastion:audit）——跨实例在线会话注册表（以数据库租约为准）。
func (m *Module) listOnline(c *gin.Context) {
	items, err := queryAll[Session](c, m, `SELECT * FROM bastion_sessions WHERE status='active'
		AND lease_expires_at>clock_timestamp() ORDER BY id DESC LIMIT 500`)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	type watcher struct {
		SessionID int64 `json:"session_id"`
		N         int   `json:"watchers"`
	}
	counts := map[int64]int{}
	rows, err := m.d.DB.Query(c, `SELECT session_id,count(*) FROM bastion_session_watches WHERE ended_at IS NULL GROUP BY session_id`)
	if err == nil {
		for rows.Next() {
			var w watcher
			if rows.Scan(&w.SessionID, &w.N) == nil {
				counts[w.SessionID] = w.N
			}
		}
		rows.Close()
	}
	out := make([]gin.H, 0, len(items))
	for i := range items {
		items[i].Live = true
		out = append(out, gin.H{"session": items[i], "watchers": counts[items[i].ID], "owner_local": items[i].OwnerID == m.owner})
	}
	ok(c, gin.H{"items": out, "total": len(out), "bus": m.busName()})
}

func (m *Module) busName() string {
	if m.bus == nil {
		return "none"
	}
	return m.bus.name()
}

// listWatches：GET /bastion/sessions/:id/watches（bastion:audit）
func (m *Module) listWatches(c *gin.Context) {
	id, okk := httpx.ParamID(c, "id")
	if !okk {
		return
	}
	type row struct {
		ID        int64      `db:"id" json:"id"`
		SessionID int64      `db:"session_id" json:"session_id"`
		UserID    int64      `db:"user_id" json:"user_id"`
		Username  string     `db:"username" json:"username"`
		ClientIP  string     `db:"client_ip" json:"client_ip"`
		StartedAt time.Time  `db:"started_at" json:"started_at"`
		EndedAt   *time.Time `db:"ended_at" json:"ended_at"`
	}
	items, err := queryAll[row](c, m, `SELECT * FROM bastion_session_watches WHERE session_id=$1 ORDER BY id DESC LIMIT 200`, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	ok(c, items)
}
