package cluster

import (
	"crypto/tls"
	"net/http"
	"net/url"
	"time"

	"k8s.io/apimachinery/pkg/util/httpstream/spdy"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
)

func clusterSPDYExecutor(cfg *rest.Config, method string, target *url.URL) (remotecommand.Executor, error) {
	if cfg.Dial == nil {
		// The agent listener is an authenticated, hub-created loopback endpoint.
		return remotecommand.NewSPDYExecutor(cfg, method, target)
	}
	cfgTLS, err := rest.TLSConfigFor(cfg)
	if err != nil {
		return nil, err
	}
	if cfgTLS == nil && target.Scheme == "https" {
		// DialURL requires a non-nil TLS config with a custom dialer to keep verification enabled.
		cfgTLS = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	// client-go's default SPDY constructor does not forward rest.Config.Dial.
	base := &http.Transport{DialContext: cfg.Dial, TLSClientConfig: cfgTLS}
	upgrader, err := spdy.NewRoundTripperWithConfig(spdy.RoundTripperConfig{
		UpgradeTransport: base, PingPeriod: 5 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	rt, err := rest.HTTPWrappersForConfig(cfg, upgrader)
	if err != nil {
		return nil, err
	}
	return remotecommand.NewSPDYExecutorRejectRedirects(rt, upgrader, method, target)
}
