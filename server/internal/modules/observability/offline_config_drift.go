package observability

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

var (
	ErrConfigDriftDenied  = errors.New("offline configuration comparison is not authorized")
	ErrConfigDriftInvalid = errors.New("invalid offline configuration projection")
)

const configDriftLimit = 256
const configDriftRuleVersion = "synthetic-config-drift/v1"

type ConfigDriftRequest struct {
	ClusterID                        int64
	Namespace                        string
	ProjectionID, Baseline, Observed uuid.UUID
}

type ConfigDriftGrant struct {
	TenantID, Version uuid.UUID
	SubjectID         int64
	Environment       string
	Synthetic         bool
}

// ConfigDriftAuthorizer authorizes the exact synthetic comparison and all
// field and ledger evidence it may disclose. A new Version is required for
// any change to scope, authorized resource bindings or evidence visibility.
type ConfigDriftAuthorizer func(context.Context, *rbac.Principal, ConfigDriftRequest) (ConfigDriftGrant, error)

// ConfigDriftLoader supplies only an already authorized local projection. It
// must not collect or pass raw configurations, secret-derived metadata, or
// unapproved evidence. Version and snapshot IDs identify immutable contents.
type ConfigDriftLoader func(context.Context, ConfigDriftRequest, ConfigDriftGrant) (ConfigDriftProjection, error)

type ConfigDriftProjection struct {
	Request            ConfigDriftRequest
	TenantID, Version  uuid.UUID
	Synthetic          bool
	Expected           []ConfigDriftKey
	Baseline, Observed ConfigDriftSnapshot
	Ledger             ConfigDriftLedger
}

type ConfigDriftSnapshot struct {
	ID         uuid.UUID
	Generation int64
	Complete   bool
	Facts      []ConfigDriftFact
}

// ConfigDriftKey uses an opaque pre-bound resource instance, not a name, IP or
// production identifier. Snapshot fields have a closed, typed allowlist.
type ConfigDriftKey struct {
	Kind       string // host or cluster; the adapter must prove the exact scope binding
	ResourceID uuid.UUID
	Field      ConfigDriftField
}

type ConfigDriftField string

const (
	ConfigHostNTPEnabled              ConfigDriftField = "host.ntp_enabled"
	ConfigHostIPForwarding            ConfigDriftField = "host.ip_forwarding"
	ConfigClusterReplicaCount         ConfigDriftField = "cluster.replica_count"
	ConfigClusterNetworkPolicyEnabled ConfigDriftField = "cluster.network_policy_enabled"
)

// ConfigDriftValue carries exactly one non-sensitive typed operand. No raw
// text, hash, Secret field, configuration path or payload is accepted.
type ConfigDriftValue struct {
	Bool  *bool
	Count *int64
}

type ConfigDriftFact struct {
	Key   ConfigDriftKey
	Value ConfigDriftValue
}

type ConfigDriftLedger struct {
	// Coverage certifies the exact comparison edge for these keys. If policy
	// can hide a relevant record, omit the key instead of certifying absence.
	Coverage []ConfigDriftKey
	Changes  []ConfigDriftChange
}

// ConfigDriftChange is the minimal authorized ledger projection for one
// exact verified edge. A planned change or a report without verification
// cannot establish the match. No time-window heuristic is used.
type ConfigDriftChange struct {
	ID                 uuid.UUID
	Key                ConfigDriftKey
	Baseline, Observed uuid.UUID
	Verified           bool
	Before, After      ConfigDriftValue
}

type ConfigDriftFinding struct {
	Key            ConfigDriftKey
	Classification string // registered_change, unregistered_drift, evidence_missing
	Reason         string
	Before, After  *ConfigDriftValue
	ChangeID       *uuid.UUID
}

type ConfigDriftResult struct {
	Baseline, Observed                     uuid.UUID
	BaselineGeneration, ObservedGeneration int64
	RuleVersion                            string
	Compared, Unchanged                    int
	Registered, Unregistered, Missing      int
	Findings                               []ConfigDriftFinding
}

type OfflineConfigDrift struct {
	authorize ConfigDriftAuthorizer
	load      ConfigDriftLoader
}

func NewOfflineConfigDrift(authorize ConfigDriftAuthorizer, load ConfigDriftLoader) (*OfflineConfigDrift, error) {
	if authorize == nil || load == nil {
		return nil, ErrConfigDriftDenied
	}
	return &OfflineConfigDrift{authorize: authorize, load: load}, nil
}

