package bastion

// files.go：Web 终端旁的文件面板（SFTP）与文件传输审计。
//
// 文件操作绑定在调用者本人的在线 SSH 会话上：优先复用该会话已建立的 SSH 连接
// （本实例内存里的 *ssh.Client，按需开启 sftp 子系统并缓存到会话结束）；会话属于其他实例时，
// 用同一资产 / 系统账号重新建立一条只用于本次文件操作的 SSH 连接。
// 每次操作都重新校验资产授权里的 upload / download 动作，并写入 bastion_file_transfers。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/ssh"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const defaultFileMaxMB = 100

// FileTransfer 是一条文件传输记录。
type FileTransfer struct {
	ID          int64     `db:"id" json:"id"`
	SessionID   *int64    `db:"session_id" json:"session_id"`
	UserID      int64     `db:"user_id" json:"user_id"`
	Username    string    `db:"username" json:"username"`
	AssetID     int64     `db:"asset_id" json:"asset_id"`
	AssetName   string    `db:"asset_name" json:"asset_name"`
	AccountID   int64     `db:"account_id" json:"account_id"`
	AccountUser string    `db:"account_user" json:"account_user"`
	Operation   string    `db:"operation" json:"operation"`
	Path        string    `db:"path" json:"path"`
	TargetPath  string    `db:"target_path" json:"target_path"`
	Size        int64     `db:"size" json:"size"`
	SHA256      string    `db:"sha256" json:"sha256"`
	Status      string    `db:"status" json:"status"`
	Error       string    `db:"error" json:"error"`
	ClientIP    string    `db:"client_ip" json:"client_ip"`
	CreatedAt   time.Time `db:"created_at" json:"created_at"`
}

// fileMaxBytes 返回单文件上限：堡垒机设置 > MATRIX_BASTION_FILE_MAX_MB > 100 MB。
func (m *Module) fileMaxBytes(ctx context.Context) int64 {
	mb := defaultFileMaxMB
	if v, err := strconv.Atoi(os.Getenv("MATRIX_BASTION_FILE_MAX_MB")); err == nil && v > 0 && v <= 10240 {
		mb = v
	}
	if s, err := m.loadSettings(ctx); err == nil && s.FileTransferMaxMB > 0 {
		mb = s.FileTransferMaxMB
	}
	return int64(mb) << 20
}

// cleanRemotePath 规范化远端绝对路径；拒绝相对路径与控制字符。
func cleanRemotePath(p string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || !strings.HasPrefix(p, "/") {
		return "", httpx.Validation("path must be an absolute path")
	}
	if len(p) > 4096 || strings.ContainsAny(p, "\x00\r\n") {
		return "", httpx.Validation("invalid path")
	}
	return path.Clean(p), nil
}

// authorizedAction 报告调用者对资产 / 账号是否拥有指定授权动作（connect/upload/download/copy/paste）。
func (m *Module) authorizedAction(ctx context.Context, p *rbac.Principal, assetID, accountID int64, action string) (bool, error) {
	var n int
	err := m.d.DB.QueryRow(ctx, `SELECT count(*) FROM (`+grantSQL+`) g WHERE g.asset_id=$4 AND g.account_id=$5 AND $6 = ANY(g.actions)`,
		itoa(p.UserID), roles(p), []string{"ssh", "mysql", "postgres"}, assetID, accountID, action).Scan(&n)
	return n > 0, err
}

type fileCtx struct {
	session *Session
	asset   *Asset
	account *Account
	sftp    *SFTPClient
	release func()
}

