// Package matrixclient is a read-only client for the Matrix stable contract.
// It loads an exported snapshot from local bytes; it does not fetch discovery.
package matrixclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

const contractVersion = "1"
const maxResponseBytes = 16 << 20

var routeSegment = regexp.MustCompile(`^(?:[a-zA-Z0-9_.-]+|\{[a-zA-Z0-9_-]+\})$`)

type endpoint struct {
	path   string
	params map[string]string
}

// Client is safe for concurrent use after construction. Credentials are sent
// only to the explicitly configured origin; redirects are not followed.
type Client struct {
	base  url.URL
	token string
	http  *http.Client
	gets  map[string]endpoint
}

// New creates a local contract client without making a network request. baseURL
// is the Matrix origin, optionally with a reverse-proxy prefix (not /api/v1).
func New(baseURL, token string, snapshot []byte, transport *http.Client) (*Client, error) {
	u, err := url.Parse(baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" || !validPrefix(u.Path) {
		return nil, errors.New("matrix client requires an http(s) origin and optional plain path prefix")
	}
	if token == "" || strings.IndexFunc(token, func(r rune) bool { return r < 33 || r > 126 }) >= 0 {
		return nil, errors.New("matrix client requires a bearer token without whitespace")
	}
	gets, err := readGets(snapshot)
	if err != nil {
		return nil, err
	}
	h := http.Client{Timeout: 30 * time.Second}
	if transport != nil {
		h = *transport
	}
	h.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	u.Path = strings.TrimSuffix(u.Path, "/")
	return &Client{base: *u, token: token, http: &h, gets: gets}, nil
}

func validPrefix(path string) bool {
	if path == "" || path == "/" {
		return true
	}
	for _, part := range strings.Split(strings.Trim(path, "/"), "/") {
		if !routeSegment.MatchString(part) || part == "." || part == ".." || strings.HasPrefix(part, "{") {
			return false
		}
	}
	return !strings.HasPrefix(path, "//") && !strings.HasSuffix(path, "//")
}

func readGets(snapshot []byte) (map[string]endpoint, error) {
	var doc struct {
		OpenAPI string `json:"openapi"`
		Kind    string `json:"x-matrix-contract-snapshot"`
		Paths   map[string]map[string]struct {
			ID        string `json:"operationId"`
			Stability string `json:"x-stability"`
			Params    []struct {
				Name string `json:"name"`
				In   string `json:"in"`
			} `json:"parameters"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(snapshot, &doc); err != nil {
		return nil, fmt.Errorf("decode stable snapshot: %w", err)
	}
	if doc.OpenAPI != "3.0.3" || doc.Kind != "matrix-stable-v1" {
		return nil, errors.New("matrix client requires a matrix-stable-v1 snapshot")
	}
	out := map[string]endpoint{}
	for path, methods := range doc.Paths {
		op, ok := methods["get"]
		if !ok {
			continue
		}
		if op.Stability != "stable" || op.ID == "" || !strings.HasPrefix(path, "/api/v1/") {
			return nil, errors.New("invalid stable GET operation")
		}
		if _, exists := out[op.ID]; exists {
			return nil, errors.New("duplicate stable operation ID")
		}
		params := map[string]string{}
		for _, p := range op.Params {
			if p.In == "path" {
				if _, exists := params[p.Name]; exists {
					return nil, errors.New("duplicate path parameter")
				}
				params[p.Name] = ""
			}
		}
		for _, part := range strings.Split(path[1:], "/") {
			if !routeSegment.MatchString(part) || part == "." || part == ".." {
				return nil, errors.New("invalid stable route path")
			}
			if strings.HasPrefix(part, "{") {
				name := part[1 : len(part)-1]
				if prev, ok := params[name]; !ok || prev != "" {
					return nil, errors.New("invalid stable route path parameter")
				}
				params[name] = part
			}
		}
		for _, part := range params {
			if part == "" {
				return nil, errors.New("unused stable route path parameter")
			}
		}
		out[op.ID] = endpoint{path: path, params: params}
	}
	if len(out) == 0 {
		return nil, errors.New("snapshot has no stable GET operations")
	}
	return out, nil
}

// APIError reports HTTP and Matrix business status independently. Error text
// omits the server message and token; Message is available to the caller.
type APIError struct {
	Status    int
	Code      int
	Message   string
	RequestID string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("matrix API: HTTP %d, code %d", e.Status, e.Code)
}

// Get calls a stable operation by OpenAPI operationId. dst may be nil to
// discard data or a pointer accepted by json.Unmarshal. requestID is optional.
func (c *Client) Get(ctx context.Context, operationID string, pathParams map[string]string, query url.Values, requestID string, dst any) error {
	op, ok := c.gets[operationID]
	if !ok {
		return errors.New("unknown stable GET operation")
	}
	if len(pathParams) != len(op.params) {
		return errors.New("incorrect path parameter count")
	}
	segments := strings.Split(op.path, "/")
	for i, part := range segments {
		if !strings.HasPrefix(part, "{") {
			continue
		}
		name := part[1 : len(part)-1]
		value := pathParams[name]
		if value == "" || strings.ContainsAny(value, "/\\%\x00") || value == "." || value == ".." {
			return fmt.Errorf("missing or invalid path parameter %s", name)
		}
		segments[i] = value
	}
	u := c.base
	u.Path += strings.Join(segments, "/")
	u.RawQuery = query.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Contract-Version", contractVersion)
	if requestID == "" {
		var id [16]byte
		if _, err := rand.Read(id[:]); err != nil {
			return fmt.Errorf("generate Matrix request ID: %w", err)
		}
		requestID = hex.EncodeToString(id[:])
	}
	req.Header.Set("X-Request-Id", requestID)
	res, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	rid := res.Header.Get("X-Request-Id")
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return err
	}
	if len(body) > maxResponseBytes {
		return errors.New("matrix API response exceeds 16 MiB")
	}
	var env struct {
		Code      *int            `json:"code"`
		Message   *string         `json:"message"`
		Data      json.RawMessage `json:"data"`
		RequestID string          `json:"request_id"`
	}
	decodeErr := json.Unmarshal(body, &env)
	if rid == "" {
		rid = env.RequestID
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 || env.Code != nil && *env.Code != 0 {
		apiErr := &APIError{Status: res.StatusCode, RequestID: rid}
		if decodeErr == nil && env.Code != nil {
			apiErr.Code = *env.Code
		}
		if decodeErr == nil && env.Message != nil {
			apiErr.Message = *env.Message
		}
		return apiErr
	}
	if decodeErr != nil || env.Code == nil || env.Message == nil || env.Data == nil {
		return errors.New("matrix API returned an invalid response envelope")
	}
	if dst != nil {
		return json.Unmarshal(env.Data, dst)
	}
	return nil
}
