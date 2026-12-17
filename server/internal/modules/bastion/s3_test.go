package bastion

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

var awsExampleTime = time.Date(2013, 5, 24, 0, 0, 0, 0, time.UTC)

func awsExampleClient(pathStyle bool, endpoint string) *s3Client {
	c, _ := newS3Client(S3Config{Endpoint: endpoint, Region: "us-east-1", Bucket: "examplebucket",
		AccessKey: "AKIAIOSFODNN7EXAMPLE", SecretKey: "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", PathStyle: pathStyle})
	c.now = func() time.Time { return awsExampleTime }
	return c
}

// AWS 文档 "Signature Calculations for the Authorization Header" 中 PUT Object 示例。
func TestSigV4HeaderSignatureAWSExample(t *testing.T) {
	c := awsExampleClient(false, "https://s3.amazonaws.com")
	host, path := c.objectURL("test$file.text")
	if host != "examplebucket.s3.amazonaws.com" || path != "/test$file.text" {
		t.Fatalf("virtual-hosted url: %s %s", host, path)
	}
	signed, sig := c.signature(http.MethodPut, path, url.Values{}, map[string]string{
		"host":                 host,
		"date":                 "Fri, 24 May 2013 00:00:00 GMT",
		"x-amz-content-sha256": "44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072",
		"x-amz-date":           "20130524T000000Z",
		"x-amz-storage-class":  "REDUCED_REDUNDANCY",
	}, "44ce7dd67c959e0d3524ffac1771dfbba87d2b6b4b4e99e42034a8b803f8b072", awsExampleTime)
	if signed != "date;host;x-amz-content-sha256;x-amz-date;x-amz-storage-class" {
		t.Fatalf("signed headers: %s", signed)
	}
	if sig != "98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd" {
		t.Fatalf("signature mismatch: %s", sig)
	}
}

// AWS 文档 "Authenticating Requests: Using Query Parameters" 中预签名 GET 示例。
func TestSigV4PresignAWSExample(t *testing.T) {
	c := awsExampleClient(false, "https://s3.amazonaws.com")
	u := c.PresignGet("test.txt", 86400*time.Second, "")
	want := "https://examplebucket.s3.amazonaws.com/test.txt?X-Amz-Algorithm=AWS4-HMAC-SHA256" +
		"&X-Amz-Credential=AKIAIOSFODNN7EXAMPLE%2F20130524%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20130524T000000Z" +
		"&X-Amz-Expires=86400&X-Amz-SignedHeaders=host&X-Amz-Signature=aeeed9bbccd4d02ee5c0109b86d86835f995330da4c265957d157751f604d404"
	if u != want {
		t.Fatalf("presigned url\n got %s\nwant %s", u, want)
	}
}

func TestS3PutObjectAgainstFakeServer(t *testing.T) {
	var gotPath, gotAuth, gotSHA, gotType string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotSHA, gotType = r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("X-Amz-Content-Sha256"), r.Header.Get("Content-Type")
		gotBody, _ = io.ReadAll(r.Body)
		if r.Method != http.MethodPut || r.ContentLength != int64(len(gotBody)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := awsExampleClient(true, srv.URL)
	body := bytes.Repeat([]byte("asciicast "), 1000)
	if err := c.PutObject(context.Background(), "bastion-recordings/2026/12/16/12-abc.cast", bytes.NewReader(body), int64(len(body)), "application/x-asciicast"); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/examplebucket/bastion-recordings/2026/12/16/12-abc.cast" || !bytes.Equal(gotBody, body) || gotType != "application/x-asciicast" {
		t.Fatalf("path-style put: %s (%d bytes)", gotPath, len(gotBody))
	}
	if gotSHA != sha256Hex(body) || !strings.HasPrefix(gotAuth, "AWS4-HMAC-SHA256 Credential=AKIAIOSFODNN7EXAMPLE/20130524/us-east-1/s3/aws4_request, SignedHeaders=content-type;host;x-amz-content-sha256;x-amz-date, Signature=") {
		t.Fatalf("auth header: %s / %s", gotAuth, gotSHA)
	}
	// 服务端错误需返回错误（不能把录像标成已归档）
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte("<Error><Code>SignatureDoesNotMatch</Code></Error>"))
	}))
	defer bad.Close()
	if err := awsExampleClient(true, bad.URL).PutObject(context.Background(), "k", bytes.NewReader(nil), 0, "x"); err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected HTTP 403 error, got %v", err)
	}
}

func TestS3ConfigFromEnv(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if c, err := s3ConfigFromEnv(env(nil)); c != nil || err != nil {
		t.Fatal("no bucket means disabled, not an error")
	}
	if _, err := s3ConfigFromEnv(env(map[string]string{"MATRIX_BASTION_S3_BUCKET": "b"})); err == nil {
		t.Fatal("bucket without endpoint / keys must be rejected")
	}
	full := map[string]string{"MATRIX_BASTION_S3_BUCKET": "b", "MATRIX_BASTION_S3_ENDPOINT": "http://minio:9000",
		"MATRIX_BASTION_S3_ACCESS_KEY": "a", "MATRIX_BASTION_S3_SECRET_KEY": "s"}
	c, err := s3ConfigFromEnv(env(full))
	if err != nil || c.Region != "us-east-1" || !c.PathStyle || c.Prefix != s3DefaultPrefix || c.Presign != 5*time.Minute || c.DeleteLocal {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	full["MATRIX_BASTION_S3_PRESIGN_SECONDS"] = "999999999"
	if _, err := s3ConfigFromEnv(env(full)); err == nil {
		t.Fatal("presign over 7 days must be rejected")
	}
	full["MATRIX_BASTION_S3_PRESIGN_SECONDS"] = "60"
	full["MATRIX_BASTION_S3_ENDPOINT"] = "minio:9000"
	if _, err := s3ConfigFromEnv(env(full)); err == nil {
		t.Fatal("endpoint without scheme must be rejected")
	}
}

func TestS3EscapePath(t *testing.T) {
	if got := s3EscapePath("/a b/c+d/中.cast"); got != "/a%20b/c%2Bd/%E4%B8%AD.cast" {
		t.Fatalf("escape: %s", got)
	}
}