// openFileSession 校验会话归属与授权动作，返回可用的 SFTP 客户端。
func (m *Module) openFileSession(c *gin.Context, actions ...string) (*fileCtx, bool) {
	id, okk := httpx.ParamID(c, "id")
	if !okk {
		return nil, false
	}
	p := rbac.PrincipalFrom(c)
	s, err := queryOne[Session](c, m, `SELECT * FROM bastion_sessions WHERE id=$1`, id)
	if err != nil {
		httpx.Fail(c, err)
		return nil, false
	}
	if s.UserID != p.UserID || s.Protocol != "ssh" {
		httpx.Fail(c, httpx.NotFound("not found"))
		return nil, false
	}
	if s.Status != "active" || s.LeaseExpiresAt == nil || time.Until(*s.LeaseExpiresAt) <= 0 {
		httpx.Fail(c, httpx.Conflict("session is not online; reconnect the terminal first"))
		return nil, false
	}
	asset, err := queryOne[Asset](c, m, `SELECT * FROM bastion_assets WHERE id=$1`, s.AssetID)
	if err != nil {
		httpx.Fail(c, err)
		return nil, false
	}
	if !p.CanEnv(asset.Env) {
		httpx.Fail(c, httpx.Forbidden("environment "+asset.Env+" not in your scope"))
		return nil, false
	}
	acc, err := queryOne[Account](c, m, `SELECT * FROM bastion_accounts WHERE id=$1 AND asset_id=$2`, s.AccountID, s.AssetID)
	if err != nil {
		httpx.Fail(c, err)
		return nil, false
	}
	allowed := false
	for _, a := range actions {
		okA, err := m.authorizedAction(c, p, asset.ID, acc.ID, a)
		if err != nil {
			httpx.Fail(c, err)
			return nil, false
		}
		allowed = allowed || okA
	}
	if !allowed {
		httpx.Fail(c, httpx.Forbidden("资产授权未包含文件"+actionZH(actions)+"权限"))
		return nil, false
	}
	fc := &fileCtx{session: s, asset: asset, account: acc}
	if cl, release, err := m.liveSFTP(s.ID, p.UserID); err == nil {
		fc.sftp, fc.release = cl, release
		return fc, true
	}
	// 会话在其他实例上：单独建立一次 SSH 连接
	cl, closeFn, err := m.dialSFTP(c, asset, acc)
	if err != nil {
		httpx.Fail(c, httpx.Conflict(err.Error()))
		return nil, false
	}
	fc.sftp, fc.release = cl, closeFn
	return fc, true
}

func actionZH(actions []string) string {
	var out []string
	for _, a := range actions {
		switch a {
		case "upload":
			out = append(out, "上传")
		case "download":
			out = append(out, "下载")
		}
	}
	return strings.Join(out, "或")
}

// liveSFTP 复用本实例上在线会话的 SSH 连接（会话必须属于 user）。
func (m *Module) liveSFTP(id, user int64) (*SFTPClient, func(), error) {
	m.mu.Lock()
	s := m.active[id]
	if s == nil || s.client == nil || s.userID != user || s.reason != "" {
		m.mu.Unlock()
		return nil, nil, errors.New("no live client")
	}
	s.fileMu.Lock() // 同一会话的文件操作串行
	cl := s.sftp
	client := s.client
	m.mu.Unlock()
	if cl == nil {
		var err error
		cl, err = OpenSFTP(client)
		if err != nil {
			s.fileMu.Unlock()
			return nil, nil, err
		}
		m.mu.Lock()
		s.sftp = cl
		m.mu.Unlock()
	}
	return cl, s.fileMu.Unlock, nil
}

func (m *Module) dialSFTP(ctx context.Context, asset *Asset, acc *Account) (*SFTPClient, func(), error) {
	auth, err := m.authMethod(acc)
	if err != nil {
		return nil, nil, errors.New("SSH credential is unavailable or invalid")
	}
	addr := net.JoinHostPort(asset.Host, strconv.Itoa(asset.Port))
	dctx, cancel := context.WithTimeout(ctx, remoteExecDialTimeout)
	raw, err := (&net.Dialer{}).DialContext(dctx, "tcp", addr)
	cancel()
	if err != nil {
		return nil, nil, errors.New("SSH network connection failed")
	}
	_ = raw.SetDeadline(time.Now().Add(remoteExecDialTimeout))
	conn, chans, reqs, err := ssh.NewClientConn(raw, addr, &ssh.ClientConfig{
		User: acc.Username, Auth: []ssh.AuthMethod{auth}, HostKeyCallback: m.hostKeyCallback(asset), Timeout: remoteExecDialTimeout,
	})
	if err != nil {
		raw.Close()
		return nil, nil, errors.New("SSH handshake, authentication or host key verification failed")
	}
	_ = raw.SetDeadline(time.Time{})
	client := ssh.NewClient(conn, chans, reqs)
	cl, err := OpenSFTP(client)
	if err != nil {
		client.Close()
		return nil, nil, err
	}
	return cl, func() { cl.Close(); client.Close() }, nil
}

