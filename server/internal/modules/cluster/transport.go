package cluster

import (
	"net"
	"net/http"
	"time"

	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/client-go/rest"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/clustertransport"
)

func withClusterTransport(cfg *rest.Config) (*rest.Config, error) {
	if cfg.Transport != nil {
		return cfg, nil
	}
	tlsConfig, err := rest.TLSConfigFor(cfg)
	if err != nil {
		return nil, err
	}
	dial := cfg.Dial
	if dial == nil {
		dial = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext
	}
	base := &http.Transport{
		Proxy:               cfg.Proxy,
		DialContext:         dial,
		TLSClientConfig:     tlsConfig,
		DisableCompression:  cfg.DisableCompression,
		MaxIdleConnsPerHost: 25,
		TLSHandshakeTimeout: clustertransport.TLSHandshakeTimeout,
		IdleConnTimeout:     clustertransport.IdleConnTimeout,
	}
	pool := clustertransport.NewSplit(base, func(t *http.Transport) { utilnet.SetTransportDefaults(t) })
	copy := rest.CopyConfig(cfg)
	original := copy.WrapTransport
	copy.WrapTransport = func(next http.RoundTripper) http.RoundTripper {
		// SPDY has its own upgrader and must not be routed through an HTTP pool.
		if _, ok := next.(*http.Transport); ok {
			next = pool
		}
		if original != nil {
			next = original(next)
		}
		return next
	}
	return copy, nil
}
