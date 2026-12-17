package bastion

// sftp.go：自写的 SFTP v3 最小客户端（draft-ietf-secsh-filexfer-02），跑在 SSH 连接的 "sftp" 子系统上。
// 只实现堡垒机文件面板需要的操作：open / read / write / close / stat / lstat / opendir+readdir /
// realpath / mkdir / remove / rmdir / rename。请求串行发送（一个连接一次一个请求），足够 Web 文件面板使用。

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const (
	sftpInit     = 1
	sftpVersion  = 2
	sftpOpen     = 3
	sftpClose    = 4
	sftpRead     = 5
	sftpWrite    = 6
	sftpLstat    = 7
	sftpOpendir  = 11
	sftpReaddir  = 12
	sftpRemove   = 13
	sftpMkdir    = 14
	sftpRmdir    = 15
	sftpRealpath = 16
	sftpStat     = 17
	sftpRename   = 18
	sftpStatus   = 101
	sftpHandle   = 102
	sftpData     = 103
	sftpName     = 104
	sftpAttrs    = 105

	sftpFxOK            = 0
	sftpFxEOF           = 1
	sftpFxNoSuchFile    = 2
	sftpFxPermDenied    = 3
	sftpFxFailure       = 4
	sftpFlagRead        = 0x01
	sftpFlagWrite       = 0x02
	sftpFlagCreat       = 0x08
	sftpFlagTrunc       = 0x10
	sftpFlagExcl        = 0x20
	sftpAttrSize        = 0x01
	sftpAttrUIDGID      = 0x02
	sftpAttrPermissions = 0x04
	sftpAttrACModTime   = 0x08
	sftpAttrExtended    = 0x80000000

	sftpMaxPacket = 256 << 10
	sftpChunk     = 32 << 10
)

// SFTPError 是服务端返回的 SSH_FXP_STATUS 错误。
type SFTPError struct {
	Code uint32
	Msg  string
}

func (e *SFTPError) Error() string {
	switch e.Code {
	case sftpFxNoSuchFile:
		return "文件或目录不存在"
	case sftpFxPermDenied:
		return "没有权限"
	}
	if e.Msg != "" {
		return "SFTP 错误：" + e.Msg
	}
	return fmt.Sprintf("SFTP 错误（代码 %d）", e.Code)
}

// IsNotExist 报告错误是否为文件不存在。
func sftpNotExist(err error) bool {
	var se *SFTPError
	return errors.As(err, &se) && se.Code == sftpFxNoSuchFile
}

// FileInfo 是 SFTP 属性的精简表示。
type FileInfo struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	Mode    uint32    `json:"mode"`
	ModTime time.Time `json:"mod_time"`
	IsDir   bool      `json:"is_dir"`
	IsLink  bool      `json:"is_link"`
	Perm    string    `json:"perm"`
}

// SFTPClient 是串行的 SFTP v3 客户端。
type SFTPClient struct {
	mu      sync.Mutex
	w       io.WriteCloser
	r       io.Reader
	nextID  uint32
	version uint32
	closer  func() error
}

// NewSFTPClient 在 rw 上完成 INIT/VERSION 握手。
func NewSFTPClient(r io.Reader, w io.WriteCloser) (*SFTPClient, error) {
	c := &SFTPClient{r: r, w: w}
	b := []byte{sftpInit}
	b = binary.BigEndian.AppendUint32(b, 3)
	if err := c.writePacket(b); err != nil {
		return nil, err
	}
	typ, data, err := c.readPacket()
	if err != nil {
		return nil, err
	}
	if typ != sftpVersion || len(data) < 4 {
		return nil, errors.New("SFTP 握手失败：服务端未返回版本")
	}
	c.version = binary.BigEndian.Uint32(data)
	if c.version < 3 {
		return nil, fmt.Errorf("SFTP 服务端版本过低：%d", c.version)
	}
	return c, nil
}

