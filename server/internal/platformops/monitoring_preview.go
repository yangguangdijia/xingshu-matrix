package platformops

import (
	"errors"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/metrics"
)

type LocalMonitoringOptions struct {
	Enabled               bool
	LoopbackTarget        string // an explicit synthetic loopback IP:port, not runtime configuration
	ScrapeIntervalSeconds int
	TimeoutSeconds        int
	BearerRequired        bool
}

type LocalMonitoringPreview struct {
	PreviewOnly bool   `json:"preview_only"`
	Enabled     bool   `json:"enabled"`
	ScrapeYAML  string `json:"scrape_yaml,omitempty"`
}

type localScrapeConfig struct {
	JobName              string              `yaml:"job_name"`
	MetricsPath          string              `yaml:"metrics_path"`
	ScrapeInterval       string              `yaml:"scrape_interval"`
	ScrapeTimeout        string              `yaml:"scrape_timeout"`
	Authorization        *localScrapeAuth    `yaml:"authorization,omitempty"`
	StaticConfigs        []localScrapeTarget `yaml:"static_configs"`
	MetricRelabelConfigs []localMetricKeep   `yaml:"metric_relabel_configs"`
}
type localScrapeAuth struct {
	Type            string `yaml:"type"`
	CredentialsFile string `yaml:"credentials_file"`
}
type localScrapeTarget struct {
	Targets []string `yaml:"targets"`
}
type localMetricKeep struct {
	SourceLabels []string `yaml:"source_labels"`
	Regex        string   `yaml:"regex"`
	Action       string   `yaml:"action"`
}

// RenderLocalMonitoring returns preview text only. It neither resolves a host
// nor opens a listener. It never accepts a URL, inline credential, or resource
// label: service self-monitoring is distinct from scoped resource metrics.
func RenderLocalMonitoring(opts LocalMonitoringOptions) (LocalMonitoringPreview, error) {
	out := LocalMonitoringPreview{PreviewOnly: true}
	if !opts.Enabled {
		return out, nil
	}
	host, port, err := net.SplitHostPort(opts.LoopbackTarget)
	if err != nil {
		return out, errors.New("monitoring preview requires a loopback IP and port")
	}
	addr, err := netip.ParseAddr(host)
	if err != nil || addr.Zone() != "" || !addr.Unmap().IsLoopback() {
		return out, errors.New("monitoring preview target must be loopback")
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || opts.ScrapeIntervalSeconds < 10 || opts.ScrapeIntervalSeconds > 300 || opts.TimeoutSeconds < 1 || opts.TimeoutSeconds >= opts.ScrapeIntervalSeconds {
		return out, errors.New("invalid monitoring preview port or scrape budget")
	}
	names := []string{metrics.JobQueueDepthName, metrics.AgentOnlineName, metrics.BastionSessionsActiveName, metrics.AuditUnchainedRowsName, metrics.WebSocketConnectionsName, metrics.DBPoolAcquiredName, metrics.DBPoolIdleName, metrics.DBPoolMaxName}
	for i := range names {
		names[i] = regexp.QuoteMeta(names[i])
	}
	config := localScrapeConfig{
		JobName: "matrix-self-local", MetricsPath: "/metrics",
		ScrapeInterval: strconv.Itoa(opts.ScrapeIntervalSeconds) + "s", ScrapeTimeout: strconv.Itoa(opts.TimeoutSeconds) + "s",
		StaticConfigs:        []localScrapeTarget{{Targets: []string{net.JoinHostPort(addr.Unmap().String(), strconv.FormatUint(n, 10))}}},
		MetricRelabelConfigs: []localMetricKeep{{SourceLabels: []string{"__name__"}, Regex: strings.Join(names, "|"), Action: "keep"}},
	}
	if opts.BearerRequired {
		config.Authorization = &localScrapeAuth{Type: "Bearer", CredentialsFile: "/path/to/local-metrics-token"}
	}
	data, err := yaml.Marshal(struct {
		ScrapeConfigs []localScrapeConfig `yaml:"scrape_configs"`
	}{[]localScrapeConfig{config}})
	if err != nil {
		return out, err
	}
	out.Enabled = true
	out.ScrapeYAML = string(data)
	return out, nil
}
