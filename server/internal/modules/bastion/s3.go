package bastion

// s3.go：会话录像归档到 S3 兼容对象存储（AWS S3 / MinIO / 各云 OSS 的 S3 接口）。
//
// 只用标准库实现 AWS Signature Version 4：PUT 上传（头部签名，负载 SHA-256）与 GET 预签名下载。
// 配置全部来自环境变量；未配置 MATRIX_BASTION_S3_BUCKET 时不启用，录像照旧只存本地 / NFS。
//
//	MATRIX_BASTION_S3_ENDPOINT        例如 https://s3.ap-east-1.amazonaws.com、http://minio:9000（必填）
//	MATRIX_BASTION_S3_REGION          默认 us-east-1
//	MATRIX_BASTION_S3_BUCKET          桶名（必填，设置即启用）
//	MATRIX_BASTION_S3_ACCESS_KEY      访问密钥（必填）
//	MATRIX_BASTION_S3_SECRET_KEY      私密密钥（必填）
//	MATRIX_BASTION_S3_SESSION_TOKEN   临时凭证（可选）
//	MATRIX_BASTION_S3_PREFIX          对象键前缀，默认 bastion-recordings/
//	MATRIX_BASTION_S3_PATH_STYLE      默认 true（MinIO 需要）；false 用虚拟主机风格 <bucket>.<host>
//	MATRIX_BASTION_S3_PRESIGN_SECONDS 预签名下载有效期，默认 300，范围 1–604800
//	MATRIX_BASTION_S3_DELETE_LOCAL    true 时上传成功后删除本地录像文件（默认保留）

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	s3Service       = "s3"
	s3Algorithm     = "AWS4-HMAC-SHA256"
	s3EmptySHA256   = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	s3UnsignedBody  = "UNSIGNED-PAYLOAD"
	s3MaxPresign    = 7 * 24 * time.Hour
	s3DefaultPrefix = "bastion-recordings/"
)

// S3Config 是对象存储配置。
type S3Config struct {
	Endpoint     string
	Region       string
	Bucket       string
	AccessKey    string
	SecretKey    string
	SessionToken string
	Prefix       string
	PathStyle    bool
	Presign      time.Duration
	DeleteLocal  bool
}

// s3ConfigFromEnv 读取配置；未设置桶名时返回 nil（不启用）。配置不完整时返回错误。
func s3ConfigFromEnv(lookup func(string) string) (*S3Config, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	get := func(k string) string { return strings.TrimSpace(lookup(k)) }
	c := &S3Config{
		Endpoint: get("MATRIX_BASTION_S3_ENDPOINT"), Region: get("MATRIX_BASTION_S3_REGION"),
		Bucket: get("MATRIX_BASTION_S3_BUCKET"), AccessKey: get("MATRIX_BASTION_S3_ACCESS_KEY"),
		SecretKey: get("MATRIX_BASTION_S3_SECRET_KEY"), SessionToken: get("MATRIX_BASTION_S3_SESSION_TOKEN"),
		Prefix: s3DefaultPrefix, PathStyle: true, Presign: 5 * time.Minute,
	}
	if c.Bucket == "" {
		return nil, nil
	}
	if v := get("MATRIX_BASTION_S3_PREFIX"); v != "" {
		c.Prefix = strings.TrimLeft(v, "/")
	}
	if c.Region == "" {
		c.Region = "us-east-1"
	}
	if v := get("MATRIX_BASTION_S3_PATH_STYLE"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, errors.New("MATRIX_BASTION_S3_PATH_STYLE must be true/false")
		}
		c.PathStyle = b
	}
	if v := get("MATRIX_BASTION_S3_DELETE_LOCAL"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return nil, errors.New("MATRIX_BASTION_S3_DELETE_LOCAL must be true/false")
		}
		c.DeleteLocal = b
	}
	if v := get("MATRIX_BASTION_S3_PRESIGN_SECONDS"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || time.Duration(n)*time.Second > s3MaxPresign {
			return nil, errors.New("MATRIX_BASTION_S3_PRESIGN_SECONDS must be 1–604800")
		}
		c.Presign = time.Duration(n) * time.Second
	}
	if c.Endpoint == "" || c.AccessKey == "" || c.SecretKey == "" {
		return nil, errors.New("MATRIX_BASTION_S3_ENDPOINT, _ACCESS_KEY and _SECRET_KEY are required when MATRIX_BASTION_S3_BUCKET is set")
	}
	u, err := url.Parse(c.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("MATRIX_BASTION_S3_ENDPOINT must be an http(s) URL")
	}
	return c, nil
}

