package bastion

// sftp_test.go：用 golang.org/x/crypto/ssh 在内存里起一个带 "sftp" 子系统的假 SSH 服务端，
// 后端是一个内存文件系统，覆盖自写 SFTP v3 客户端的全部操作与报文编解码。

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"path"
	"sort"
	"strings"
	"sync"
	"testing"

	"golang.org/x/crypto/ssh"
)

type memFile struct {
	dir  bool
	data []byte
	perm uint32
}

// fakeSFTP 是最小的内存 SFTP v3 服务端。
type fakeSFTP struct {
	mu      sync.Mutex
	files   map[string]*memFile
	handles map[string]*fakeHandle
	next    int
	home    string
}

type fakeHandle struct {
	path    string
	dir     bool
	listed  bool
	writing bool
}

func newFakeSFTP() *fakeSFTP {
	return &fakeSFTP{files: map[string]*memFile{
		"/":               {dir: true, perm: 0o755},
		"/home":           {dir: true, perm: 0o755},
		"/home/ops":       {dir: true, perm: 0o755},
		"/home/ops/a.txt": {data: []byte("hello"), perm: 0o644},
		"/home/ops/logs":  {dir: true, perm: 0o755},
	}, handles: map[string]*fakeHandle{}, home: "/home/ops"}
}

type pktReader struct{ b []byte }

func (r *pktReader) u32() uint32 { v := binary.BigEndian.Uint32(r.b); r.b = r.b[4:]; return v }
func (r *pktReader) u64() uint64 { v := binary.BigEndian.Uint64(r.b); r.b = r.b[8:]; return v }
func (r *pktReader) str() string {
	n := r.u32()
	s := string(r.b[:n])
	r.b = r.b[n:]
	return s
}

func appendAttrs(b []byte, f *memFile) []byte {
	mode := f.perm
	if f.dir {
		mode |= 0o040000
	} else {
		mode |= 0o100000
	}
	b = binary.BigEndian.AppendUint32(b, sftpAttrSize|sftpAttrPermissions|sftpAttrACModTime)
	b = binary.BigEndian.AppendUint64(b, uint64(len(f.data)))
	b = binary.BigEndian.AppendUint32(b, mode)
	b = binary.BigEndian.AppendUint32(b, 1700000000)
	b = binary.BigEndian.AppendUint32(b, 1700000000)
	return b
}

func (s *fakeSFTP) abs(p string) string {
	if p == "." || p == "" {
		return s.home
	}
	if !strings.HasPrefix(p, "/") {
		p = s.home + "/" + p
	}
	return path.Clean(p)
}

func (s *fakeSFTP) serve(rw io.ReadWriter) error {
	write := func(b []byte) error {
		_, err := rw.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(b))), b...))
		return err
	}
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(rw, hdr[:]); err != nil {
			return err
		}
		buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
		if _, err := io.ReadFull(rw, buf); err != nil {
			return err
		}
		if buf[0] == sftpInit {
			if err := write(binary.BigEndian.AppendUint32([]byte{sftpVersion}, 3)); err != nil {
				return err
			}
			continue
		}
		r := &pktReader{b: buf[1:]}
		id := r.u32()
		if err := write(s.handle(buf[0], id, r)); err != nil {
			return err
		}
	}
}

