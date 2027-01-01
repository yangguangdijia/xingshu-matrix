package clustertransport

import (
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	TLSHandshakeTimeout   = 10 * time.Second
	ResponseHeaderTimeout = 15 * time.Second
	IdleConnTimeout       = 90 * time.Second
)

// NewSplit applies a header deadline only to ordinary requests. configure runs
// after the transports diverge so protocol setup binds to the correct pool.
func NewSplit(base *http.Transport, configure func(*http.Transport)) http.RoundTripper {
	stream := base.Clone()
	stream.ResponseHeaderTimeout = 0
	base.ResponseHeaderTimeout = ResponseHeaderTimeout
	if configure != nil {
		configure(base)
		configure(stream)
	}
	return splitTransport{ordinary: base, stream: stream}
}

type splitTransport struct {
	ordinary *http.Transport
	stream   *http.Transport
}

func (t splitTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if streaming(req) {
		return t.stream.RoundTrip(req)
	}
	return t.ordinary.RoundTrip(req)
}

func (t splitTransport) CloseIdleConnections() {
	t.ordinary.CloseIdleConnections()
	t.stream.CloseIdleConnections()
}

func (t splitTransport) WrappedRoundTripper() http.RoundTripper { return t.ordinary }

func streaming(req *http.Request) bool {
	if req.Header.Get("Upgrade") != "" {
		return true
	}
	if req.Method != http.MethodGet {
		return false
	}
	path := strings.TrimRight(req.URL.Path, "/")
	query := req.URL.Query()
	return enabled(query, "watch") || strings.Contains(path, "/watch/") ||
		(strings.HasSuffix(path, "/log") && enabled(query, "follow"))
}

func enabled(query url.Values, key string) bool {
	for _, value := range query[key] {
		if strings.EqualFold(value, "true") || value == "1" || strings.EqualFold(value, "t") {
			return true
		}
	}
	return false
}
