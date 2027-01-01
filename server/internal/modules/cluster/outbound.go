package cluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/rest"
)

const clusterPrivateCIDRsEnv = "MATRIX_CLUSTER_PRIVATE_CIDRS"

var (
	errInvalidClusterServer = errors.New("cluster has an invalid API server address")
	errBlockedClusterServer = errors.New("cluster API server address is blocked by outbound policy")
	errClusterDNS           = errors.New("cluster API server address could not be resolved")
	errClusterDial          = errors.New("could not connect to cluster API server")
	errClusterProxy         = errors.New("cluster API server requires an environment proxy; configure an authorized NO_PROXY exclusion or use the cluster agent")
	errKubeconfigProxy      = errors.New("kubeconfig proxy-url is unsupported; use an authorized direct connection or the cluster agent")
	privateClusterRanges    = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("fc00::/7"),
	}
	reservedClusterRanges = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("3fff::/20"),
	}
	publicClusterIPv6 = netip.MustParsePrefix("2000::/3")
)

type clusterOutboundPolicy struct {
	private []netip.Prefix
	audit   *audit.Recorder
	log     *slog.Logger
}

func parseClusterPrivateCIDRs(raw string) ([]netip.Prefix, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var allowed []netip.Prefix
	entries := strings.Split(raw, ",")
	if len(entries) > 64 {
		return nil, errors.New("at most 64 private CIDRs are supported")
	}
	for i, value := range entries {
		p, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil || p.Addr().Is4In6() {
			return nil, fmt.Errorf("invalid private CIDR at position %d", i+1)
		}
		p = p.Masked()
		valid := false
		for _, private := range privateClusterRanges {
			if p.Bits() >= private.Bits() && private.Contains(p.Addr()) {
				valid = true
				break
			}
		}
		if !valid {
			return nil, fmt.Errorf("CIDR at position %d is not wholly within a private cluster range", i+1)
		}
		allowed = append(allowed, p)
	}
	return allowed, nil
}

func clusterServerURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") || strings.HasSuffix(u.Host, ":") {
		return nil, errInvalidClusterServer
	}
	host := u.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" || ip.Is6() != strings.HasPrefix(u.Host, "[") {
			return nil, errInvalidClusterServer
		}
	} else if strings.HasPrefix(u.Host, "[") || len(validation.IsDNS1123Subdomain(strings.TrimSuffix(strings.ToLower(host), "."))) != 0 {
		return nil, errInvalidClusterServer
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil, errInvalidClusterServer
		}
	}
	return u, nil
}

