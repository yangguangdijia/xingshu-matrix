// Package app defines the contract between the platform core and feature
// modules (cluster, hosts/agent, bastion, observability, cicd, middleware, ...).
//
// A module is a value implementing Module, listed in internal/modules/registry.go.
// At startup the core:
//  1. applies the module's embedded migrations (tracked per module name),
//  2. registers its permissions (optional PermissionProvider),
//  3. calls Register with the authenticated /api/v1 router group,
//  4. calls Start (optional Starter) for background workers, and Stop on shutdown.
//
// Modules must not import each other's internals; they talk to the core only
// through Deps.
package app

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"
	"k8s.io/client-go/rest"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/ai"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/audit"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/config"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/crypto"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/jobs"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/settings"
)

// Deps are the shared core services handed to every module.
type Deps struct {
	// DB is the PostgreSQL pool. Use store.InTx for transactions.
	DB *pgxpool.Pool
	// Cfg is the loaded server configuration (read-only).
	Cfg *config.Config
	// Crypto encrypts secrets at rest (kubeconfigs, host passwords, tokens).
	Crypto *crypto.Cipher
	// Audit records explicit audit events (write HTTP requests are recorded
	// automatically; use audit.SetResource / audit.SetDetail to enrich them).
	Audit *audit.Recorder
	// Approval gates production changes: call Approval.Gate before a write on
	// an environment and register a ticket type whose handler performs it.
	Approval *approval.Service
	// Jobs is optional. Modules opt in to registering their own handlers.
	Jobs *jobs.PgStore
	// AITools is the AI tool-calling registry; register read tools freely and
	// mark state-changing tools RequiresConfirmation.
	AITools *ai.ToolRegistry
	// AI is the shared model service. Background diagnoses disable tool calls.
	AI *ai.Service
	// HostDiagnostics exposes bounded, read-only telemetry from enrolled agents.
	HostDiagnostics HostDiagnosticProvider
	// HostDiagnosticInspector runs the agent's fixed, bounded, read-only host inspection.
	HostDiagnosticInspector HostDiagnosticInspectionProvider
	// RemoteExec runs bounded, non-interactive commands on bastion-managed assets
	// (set by the bastion module during Register; read lazily). nil when absent.
	RemoteExec RemoteExecProvider
	// Components installs reviewed catalog components into clusters (set by the
	// cluster module during Register; read lazily). nil when absent.
	Components ComponentInstaller
	// Logger is a structured logger scoped with module=<Name()>.
	Logger *slog.Logger

	// RBAC exposes env policies (RBAC.RequiresApproval) and the permission
	// catalog. Use rbac.RequirePerm / rbac.RequireEnvPerm as route middleware.
	RBAC *rbac.Service
	// Settings is the key/value settings store (secrets encrypted).
	Settings *settings.Service
	// Public is the unauthenticated /api/v1 group, for webhooks (Alertmanager)
	// and agent enrolment. Every handler on it must authenticate the caller itself.
	Public *gin.RouterGroup
	// Metrics registers module Prometheus collectors (served on /metrics).
	Metrics prometheus.Registerer
	// Redis is the shared cache/lock client; nil when redis.addr is not configured.
	Redis *redis.Client

	// Clusters is set by the cluster module during Register. Other modules must
	// read it lazily (at request or job time), never during their own Register.
	Clusters ClusterAccess
	// ClusterRenameHooks run inside the cluster rename transaction, so stored
	// references to a cluster name stay consistent with the registry.
	ClusterRenameHooks []ClusterRenameHook
}

// ConnectMode values for registered clusters.
const (
	ClusterConnectKubeconfig = "kubeconfig"
	ClusterConnectAgent      = "agent"
)

// ClusterRef identifies a registered cluster. Name may change; ID never does.
type ClusterRef struct {
	ID          int64
	Name        string
	Env         string
	ConnectMode string
}

// ErrClusterNotFound, ErrClusterOffline and ErrNoKubeconfig are returned by ClusterAccess.
var (
	ErrClusterNotFound = fmt.Errorf("cluster not found")
	ErrClusterOffline  = fmt.Errorf("cluster agent is not connected")
	ErrNoKubeconfig    = fmt.Errorf("cluster has no stored kubeconfig")
)

// ClusterAccess lets modules reach registered clusters without handling stored
// credentials. Callers enforce their own RBAC and environment checks.
type ClusterAccess interface {
	Cluster(ctx context.Context, id int64) (ClusterRef, error)
	// RESTConfig returns a fresh copy the caller may mutate. For agent clusters it
	// points at the tunnel; it returns ErrClusterOffline when no agent is connected.
	RESTConfig(ctx context.Context, id int64) (*rest.Config, error)
	// Kubeconfig returns stored kubeconfig bytes, or ErrNoKubeconfig for agent clusters.
	Kubeconfig(ctx context.Context, id int64) ([]byte, error)
}

// ClusterRenameHook updates a module's stored references to a renamed cluster.
type ClusterRenameHook func(ctx context.Context, tx pgx.Tx, id int64, oldName, newName string) error

// RemoteExecRequest is one non-interactive command on a bastion asset. The
// bastion applies its command filter (deny / approval rules), records the
// session and audits it exactly like an interactive session.
type RemoteExecRequest struct {
	AssetID   int64
	AccountID int64 // 0 = the asset's default privileged account the caller may use
	Command   string
	Timeout   time.Duration // capped by the provider (max 30m)
	Reason    string        // shown in the session record, e.g. "aiops case #12 step 3"
	// RequestApproval: when the command hits an "approve" filter rule, submit a
	// command approval ticket (bastion.command) instead of failing; the result
	// carries ApprovalTicketID and nothing is executed.
	RequestApproval bool
	// ApprovalTicketID redeems an approved ticket from an earlier call with the
	// same asset, account and command. Each ticket can be redeemed once.
	ApprovalTicketID int64
}