func (s *fakeSFTP) handle(typ byte, id uint32, r *pktReader) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	head := func(t byte) []byte { return binary.BigEndian.AppendUint32([]byte{t}, id) }
	status := func(code uint32, msg string) []byte {
		b := binary.BigEndian.AppendUint32(head(sftpStatus), code)
		b = sftpString(b, msg)
		return sftpString(b, "")
	}
	newHandle := func(h *fakeHandle) []byte {
		s.next++
		key := "h" + itoa(int64(s.next))
		s.handles[key] = h
		return sftpString(head(sftpHandle), key)
	}
	switch typ {
	case sftpRealpath:
		b := binary.BigEndian.AppendUint32(head(sftpName), 1)
		p := s.abs(r.str())
		b = sftpString(sftpString(b, p), p)
		return appendAttrs(b, &memFile{dir: true})
	case sftpStat, sftpLstat:
		f := s.files[s.abs(r.str())]
		if f == nil {
			return status(sftpFxNoSuchFile, "no such file")
		}
		return appendAttrs(head(sftpAttrs), f)
	case sftpOpendir:
		p := s.abs(r.str())
		if f := s.files[p]; f == nil || !f.dir {
			return status(sftpFxNoSuchFile, "no such directory")
		}
		return newHandle(&fakeHandle{path: p, dir: true})
	case sftpReaddir:
		h := s.handles[r.str()]
		if h == nil || !h.dir {
			return status(sftpFxFailure, "bad handle")
		}
		if h.listed {
			return status(sftpFxEOF, "eof")
		}
		h.listed = true
		var names []string
		for p := range s.files {
			if p != h.path && path.Dir(p) == h.path {
				names = append(names, path.Base(p))
			}
		}
		sort.Strings(names)
		names = append([]string{".", ".."}, names...)
		b := binary.BigEndian.AppendUint32(head(sftpName), uint32(len(names)))
		for _, n := range names {
			f := s.files[path.Join(h.path, n)]
			if f == nil {
				f = &memFile{dir: true}
			}
			b = sftpString(sftpString(b, n), "longname "+n)
			b = appendAttrs(b, f)
		}
		return b
	case sftpOpen:
		p := s.abs(r.str())
		flags := r.u32()
		f := s.files[p]
		if flags&sftpFlagWrite != 0 {
			if f != nil && flags&sftpFlagExcl != 0 {
				return status(sftpFxFailure, "file exists")
			}
			if parent := s.files[path.Dir(p)]; parent == nil || !parent.dir {
				return status(sftpFxNoSuchFile, "no parent")
			}
			if f == nil || flags&sftpFlagTrunc != 0 {
				s.files[p] = &memFile{perm: 0o644}
			}
			return newHandle(&fakeHandle{path: p, writing: true})
		}
		if f == nil || f.dir {
			return status(sftpFxNoSuchFile, "no such file")
		}
		return newHandle(&fakeHandle{path: p})
	case sftpRead:
		h := s.handles[r.str()]
		off, n := r.u64(), r.u32()
		f := s.files[h.path]
		if off >= uint64(len(f.data)) {
			return status(sftpFxEOF, "eof")
		}
		end := off + uint64(n)
		if end > uint64(len(f.data)) {
			end = uint64(len(f.data))
		}
		return sftpString(head(sftpData), string(f.data[off:end]))
	case sftpWrite:
		h := s.handles[r.str()]
		off := r.u64()
		data := r.str()
		f := s.files[h.path]
		if need := int(off) + len(data); need > len(f.data) {
			f.data = append(f.data, make([]byte, need-len(f.data))...)
		}
		copy(f.data[off:], data)
		return status(sftpFxOK, "")
	case sftpClose:
		delete(s.handles, r.str())
		return status(sftpFxOK, "")
	case sftpMkdir:
		p := s.abs(r.str())
		if s.files[p] != nil {
			return status(sftpFxFailure, "exists")
		}
		s.files[p] = &memFile{dir: true, perm: 0o755}
		return status(sftpFxOK, "")
	case sftpRemove, sftpRmdir:
		p := s.abs(r.str())
		f := s.files[p]
		if f == nil || f.dir != (typ == sftpRmdir) {
			return status(sftpFxNoSuchFile, "no such file")
		}
		delete(s.files, p)
		return status(sftpFxOK, "")
	case sftpRename:
		from, to := s.abs(r.str()), s.abs(r.str())
		if s.files[from] == nil {
			return status(sftpFxNoSuchFile, "no such file")
		}
		if s.files[to] != nil {
			return status(sftpFxFailure, "target exists")
		}
		s.files[to] = s.files[from]
		delete(s.files, from)
		return status(sftpFxOK, "")
	}
	return status(8, "unsupported") // SSH_FX_OP_UNSUPPORTED
}