func (s *OfflineConfigDrift) Compare(ctx context.Context, r ConfigDriftRequest) (ConfigDriftResult, error) {
	p := rbac.FromContext(ctx)
	if s == nil || s.authorize == nil || s.load == nil || p == nil || p.UserID <= 0 || ctx.Err() != nil || !p.Can(PermAlertRead) || !p.Can("config:read") ||
		!p.CanCluster(r.ClusterID) || !p.CanNamespace(r.ClusterID, r.Namespace) || !p.CanIn("config:read", r.ClusterID, r.Namespace) {
		return ConfigDriftResult{}, ErrConfigDriftDenied
	}
	if r.ClusterID <= 0 || !rbac.ValidNamespace(r.Namespace) || r.ProjectionID == uuid.Nil || r.Baseline == uuid.Nil || r.Observed == uuid.Nil || r.Baseline == r.Observed {
		return ConfigDriftResult{}, ErrConfigDriftInvalid
	}
	g, err := s.authorize(ctx, p, r)
	if err != nil || ctx.Err() != nil || !g.Synthetic || g.TenantID == uuid.Nil || g.Version == uuid.Nil || g.SubjectID != p.UserID ||
		strings.TrimSpace(g.Environment) == "" || !p.CanEnv(g.Environment) {
		return ConfigDriftResult{}, ErrConfigDriftDenied
	}
	x, err := s.load(ctx, r, g)
	if err != nil || ctx.Err() != nil || !x.Synthetic || x.Request != r || x.TenantID != g.TenantID || x.Version != g.Version {
		return ConfigDriftResult{}, ErrConfigDriftDenied
	}
	if x.Baseline.ID != r.Baseline || x.Observed.ID != r.Observed || x.Baseline.Generation <= 0 || x.Observed.Generation <= x.Baseline.Generation {
		return ConfigDriftResult{}, ErrConfigDriftInvalid
	}
	result, err := compareConfigDrift(x)
	if err != nil {
		return ConfigDriftResult{}, err
	}
	if current, err := s.authorize(ctx, p, r); err != nil || ctx.Err() != nil || current != g {
		return ConfigDriftResult{}, ErrConfigDriftDenied
	}
	return result, nil
}

func validConfigDriftKey(k ConfigDriftKey) bool {
	if k.ResourceID == uuid.Nil {
		return false
	}
	switch k.Field {
	case ConfigHostNTPEnabled, ConfigHostIPForwarding:
		return k.Kind == "host"
	case ConfigClusterReplicaCount, ConfigClusterNetworkPolicyEnabled:
		return k.Kind == "cluster"
	default:
		return false
	}
}

func validConfigDriftValue(k ConfigDriftKey, v ConfigDriftValue) bool {
	if k.Field == ConfigClusterReplicaCount {
		return v.Bool == nil && v.Count != nil && *v.Count >= 0 && *v.Count <= 100000
	}
	return v.Bool != nil && v.Count == nil
}

func configDriftSnapshotIndex(x ConfigDriftSnapshot, allowed map[ConfigDriftKey]bool) (map[ConfigDriftKey]ConfigDriftValue, error) {
	if len(x.Facts) > len(allowed) {
		return nil, ErrConfigDriftInvalid
	}
	byKey := make(map[ConfigDriftKey]ConfigDriftValue, len(x.Facts))
	for _, f := range x.Facts {
		if !allowed[f.Key] {
			return nil, ErrConfigDriftDenied
		}
		if _, exists := byKey[f.Key]; exists || !validConfigDriftValue(f.Key, f.Value) {
			return nil, ErrConfigDriftInvalid
		}
		byKey[f.Key] = copyConfigDriftValue(f.Value)
	}
	return byKey, nil
}

func copyConfigDriftValue(v ConfigDriftValue) ConfigDriftValue {
	if v.Bool != nil {
		b := *v.Bool
		return ConfigDriftValue{Bool: &b}
	}
	n := *v.Count
	return ConfigDriftValue{Count: &n}
}

func sameConfigDriftValue(a, b ConfigDriftValue) bool {
	if a.Bool != nil && b.Bool != nil {
		return *a.Bool == *b.Bool
	}
	return a.Count != nil && b.Count != nil && *a.Count == *b.Count
}

func configDriftKeyOrder(a, b ConfigDriftKey) int {
	return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.ResourceID.String(), b.ResourceID.String()), cmp.Compare(a.Field, b.Field))
}

func configDriftRoster(expected []ConfigDriftKey) ([]ConfigDriftKey, map[ConfigDriftKey]bool, error) {
	if len(expected) < 1 || len(expected) > configDriftLimit {
		return nil, nil, ErrConfigDriftInvalid
	}
	keys := slices.Clone(expected)
	slices.SortFunc(keys, configDriftKeyOrder)
	allowed := make(map[ConfigDriftKey]bool, len(keys))
	for _, k := range keys {
		if !validConfigDriftKey(k) || allowed[k] {
			return nil, nil, ErrConfigDriftInvalid
		}
		allowed[k] = true
	}
	return keys, allowed, nil
}