// s3Client 是最小的 S3 客户端（PutObject + 预签名 GET）。
type s3Client struct {
	cfg  S3Config
	base *url.URL
	http *http.Client
	now  func() time.Time
}

func newS3Client(cfg S3Config) (*s3Client, error) {
	u, err := url.Parse(strings.TrimRight(cfg.Endpoint, "/"))
	if err != nil {
		return nil, err
	}
	return &s3Client{cfg: cfg, base: u, http: &http.Client{Timeout: 10 * time.Minute}, now: time.Now}, nil
}

// s3EscapePath 按 SigV4 规则对路径逐段 URI 编码（保留 "/"）。
func s3EscapePath(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = s3Escape(s)
	}
	return strings.Join(segs, "/")
}

// s3Escape 是 RFC 3986 未保留字符之外全部 %XX 编码（大写十六进制）。
func s3Escape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// objectURL 返回对象的 host 与规范路径。
func (c *s3Client) objectURL(key string) (host, path string) {
	key = strings.TrimLeft(key, "/")
	basePath := strings.TrimRight(c.base.Path, "/")
	if c.cfg.PathStyle {
		return c.base.Host, basePath + "/" + c.cfg.Bucket + "/" + key
	}
	return c.cfg.Bucket + "." + c.base.Host, basePath + "/" + key
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func sha256Hex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (c *s3Client) signingKey(date string) []byte {
	k := hmacSHA256([]byte("AWS4"+c.cfg.SecretKey), date)
	k = hmacSHA256(k, c.cfg.Region)
	k = hmacSHA256(k, s3Service)
	return hmacSHA256(k, "aws4_request")
}

func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, s3Escape(k)+"="+s3Escape(v))
		}
	}
	return strings.Join(parts, "&")
}

// signature 计算 SigV4 签名；headers 的键须为小写。
func (c *s3Client) signature(method, path string, query url.Values, headers map[string]string, payloadHash string, t time.Time) (signed, sig string) {
	names := make([]string, 0, len(headers))
	for k := range headers {
		names = append(names, k)
	}
	sort.Strings(names)
	var ch strings.Builder
	for _, k := range names {
		ch.WriteString(k + ":" + strings.Join(strings.Fields(headers[k]), " ") + "\n")
	}
	signed = strings.Join(names, ";")
	creq := strings.Join([]string{method, s3EscapePath(path), canonicalQuery(query), ch.String(), signed, payloadHash}, "\n")
	date := t.UTC().Format("20060102")
	scope := date + "/" + c.cfg.Region + "/" + s3Service + "/aws4_request"
	sts := strings.Join([]string{s3Algorithm, t.UTC().Format("20060102T150405Z"), scope, sha256Hex([]byte(creq))}, "\n")
	return signed, hex.EncodeToString(hmacSHA256(c.signingKey(date), sts))
}

