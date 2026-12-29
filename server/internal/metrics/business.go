package metrics

import (
	"errors"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	JobQueueDepthName         = "matrix_jobs_by_status"
	AgentOnlineName           = "matrix_agent_online"
	BastionSessionsActiveName = "matrix_bastion_sessions_active"
	AuditUnchainedRowsName    = "matrix_audit_unchained_rows"
	WebSocketConnectionsName  = "matrix_ws_connections"
	DBPoolAcquiredName        = "matrix_db_pool_acquired"
	DBPoolIdleName            = "matrix_db_pool_idle"
	DBPoolMaxName             = "matrix_db_pool_max"
)

// BusinessCounts contains only already available aggregate data. Nil means
// unavailable, not zero. It accepts neither labels nor object identifiers.
type BusinessCounts struct {
	AgentsOnline, BastionSessionsActive, AuditUnchainedRows, WebSocketConnections *uint64
	DBPool                                                                        *DBPoolCounts
}

type DBPoolCounts struct{ Acquired, Idle, Max uint64 }

type businessValue struct {
	value     uint64
	available bool
}

// BusinessCollector is opt-in: it neither queries dependencies nor registers
// with the platform registry. The injecting caller owns its lifetime.
type BusinessCollector struct {
	mu          sync.RWMutex
	descriptors [7]*prometheus.Desc
	values      [7]businessValue
}

func NewBusinessCollector() *BusinessCollector {
	return &BusinessCollector{descriptors: [7]*prometheus.Desc{
		prometheus.NewDesc(AgentOnlineName, "Online agents in the injected local snapshot.", nil, nil),
		prometheus.NewDesc(BastionSessionsActiveName, "Active bastion sessions in the injected local snapshot.", nil, nil),
		prometheus.NewDesc(AuditUnchainedRowsName, "Unchained audit rows in the injected local snapshot.", nil, nil),
		prometheus.NewDesc(WebSocketConnectionsName, "WebSocket connections in the injected local snapshot.", nil, nil),
		prometheus.NewDesc(DBPoolAcquiredName, "Acquired database connections in the injected local snapshot.", nil, nil),
		prometheus.NewDesc(DBPoolIdleName, "Idle database connections in the injected local snapshot.", nil, nil),
		prometheus.NewDesc(DBPoolMaxName, "Maximum database connections in the injected local snapshot.", nil, nil),
	}}
}

const maxExactMetricCount = 1 << 53

// ReplaceSnapshot replaces all observations atomically. Missing fields remove
// their series instead of reporting a misleading zero or retaining stale data.
func (b *BusinessCollector) ReplaceSnapshot(in BusinessCounts) error {
	var values [7]businessValue
	for i, v := range []*uint64{in.AgentsOnline, in.BastionSessionsActive, in.AuditUnchainedRows, in.WebSocketConnections} {
		if v == nil {
			continue
		}
		if *v > maxExactMetricCount {
			return errors.New("business metric count exceeds exact gauge range")
		}
		values[i] = businessValue{*v, true}
	}
	if pool := in.DBPool; pool != nil {
		if pool.Max == 0 || pool.Max > maxExactMetricCount || pool.Acquired > pool.Max || pool.Idle > pool.Max-pool.Acquired {
			return errors.New("invalid business metric pool counts")
		}
		values[4], values[5], values[6] = businessValue{pool.Acquired, true}, businessValue{pool.Idle, true}, businessValue{pool.Max, true}
	}
	b.mu.Lock()
	b.values = values
	b.mu.Unlock()
	return nil
}

func (b *BusinessCollector) Describe(out chan<- *prometheus.Desc) {
	for _, d := range b.descriptors {
		out <- d
	}
}

func (b *BusinessCollector) Collect(out chan<- prometheus.Metric) {
	b.mu.RLock()
	values := b.values
	b.mu.RUnlock()
	for i, v := range values {
		if v.available {
			out <- prometheus.MustNewConstMetric(b.descriptors[i], prometheus.GaugeValue, float64(v.value))
		}
	}
}