// startFakeSSH 启动内存 SSH 服务端（只接受 sftp 子系统），返回已连接的客户端。
func startFakeSSH(t *testing.T, fs *fakeSFTP, allowSFTP bool) *ssh.Client {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
		if string(pw) != "pw" {
			return nil, errors.New("denied")
		}
		return nil, nil
	}}
	cfg.AddHostKey(signer)
	// 用回环 TCP 而不是 net.Pipe：net.Pipe 无缓冲，SSH 两端同时发送版本行会互相阻塞。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		srv, err := ln.Accept()
		if err != nil {
			return
		}
		_, chans, reqs, err := ssh.NewServerConn(srv, cfg)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			if nc.ChannelType() != "session" {
				_ = nc.Reject(ssh.UnknownChannelType, "no")
				continue
			}
			ch, creqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go func() {
				for req := range creqs {
					ok := req.Type == "subsystem" && allowSFTP && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp"
					_ = req.Reply(ok, nil)
					if ok {
						go func() { _ = fs.serve(ch); _ = ch.Close() }()
					}
				}
			}()
		}
	}()
	cli, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	conn, chans, reqs, err := ssh.NewClientConn(cli, "mem", &ssh.ClientConfig{
		User: "ops", Auth: []ssh.AuthMethod{ssh.Password("pw")}, HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	client := ssh.NewClient(conn, chans, reqs)
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestSFTPClientOverInMemorySSH(t *testing.T) {
	fs := newFakeSFTP()
	c, err := OpenSFTP(startFakeSSH(t, fs, true))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	home, err := c.RealPath(".")
	if err != nil || home != "/home/ops" {
		t.Fatalf("realpath = %q, %v", home, err)
	}
	items, truncated, err := c.ReadDir(home, 0)
	if err != nil || truncated {
		t.Fatalf("readdir: %v %v", err, truncated)
	}
	if len(items) != 2 || items[0].Name != "logs" || !items[0].IsDir || items[1].Name != "a.txt" || items[1].Size != 5 {
		t.Fatalf("unexpected listing (dirs first, no . / ..): %+v", items)
	}
	if items[1].Perm != "-rw-r--r--" || items[0].Perm != "drwxr-xr-x" || items[1].ModTime.Unix() != 1700000000 {
		t.Fatalf("attrs not decoded: %+v", items)
	}
	if _, tr, _ := c.ReadDir(home, 1); !tr {
		t.Fatal("limit must report truncation")
	}

	var buf bytes.Buffer
	if n, err := c.Download(home+"/a.txt", &buf, 0); err != nil || n != 5 || buf.String() != "hello" {
		t.Fatalf("download = %d %q %v", n, buf.String(), err)
	}
	if _, err := c.Download(home+"/a.txt", io.Discard, 3); !errors.Is(err, errTooLarge) {
		t.Fatalf("download over limit must fail: %v", err)
	}

	big := bytes.Repeat([]byte("0123456789abcdef"), 5000) // 80000 字节，跨多个 32 KiB 分片
	if n, err := c.Upload(home+"/big.bin", bytes.NewReader(big), 0, false, 0o600); err != nil || n != int64(len(big)) {
		t.Fatalf("upload = %d %v", n, err)
	}
	if !bytes.Equal(fs.files["/home/ops/big.bin"].data, big) {
		t.Fatal("uploaded content differs")
	}
	if _, err := c.Upload(home+"/big.bin", strings.NewReader("x"), 0, false, 0); err == nil {
		t.Fatal("upload without overwrite must refuse an existing file")
	}
	if _, err := c.Upload(home+"/big.bin", strings.NewReader("x"), 0, true, 0); err != nil || string(fs.files["/home/ops/big.bin"].data) != "x" {
		t.Fatalf("overwrite upload must truncate: %v", err)
	}
	if _, err := c.Upload(home+"/huge", bytes.NewReader(big), 1000, true, 0); !errors.Is(err, errTooLarge) {
		t.Fatalf("upload over limit must fail: %v", err)
	}

	if err := c.Mkdir(home + "/new"); err != nil {
		t.Fatal(err)
	}
	if fi, err := c.Stat(home + "/new"); err != nil || !fi.IsDir || fi.Name != "new" {
		t.Fatalf("stat new dir: %+v %v", fi, err)
	}
	if err := c.Rename(home+"/a.txt", home+"/new/b.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Lstat(home + "/a.txt"); !sftpNotExist(err) {
		t.Fatalf("renamed source must be gone: %v", err)
	}
	if err := c.Remove(home + "/new/b.txt"); err != nil {
		t.Fatal(err)
	}
	if err := c.RemoveDir(home + "/new"); err != nil {
		t.Fatal(err)
	}
	var se *SFTPError
	if err := c.Remove(home + "/missing"); !errors.As(err, &se) || se.Code != sftpFxNoSuchFile {
		t.Fatalf("status error not decoded: %v", err)
	}
}

func TestOpenSFTPWithoutSubsystem(t *testing.T) {
	if _, err := OpenSFTP(startFakeSSH(t, newFakeSFTP(), false)); err == nil {
		t.Fatal("expected failure when the host has no sftp subsystem")
	}
}

func TestSFTPPacketDecoding(t *testing.T) {
	// 截断的报文不能 panic，应返回 ErrUnexpectedEOF
	r := &sftpReader{b: []byte{0, 0, 0, 9, 'a'}}
	if r.str(); r.err == nil {
		t.Fatal("short string must fail")
	}
	r = &sftpReader{b: binary.BigEndian.AppendUint32(nil, sftpAttrSize)}
	if r.attrs(); r.err == nil {
		t.Fatal("short attrs must fail")
	}
	// 报文长度越界
	c := &SFTPClient{r: bytes.NewReader(binary.BigEndian.AppendUint32(nil, sftpMaxPacket+1))}
	if _, _, err := c.readPacket(); err == nil {
		t.Fatal("oversized packet must be rejected")
	}
	// 版本过低的服务端
	srvOut := append(binary.BigEndian.AppendUint32(nil, 5), append([]byte{sftpVersion}, 0, 0, 0, 2)...)
	if _, err := NewSFTPClient(bytes.NewReader(srvOut), nopWriteCloser{io.Discard}); err == nil {
		t.Fatal("SFTP v2 server must be refused")
	}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