func (m *Module) recordTransfer(c *gin.Context, fc *fileCtx, op, p, target string, size int64, sum, status, errMsg string) int64 {
	p0 := rbac.PrincipalFrom(c)
	ctx, cancel := context.WithTimeout(context.Background(), databaseTimeout)
	defer cancel()
	var id int64
	_ = m.d.DB.QueryRow(ctx, `INSERT INTO bastion_file_transfers
		(session_id,user_id,username,asset_id,asset_name,account_id,account_user,operation,path,target_path,size,sha256,status,error,client_ip)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15) RETURNING id`,
		fc.session.ID, p0.UserID, p0.Username, fc.asset.ID, fc.asset.Name, fc.account.ID, fc.account.Username,
		op, p, target, size, sum, status, truncateRunes(errMsg, 500), c.ClientIP()).Scan(&id)
	audit.SetResource(c, "bastion_file_transfer", itoa(id))
	audit.SetDetail(c, gin.H{"operation": op, "path": p, "size": size, "sha256": sum, "status": status})
	return id
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

func (m *Module) listFiles(c *gin.Context) {
	fc, okk := m.openFileSession(c, "upload", "download")
	if !okk {
		return
	}
	defer fc.release()
	dir := c.Query("path")
	if dir == "" {
		home, err := fc.sftp.RealPath(".")
		if err != nil {
			httpx.Fail(c, httpx.Conflict(err.Error()))
			return
		}
		dir = home
	}
	dir, err := cleanRemotePath(dir)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	items, truncated, err := fc.sftp.ReadDir(dir, 2000)
	if err != nil {
		if sftpNotExist(err) {
			httpx.Fail(c, httpx.NotFound("目录不存在"))
			return
		}
		httpx.Fail(c, httpx.Conflict(err.Error()))
		return
	}
	ok(c, gin.H{"path": dir, "items": items, "truncated": truncated, "max_bytes": m.fileMaxBytes(c)})
}

func (m *Module) downloadFile(c *gin.Context) {
	fc, okk := m.openFileSession(c, "download")
	if !okk {
		return
	}
	defer fc.release()
	p, err := cleanRemotePath(c.Query("path"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	fi, err := fc.sftp.Stat(p)
	if err != nil {
		m.recordTransfer(c, fc, "download", p, "", 0, "", "failed", err.Error())
		httpx.Fail(c, httpx.Conflict(err.Error()))
		return
	}
	if fi.IsDir {
		httpx.Fail(c, httpx.Validation("不能下载目录"))
		return
	}
	max := m.fileMaxBytes(c)
	if fi.Size > max {
		m.recordTransfer(c, fc, "download", p, "", fi.Size, "", "denied", errTooLarge.Error())
		httpx.Fail(c, &httpx.Error{Status: http.StatusRequestEntityTooLarge, Code: 41300,
			Message: fmt.Sprintf("文件超过大小上限（%d MB）", max>>20)})
		return
	}
	name := path.Base(p)
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
	c.Header("Content-Length", strconv.FormatInt(fi.Size, 10))
	c.Status(http.StatusOK)
	h := sha256.New()
	n, err := fc.sftp.Download(p, io.MultiWriter(c.Writer, h), max)
	sum := hex.EncodeToString(h.Sum(nil))
	if err != nil {
		m.recordTransfer(c, fc, "download", p, "", n, "", "failed", err.Error())
		_ = c.Error(err)
		return
	}
	m.recordTransfer(c, fc, "download", p, "", n, sum, "success", "")
}

func (m *Module) uploadFile(c *gin.Context) {
	max := m.fileMaxBytes(c)
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, max+1<<20)
	fc, okk := m.openFileSession(c, "upload")
	if !okk {
		return
	}
	defer fc.release()
	dir, err := cleanRemotePath(c.Query("path"))
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	mr, err := c.Request.MultipartReader()
	if err != nil {
		httpx.Fail(c, httpx.Validation("multipart/form-data with a file field required"))
		return
	}
	overwrite := c.Query("overwrite") == "true"
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			httpx.Fail(c, httpx.Validation("file field required"))
			return
		}
		if err != nil {
			httpx.Fail(c, httpx.Validation("invalid upload body"))
			return
		}
		if part.FormName() != "file" || part.FileName() == "" {
			continue
		}
		name := path.Base(strings.ReplaceAll(part.FileName(), "\\", "/"))
		if name == "." || name == "/" || name == ".." || strings.ContainsAny(name, "\x00\r\n") {
			httpx.Fail(c, httpx.Validation("invalid file name"))
			return
		}
		target := path.Join(dir, name)
		h := sha256.New()
		n, err := fc.sftp.Upload(target, io.TeeReader(part, h), max, overwrite, 0o644)
		if err != nil {
			status, msg := "failed", err.Error()
			if errors.Is(err, errTooLarge) {
				status = "denied"
				msg = fmt.Sprintf("文件超过大小上限（%d MB）", max>>20)
				_ = fc.sftp.Remove(target) // 不留下半截文件
			}
			var se *SFTPError
			if !overwrite && errors.As(err, &se) && se.Code == sftpFxFailure && n == 0 {
				msg = "目标已存在同名文件（可选择覆盖）"
			}
			m.recordTransfer(c, fc, "upload", target, "", n, "", status, msg)
			httpx.Fail(c, httpx.Conflict(msg))
			return
		}
		sum := hex.EncodeToString(h.Sum(nil))
		id := m.recordTransfer(c, fc, "upload", target, "", n, sum, "success", "")
		ok(c, gin.H{"id": id, "path": target, "size": n, "sha256": sum})
		return
	}
}