// RemoteExecResult is the bounded outcome of RemoteExec.
type RemoteExecResult struct {
	ExitCode  int
	Output    string // combined stdout/stderr, truncated to 256 KiB, secrets masked
	Truncated bool
	SessionID string // bastion session (recording) id
	Blocked   string // non-empty when the command filter denied it (reason)
	// ApprovalTicketID / ApprovalStatus are set when an approval was requested
	// (status "pending") or redeemed (status "approved").
	ApprovalTicketID int64
	ApprovalStatus   string
	Duration         time.Duration
}

// AssetOnboardRequest registers a host given by address and credential (for
// example typed into the AI assistant). The password/key is encrypted at rest
// and never returned.
type AssetOnboardRequest struct {
	Name       string
	Address    string
	Port       int
	Env        string
	Username   string
	Password   string
	PrivateKey string
	Node       string // asset tree node path, optional
}

// AssetRef identifies a bastion asset + account usable by RemoteExec.
type AssetRef struct {
	AssetID   int64
	AccountID int64
	Name      string
	Address   string
	Env       string
	Reachable bool
	OS        string // filled by a read-only probe when reachable
}

// RemoteExecProvider is implemented by the bastion module.
type RemoteExecProvider interface {
	RemoteExec(ctx context.Context, p *rbac.Principal, req RemoteExecRequest) (RemoteExecResult, error)
	OnboardAsset(ctx context.Context, p *rbac.Principal, req AssetOnboardRequest) (AssetRef, error)
	ResolveAsset(ctx context.Context, p *rbac.Principal, assetID int64) (AssetRef, error)
}

// ComponentInstallRequest installs or upgrades one catalog component.
type ComponentInstallRequest struct {
	ClusterID int64
	Key       string            // catalog key
	Version   string            // empty = recommended
	Values    map[string]string // reviewed ConfigurationFields only
}

// ComponentStatus is a component's state in a cluster.
type ComponentStatus struct {
	Key                 string
	Tier                string // required | recommended | optional
	Installed           bool
	Healthy             bool
	Version             string
	Message             string
	MissingDependencies []string
}

// ComponentInstaller is implemented by the cluster module. Install returns a
// job/operation id; callers poll Status.
type ComponentInstaller interface {
	InstallComponent(ctx context.Context, p *rbac.Principal, req ComponentInstallRequest) (string, error)
	ComponentStatus(ctx context.Context, clusterID int64, key string) (ComponentStatus, error)
}

// HostDiagnosticProvider maps Kubernetes node addresses to enrolled agents and
// returns their latest bounded telemetry. Implementations must not run commands.
type HostDiagnosticProvider interface {
	Snapshot(ctx context.Context, env string, nodeIPs []string) (HostDiagnosticLookup, error)
}

type HostDiagnosticInspectionProvider interface {
	Inspect(ctx context.Context, env string, nodeIPs []string) (HostDiagnosticInspection, error)
}

type HostDiagnosticInspection struct {
	Status     string
	CapturedAt time.Time
	Output     string
}

type HostDiagnosticLookup struct {
	Status   string
	Snapshot HostDiagnosticSnapshot
}

type HostDiagnosticSnapshot struct {
	Name         string
	IP           string
	AgentVersion string
	LastSeenAt   time.Time
	OS           string
	Platform     string
	PlatformVer  string
	Kernel       string
	Arch         string
	CPUCores     int
	CPUPercent   float64
	Load1        float64
	MemTotal     uint64
	MemUsed      uint64
	MemPercent   float64
	Uptime       uint64
	Disks        []HostDiagnosticDisk
}

type HostDiagnosticDisk struct {
	Mount   string
	FSType  string
	Total   uint64
	Used    uint64
	Percent float64
}

// Module is a pluggable feature module.
type Module interface {
	// Name is a unique, stable, lowercase identifier ("cluster", "cicd"). It
	// keys the module's migration history, so never rename a shipped module.
	Name() string
	// Migrations returns an fs.FS whose root holds NNNN_name.up.sql files
	// (typically via //go:embed migrations/*.sql + fs.Sub), or nil.
	Migrations() fs.FS
	// Register mounts the module's routes on r, the authenticated /api/v1
	// group (auth + forced-password-change gate + audit already applied).
	Register(r *gin.RouterGroup, d *Deps)
}

// PermissionProvider is implemented by modules that define permissions
// (shown in the role editor). Use rbac.P(module, resource, action, desc).
type PermissionProvider interface {
	Permissions() []rbac.Permission
}

// Starter is implemented by modules with background workers (informers,
// agent hubs, schedulers). ctx is cancelled on shutdown.
type Starter interface {
	Start(ctx context.Context, d *Deps) error
}

// Stopper is implemented by modules that need explicit cleanup on shutdown.
type Stopper interface {
	Stop(ctx context.Context) error
}

// Validate checks module names are unique, well-formed and not reserved.
func Validate(mods []Module) error {
	seen := map[string]bool{}
	for _, m := range mods {
		n := m.Name()
		if !moduleNameRe.MatchString(n) {
			return fmt.Errorf("app: invalid module name %q (want ^[a-z][a-z0-9_]{1,31}$)", n)
		}
		if n == "core" {
			return fmt.Errorf("app: module name %q is reserved", n)
		}
		if seen[n] {
			return fmt.Errorf("app: duplicate module name %q", n)
		}
		seen[n] = true
	}
	return nil
}

var moduleNameRe = regexp.MustCompile(`^[a-z][a-z0-9_]{1,31}$`)