// PutObject 上传对象。body 需可重读（*os.File 等），size 为其长度；负载 SHA-256 先流式计算。
func (c *s3Client) PutObject(ctx context.Context, key string, body io.ReadSeeker, size int64, contentType string) error {
	h := sha256.New()
	if _, err := io.Copy(h, body); err != nil {
		return err
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		return err
	}
	payload := hex.EncodeToString(h.Sum(nil))
	host, path := c.objectURL(key)
	t := c.now()
	headers := map[string]string{
		"host":                 host,
		"x-amz-content-sha256": payload,
		"x-amz-date":           t.UTC().Format("20060102T150405Z"),
		"content-type":         contentType,
	}
	if c.cfg.SessionToken != "" {
		headers["x-amz-security-token"] = c.cfg.SessionToken
	}
	signed, sig := c.signature(http.MethodPut, path, url.Values{}, headers, payload, t)
	u := url.URL{Scheme: c.base.Scheme, Host: host, Path: path, RawPath: s3EscapePath(path)}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, u.String(), io.NopCloser(body))
	if err != nil {
		return err
	}
	req.ContentLength = size
	for k, v := range headers {
		if k != "host" {
			req.Header.Set(k, v)
		}
	}
	req.Host = host
	req.Header.Set("Authorization", fmt.Sprintf("%s Credential=%s/%s/%s/%s/aws4_request, SignedHeaders=%s, Signature=%s",
		s3Algorithm, c.cfg.AccessKey, t.UTC().Format("20060102"), c.cfg.Region, s3Service, signed, sig))
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("S3 PUT %s: HTTP %d %s", key, resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

// PresignGet 返回对象的预签名 GET URL（查询串签名，UNSIGNED-PAYLOAD）。
func (c *s3Client) PresignGet(key string, expires time.Duration, filename string) string {
	if expires <= 0 || expires > s3MaxPresign {
		expires = 5 * time.Minute
	}
	host, path := c.objectURL(key)
	t := c.now()
	q := url.Values{}
	q.Set("X-Amz-Algorithm", s3Algorithm)
	q.Set("X-Amz-Credential", c.cfg.AccessKey+"/"+t.UTC().Format("20060102")+"/"+c.cfg.Region+"/"+s3Service+"/aws4_request")
	q.Set("X-Amz-Date", t.UTC().Format("20060102T150405Z"))
	q.Set("X-Amz-Expires", strconv.Itoa(int(expires/time.Second)))
	q.Set("X-Amz-SignedHeaders", "host")
	if c.cfg.SessionToken != "" {
		q.Set("X-Amz-Security-Token", c.cfg.SessionToken)
	}
	if filename != "" {
		q.Set("response-content-disposition", `attachment; filename="`+filename+`"`)
	}
	_, sig := c.signature(http.MethodGet, path, q, map[string]string{"host": host}, s3UnsignedBody, t)
	return c.base.Scheme + "://" + host + s3EscapePath(path) + "?" + canonicalQuery(q) + "&X-Amz-Signature=" + sig
}

// ---------- module wiring ----------

// recordingObjectKey 返回录像的对象键：<prefix><yyyy/mm/dd>/<文件名>。
func (m *Module) recordingObjectKey(s *Session) string {
	return m.s3.cfg.Prefix + s.StartedAt.UTC().Format("2006/01/02") + "/" + s.RecordingPath
}

// archiveRecording 在会话结束、录像 ready 后把录像上传到对象存储（未配置时什么都不做）。
// 失败只记日志：本地 / NFS 副本仍在，下载照常走本地。
func (m *Module) archiveRecording(id int64) {
	if m.s3 == nil || m.d == nil || m.d.DB == nil {
		return
	}
	m.workers.Add(1)
	go func() {
		defer m.workers.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		if err := m.uploadRecording(ctx, id); err != nil && m.d.Logger != nil {
			m.d.Logger.Warn("bastion: recording upload to object storage failed; local copy kept", "session", id, "error", err)
		}
	}()
}

func (m *Module) uploadRecording(ctx context.Context, id int64) error {
	s, err := queryOne[Session](ctx, m, `SELECT * FROM bastion_sessions WHERE id=$1`, id)
	if err != nil {
		return err
	}
	if s.RecordingObject != "" {
		return nil
	}
	f, err := m.openRecording(s)
	if err != nil {
		return err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return err
	}
	key := m.recordingObjectKey(s)
	if err := m.s3.PutObject(ctx, key, f, st.Size(), "application/x-asciicast"); err != nil {
		return err
	}
	if _, err := m.d.DB.Exec(ctx, `UPDATE bastion_sessions SET recording_object=$2 WHERE id=$1`, id, key); err != nil {
		return err
	}
	if m.s3.cfg.DeleteLocal {
		if root, err := safeRecordingRoot(m.recordDir); err == nil {
			_ = os.Remove(root + string(os.PathSeparator) + s.RecordingPath)
		}
	}
	return nil
}