type fileOpIn struct {
	Path string `json:"path"`
	To   string `json:"to"`
}

func (m *Module) fileOp(op string) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in fileOpIn
		if err := c.ShouldBindJSON(&in); err != nil {
			httpx.Fail(c, httpx.Validation("invalid request body"))
			return
		}
		p, err := cleanRemotePath(in.Path)
		if err != nil {
			httpx.Fail(c, err)
			return
		}
		to := ""
		if op == "rename" {
			if to, err = cleanRemotePath(in.To); err != nil {
				httpx.Fail(c, err)
				return
			}
		}
		if p == "/" {
			httpx.Fail(c, httpx.Validation("不能操作根目录"))
			return
		}
		fc, okk := m.openFileSession(c, "upload")
		if !okk {
			return
		}
		defer fc.release()
		switch op {
		case "mkdir":
			err = fc.sftp.Mkdir(p)
		case "rename":
			err = fc.sftp.Rename(p, to)
		case "remove":
			var fi FileInfo
			if fi, err = fc.sftp.Lstat(p); err == nil {
				if fi.IsDir {
					err = fc.sftp.RemoveDir(p)
				} else {
					err = fc.sftp.Remove(p)
				}
			}
		}
		if err != nil {
			m.recordTransfer(c, fc, op, p, to, 0, "", "failed", err.Error())
			httpx.Fail(c, httpx.Conflict(err.Error()))
			return
		}
		id := m.recordTransfer(c, fc, op, p, to, 0, "", "success", "")
		ok(c, gin.H{"id": id, "path": p, "to": to})
	}
}

func (m *Module) listFileTransfers(c *gin.Context) {
	pg := httpx.ParsePage(c)
	q, op, status, sess := c.Query("q"), c.Query("operation"), c.Query("status"), c.Query("session_id")
	where := `WHERE ($1='' OR username ILIKE '%'||$1||'%' OR asset_name ILIKE '%'||$1||'%' OR path ILIKE '%'||$1||'%')
		AND ($2='' OR operation=$2) AND ($3='' OR status=$3) AND ($4='' OR session_id::text=$4)`
	items, err := queryAll[FileTransfer](c, m, `SELECT * FROM bastion_file_transfers `+where+` ORDER BY id DESC LIMIT $5 OFFSET $6`,
		q, op, status, sess, pg.Limit(), pg.Offset())
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	var total int64
	_ = m.d.DB.QueryRow(c, `SELECT count(*) FROM bastion_file_transfers `+where, q, op, status, sess).Scan(&total)
	ok(c, httpx.NewPageResult(items, total, pg))
}

// downloadTransferHash 以 sha256sum 格式下载记录对应文件的哈希（"<sha256>  <文件名>\n"）。
func (m *Module) downloadTransferHash(c *gin.Context) {
	id, okk := httpx.ParamID(c, "id")
	if !okk {
		return
	}
	t, err := queryOne[FileTransfer](c, m, `SELECT * FROM bastion_file_transfers WHERE id=$1`, id)
	if err != nil {
		httpx.Fail(c, err)
		return
	}
	if t.SHA256 == "" {
		httpx.Fail(c, httpx.Conflict("该记录没有文件哈希（仅成功的上传 / 下载有哈希）"))
		return
	}
	name := path.Base(t.Path)
	c.Header("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(fmt.Sprintf("transfer-%d.sha256", t.ID)))
	c.Data(http.StatusOK, "text/plain; charset=utf-8", []byte(t.SHA256+"  "+name+"\n"))
}