func clusterServerPort(u *url.URL) string {
	if port, err := strconv.ParseUint(u.Port(), 10, 16); err == nil {
		return strconv.FormatUint(port, 10)
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func blockedClusterHostname(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	return host == "localhost" || strings.HasSuffix(host, ".localhost") || host == "metadata" ||
		host == "metadata.google.internal" || host == "instance-data" || host == "instance-data.ec2.internal"
}

func (p clusterOutboundPolicy) permitIP(ip netip.Addr) (netip.Prefix, error) {
	ip = ip.Unmap()
	if ip.Zone() != "" || !ip.IsGlobalUnicast() {
		return netip.Prefix{}, errBlockedClusterServer
	}
	// Provider fabric/metadata endpoints can be inside an allowed private range or look public.
	switch ip.String() {
	case "168.63.129.16", "100.100.100.200", "fd00:ec2::254", "fd20:ce::254":
		return netip.Prefix{}, errBlockedClusterServer
	}
	for _, private := range privateClusterRanges {
		if private.Contains(ip) {
			for _, allowed := range p.private {
				if allowed.Contains(ip) {
					return allowed, nil
				}
			}
			return netip.Prefix{}, errBlockedClusterServer
		}
	}
	if ip.Is6() && !publicClusterIPv6.Contains(ip) {
		return netip.Prefix{}, errBlockedClusterServer
	}
	for _, reserved := range reservedClusterRanges {
		if reserved.Contains(ip) {
			return netip.Prefix{}, errBlockedClusterServer
		}
	}
	return netip.Prefix{}, nil
}

type clusterResolvedAddr struct {
	ip      netip.Addr
	private netip.Prefix
}

func (p clusterOutboundPolicy) resolve(ctx context.Context, host string) ([]clusterResolvedAddr, error) {
	if blockedClusterHostname(host) {
		return nil, errBlockedClusterServer
	}
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(host); err == nil {
		ips = []netip.Addr{ip}
	} else {
		lookupCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		var err error
		ips, err = net.DefaultResolver.LookupNetIP(lookupCtx, "ip", host)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil || len(ips) == 0 {
			return nil, errClusterDNS
		}
	}
	result := make([]clusterResolvedAddr, 0, len(ips))
	for _, ip := range ips {
		private, err := p.permitIP(ip)
		if err != nil {
			return nil, err
		}
		result = append(result, clusterResolvedAddr{ip: ip.Unmap(), private: private})
	}
	return result, nil
}

func (p clusterOutboundPolicy) auditPrivate(ctx context.Context, target *url.URL, cidr netip.Prefix, phase, id string, actor *int64) {
	if !cidr.IsValid() {
		return
	}
	host := net.JoinHostPort(target.Hostname(), clusterServerPort(target))
	if p.audit == nil {
		logger := p.log
		if logger == nil {
			logger = slog.Default()
		}
		logger.InfoContext(ctx, "cluster outbound private CIDR allowed", "resource_id", id, "phase", phase, "host", host, "cidr", cidr.String())
		return
	}
	detail, _ := json.Marshal(map[string]string{"host": host, "cidr": cidr.String(), "phase": phase})
	p.audit.Record(ctx, audit.Entry{Action: "cluster.outbound.allow_private", Resource: "cluster", ResourceID: id, UserID: actor, Detail: detail})
}

var clusterProxyFromEnvironment = utilnet.NewProxierWithNoProxyCIDR(http.ProxyFromEnvironment)

func directClusterTarget(raw string) (*url.URL, error) {
	target, err := clusterServerURL(raw)
	if err != nil {
		return nil, err
	}
	if blockedClusterHostname(target.Hostname()) {
		return nil, errBlockedClusterServer
	}
	if proxy, err := clusterProxyFromEnvironment(&http.Request{URL: target}); err != nil || proxy != nil {
		return nil, errClusterProxy
	}
	return target, nil
}

func (p clusterOutboundPolicy) validate(ctx context.Context, raw, phase, id string, actor *int64) error {
	target, err := directClusterTarget(raw)
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	addrs, err := p.resolve(ctx, target.Hostname())
	if err != nil {
		return httpx.BadRequest(err.Error())
	}
	seen := map[netip.Prefix]bool{}
	for _, a := range addrs {
		if a.private.IsValid() && !seen[a.private] {
			p.auditPrivate(ctx, target, a.private, phase, id, actor)
			seen[a.private] = true
		}
	}
	return nil
}

func noClusterProxy(*http.Request) (*url.URL, error) { return nil, nil }

type clusterOriginGuard struct {
	origin *url.URL
	next   http.RoundTripper
}

func (g clusterOriginGuard) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme != g.origin.Scheme || !strings.EqualFold(req.URL.Hostname(), g.origin.Hostname()) ||
		clusterServerPort(req.URL) != clusterServerPort(g.origin) || req.URL.User != nil ||
		(req.Host != "" && !strings.EqualFold(req.Host, req.URL.Host)) {
		return nil, errBlockedClusterServer
	}
	return g.next.RoundTrip(req)
}

func (g clusterOriginGuard) WrappedRoundTripper() http.RoundTripper { return g.next }

func (p clusterOutboundPolicy) apply(cfg *rest.Config, id string) error {
	target, err := directClusterTarget(cfg.Host)
	if err != nil {
		return err
	}
	if ip, err := netip.ParseAddr(target.Hostname()); err == nil {
		if _, err := p.permitIP(ip); err != nil {
			return err
		}
	}
	if cfg.Proxy != nil {
		return errKubeconfigProxy
	}
	cfg.Proxy = noClusterProxy
	cfg.Wrap(func(next http.RoundTripper) http.RoundTripper { return clusterOriginGuard{origin: target, next: next} })
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	cfg.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		n, portErr := strconv.ParseUint(port, 10, 16)
		if err != nil || portErr != nil || !strings.EqualFold(host, target.Hostname()) || strconv.FormatUint(n, 10) != clusterServerPort(target) {
			return nil, errBlockedClusterServer
		}
		ctx, cancel := context.WithTimeout(ctx, dialer.Timeout)
		defer cancel()
		addrs, err := p.resolve(ctx, target.Hostname())
		if err != nil {
			return nil, err
		}
		// Keep the URL hostname for HTTP/TLS, but dial only a checked IP, without a second lookup.
		for _, a := range addrs {
			p.auditPrivate(ctx, target, a.private, "dial", id, nil)
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(a.ip.String(), port))
			if err == nil {
				return conn, nil
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}
		return nil, errClusterDial
	}
	return nil
}