// OpenSFTP 在 SSH 客户端上开启 sftp 子系统。
func OpenSFTP(client *ssh.Client) (*SFTPClient, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	w, err := sess.StdinPipe()
	if err != nil {
		sess.Close()
		return nil, err
	}
	r, err := sess.StdoutPipe()
	if err != nil {
		sess.Close()
		return nil, err
	}
	if err := sess.RequestSubsystem("sftp"); err != nil {
		sess.Close()
		return nil, errors.New("目标主机未启用 SFTP 子系统")
	}
	c, err := NewSFTPClient(r, w)
	if err != nil {
		sess.Close()
		return nil, err
	}
	c.closer = sess.Close
	return c, nil
}

func (c *SFTPClient) Close() error {
	_ = c.w.Close()
	if c.closer != nil {
		return c.closer()
	}
	return nil
}

func (c *SFTPClient) writePacket(b []byte) error {
	hdr := binary.BigEndian.AppendUint32(nil, uint32(len(b)))
	if _, err := c.w.Write(append(hdr, b...)); err != nil {
		return err
	}
	return nil
}

func (c *SFTPClient) readPacket() (byte, []byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(c.r, hdr[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n < 1 || n > sftpMaxPacket {
		return 0, nil, fmt.Errorf("SFTP 报文长度异常：%d", n)
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(c.r, buf); err != nil {
		return 0, nil, err
	}
	return buf[0], buf[1:], nil
}

// request 发送带 id 的请求并读取同 id 的响应。
func (c *SFTPClient) request(typ byte, body []byte) (byte, []byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.nextID++
	id := c.nextID
	b := []byte{typ}
	b = binary.BigEndian.AppendUint32(b, id)
	b = append(b, body...)
	if err := c.writePacket(b); err != nil {
		return 0, nil, err
	}
	for {
		rt, data, err := c.readPacket()
		if err != nil {
			return 0, nil, err
		}
		if len(data) < 4 {
			return 0, nil, errors.New("SFTP 响应过短")
		}
		if binary.BigEndian.Uint32(data) != id {
			continue // 串行模式下不应出现；忽略迟到的响应
		}
		return rt, data[4:], nil
	}
}

func sftpString(b []byte, s string) []byte {
	b = binary.BigEndian.AppendUint32(b, uint32(len(s)))
	return append(b, s...)
}

type sftpReader struct {
	b   []byte
	err error
}

func (r *sftpReader) u32() uint32 {
	if len(r.b) < 4 {
		r.err = io.ErrUnexpectedEOF
		return 0
	}
	v := binary.BigEndian.Uint32(r.b)
	r.b = r.b[4:]
	return v
}

func (r *sftpReader) u64() uint64 {
	if len(r.b) < 8 {
		r.err = io.ErrUnexpectedEOF
		return 0
	}
	v := binary.BigEndian.Uint64(r.b)
	r.b = r.b[8:]
	return v
}

func (r *sftpReader) str() string {
	n := r.u32()
	if r.err != nil || uint32(len(r.b)) < n {
		r.err = io.ErrUnexpectedEOF
		return ""
	}
	s := string(r.b[:n])
	r.b = r.b[n:]
	return s
}

func (r *sftpReader) attrs() FileInfo {
	var fi FileInfo
	flags := r.u32()
	if flags&sftpAttrSize != 0 {
		fi.Size = int64(r.u64())
	}
	if flags&sftpAttrUIDGID != 0 {
		r.u32()
		r.u32()
	}
	if flags&sftpAttrPermissions != 0 {
		fi.Mode = r.u32()
	}
	if flags&sftpAttrACModTime != 0 {
		r.u32()
		fi.ModTime = time.Unix(int64(r.u32()), 0).UTC()
	}
	if flags&sftpAttrExtended != 0 {
		n := r.u32()
		for i := uint32(0); i < n && r.err == nil; i++ {
			r.str()
			r.str()
		}
	}
	fi.IsDir = fi.Mode&0o170000 == 0o040000
	fi.IsLink = fi.Mode&0o170000 == 0o120000
	fi.Perm = os.FileMode(fi.Mode & 0o777).String()
	if fi.IsDir {
		fi.Perm = "d" + fi.Perm[1:]
	} else if fi.IsLink {
		fi.Perm = "l" + fi.Perm[1:]
	}
	return fi
}

func statusErr(data []byte) error {
	r := &sftpReader{b: data}
	code := r.u32()
	msg := r.str()
	if code == sftpFxOK {
		return nil
	}
	if code == sftpFxEOF {
		return io.EOF
	}
	return &SFTPError{Code: code, Msg: msg}
}

func unexpected(typ byte, data []byte) error {
	if typ == sftpStatus {
		if err := statusErr(data); err != nil {
			return err
		}
	}
	return fmt.Errorf("SFTP 响应类型异常：%d", typ)
}

func (c *SFTPClient) expectStatus(typ byte, body []byte) error {
	rt, data, err := c.request(typ, body)
	if err != nil {
		return err
	}
	if rt != sftpStatus {
		return unexpected(rt, data)
	}
	return statusErr(data)
}

func (c *SFTPClient) expectHandle(typ byte, body []byte) (string, error) {
	rt, data, err := c.request(typ, body)
	if err != nil {
		return "", err
	}
	if rt != sftpHandle {
		return "", unexpected(rt, data)
	}
	r := &sftpReader{b: data}
	h := r.str()
	return h, r.err
}

// Stat 返回路径属性（跟随符号链接）。
func (c *SFTPClient) Stat(p string) (FileInfo, error) { return c.stat(sftpStat, p) }

// Lstat 返回路径属性（不跟随符号链接）。
func (c *SFTPClient) Lstat(p string) (FileInfo, error) { return c.stat(sftpLstat, p) }

func (c *SFTPClient) stat(typ byte, p string) (FileInfo, error) {
	rt, data, err := c.request(typ, sftpString(nil, p))
	if err != nil {
		return FileInfo{}, err
	}
	if rt != sftpAttrs {
		return FileInfo{}, unexpected(rt, data)
	}
	r := &sftpReader{b: data}
	fi := r.attrs()
	fi.Name = path.Base(p)
	return fi, r.err
}

// RealPath 规范化路径（"." 即登录用户的家目录）。
func (c *SFTPClient) RealPath(p string) (string, error) {
	rt, data, err := c.request(sftpRealpath, sftpString(nil, p))
	if err != nil {
		return "", err
	}
	if rt != sftpName {
		return "", unexpected(rt, data)
	}
	r := &sftpReader{b: data}
	if r.u32() < 1 {
		return "", errors.New("SFTP realpath 无结果")
	}
	s := r.str()
	return s, r.err
}

// ReadDir 列出目录（不含 . 与 ..），目录在前、按名称排序；最多 limit 项（<=0 不限）。
func (c *SFTPClient) ReadDir(p string, limit int) ([]FileInfo, bool, error) {
	h, err := c.expectHandle(sftpOpendir, sftpString(nil, p))
	if err != nil {
		return nil, false, err
	}
	defer c.closeHandle(h)
	var out []FileInfo
	truncated := false
	for {
		rt, data, err := c.request(sftpReaddir, sftpString(nil, h))
		if err != nil {
			return nil, false, err
		}
		if rt == sftpStatus {
			if err := statusErr(data); err == io.EOF {
				break
			} else if err != nil {
				return nil, false, err
			}
			break
		}
		if rt != sftpName {
			return nil, false, unexpected(rt, data)
		}
		r := &sftpReader{b: data}
		n := r.u32()
		for i := uint32(0); i < n && r.err == nil; i++ {
			name := r.str()
			r.str() // longname
			fi := r.attrs()
			if name == "." || name == ".." {
				continue
			}
			fi.Name = name
			if limit > 0 && len(out) >= limit {
				truncated = true
				continue
			}
			out = append(out, fi)
		}
		if r.err != nil {
			return nil, false, r.err
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return out[i].Name < out[j].Name
	})
	return out, truncated, nil
}

func (c *SFTPClient) closeHandle(h string) error {
	return c.expectStatus(sftpClose, sftpString(nil, h))
}

func (c *SFTPClient) open(p string, flags uint32, perm uint32) (string, error) {
	b := sftpString(nil, p)
	b = binary.BigEndian.AppendUint32(b, flags)
	if flags&sftpFlagCreat != 0 {
		b = binary.BigEndian.AppendUint32(b, sftpAttrPermissions)
		b = binary.BigEndian.AppendUint32(b, perm)
	} else {
		b = binary.BigEndian.AppendUint32(b, 0)
	}
	return c.expectHandle(sftpOpen, b)
}

// Download 把远端文件写入 w，最多 max 字节（超出返回错误）。返回写入字节数。
func (c *SFTPClient) Download(p string, w io.Writer, max int64) (int64, error) {
	h, err := c.open(p, sftpFlagRead, 0)
	if err != nil {
		return 0, err
	}
	defer c.closeHandle(h)
	var off int64
	for {
		b := sftpString(nil, h)
		b = binary.BigEndian.AppendUint64(b, uint64(off))
		b = binary.BigEndian.AppendUint32(b, sftpChunk)
		rt, data, err := c.request(sftpRead, b)
		if err != nil {
			return off, err
		}
		if rt == sftpStatus {
			if err := statusErr(data); err == io.EOF {
				return off, nil
			} else if err != nil {
				return off, err
			}
			return off, nil
		}
		if rt != sftpData {
			return off, unexpected(rt, data)
		}
		r := &sftpReader{b: data}
		chunk := r.str()
		if r.err != nil {
			return off, r.err
		}
		if len(chunk) == 0 {
			return off, nil
		}
		if max > 0 && off+int64(len(chunk)) > max {
			return off, errTooLarge
		}
		if _, err := io.WriteString(w, chunk); err != nil {
			return off, err
		}
		off += int64(len(chunk))
	}
}

var errTooLarge = errors.New("文件超过允许的大小上限")

// Upload 从 r 读取并写入远端文件（创建或截断），最多 max 字节。overwrite=false 时目标已存在则失败。
func (c *SFTPClient) Upload(p string, r io.Reader, max int64, overwrite bool, perm uint32) (int64, error) {
	flags := uint32(sftpFlagWrite | sftpFlagCreat | sftpFlagTrunc)
	if !overwrite {
		flags = sftpFlagWrite | sftpFlagCreat | sftpFlagExcl
	}
	if perm == 0 {
		perm = 0o644
	}
	h, err := c.open(p, flags, perm)
	if err != nil {
		return 0, err
	}
	var off int64
	buf := make([]byte, sftpChunk)
	for {
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			if max > 0 && off+int64(n) > max {
				_ = c.closeHandle(h)
				return off, errTooLarge
			}
			b := sftpString(nil, h)
			b = binary.BigEndian.AppendUint64(b, uint64(off))
			b = binary.BigEndian.AppendUint32(b, uint32(n))
			b = append(b, buf[:n]...)
			if err := c.expectStatus(sftpWrite, b); err != nil {
				_ = c.closeHandle(h)
				return off, err
			}
			off += int64(n)
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			_ = c.closeHandle(h)
			return off, rerr
		}
	}
	return off, c.closeHandle(h)
}

// Mkdir 创建目录。
func (c *SFTPClient) Mkdir(p string) error {
	b := sftpString(nil, p)
	b = binary.BigEndian.AppendUint32(b, sftpAttrPermissions)
	b = binary.BigEndian.AppendUint32(b, 0o755)
	return c.expectStatus(sftpMkdir, b)
}

// Remove 删除文件。
func (c *SFTPClient) Remove(p string) error { return c.expectStatus(sftpRemove, sftpString(nil, p)) }

// RemoveDir 删除空目录。
func (c *SFTPClient) RemoveDir(p string) error { return c.expectStatus(sftpRmdir, sftpString(nil, p)) }

// Rename 重命名（目标已存在时多数服务端会失败）。
func (c *SFTPClient) Rename(from, to string) error {
	return c.expectStatus(sftpRename, sftpString(sftpString(nil, from), to))
}
