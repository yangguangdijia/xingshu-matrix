package backup

import (
	"errors"
	"regexp"
	"slices"
	"time"
)

var offlineRef = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
var offlineDigest = regexp.MustCompile(`^[a-f0-9]{64}$`)

const (
	OfflineLogical        = "logical"
	OfflinePITR           = "pitr"
	OfflineNewTarget      = "new"
	OfflineExistingTarget = "existing"
)

type OfflineDatabaseIdentity struct{ Cluster, Database string }

type OfflineRecoverySource struct {
	Identity      OfflineDatabaseIdentity
	PostgresMajor int
	Kind          string
	BackupRef     string
	BackupDigest  string
	SnapshotAt    time.Time
	// BaseUsableAt and WALCoveredThrough are supplied by an independently
	// verified catalog. A logical dump cannot establish WAL coverage.
	BaseUsableAt, WALCoveredThrough time.Time
	EvidenceVerified                bool
}

type OfflineRecoveryTarget struct {
	Identity      OfflineDatabaseIdentity
	PostgresMajor int
	State         string
	Isolated      bool
}

// AttachmentRef carries metadata only; references are opaque identifiers, not
// paths or URLs. Digests are supplied by the verified evidence catalog.
type AttachmentRef struct {
	Ref        string    `json:"ref"`
	Kind       string    `json:"kind"`
	Digest     string    `json:"sha256"`
	SizeBytes  uint64    `json:"size_bytes"`
	CapturedAt time.Time `json:"captured_at"`
}

type OfflineRecoveryRequest struct {
	Source         OfflineRecoverySource
	Target         OfflineRecoveryTarget
	TargetTime     time.Time
	KnownDatabases []OfflineDatabaseIdentity
	// InventoryVerified requires current, independently verified identities;
	// aliases for the same physical cluster must be resolved by the caller.
	InventoryVerified bool
	Attachments       []AttachmentRef
}

type OfflineRecoveryPlan struct {
	PreviewOnly       bool
	Kind              string
	Source, Target    OfflineDatabaseIdentity
	BackupRef         string
	TargetTime        time.Time
	Attachments       []AttachmentRef
	AttachmentBytes   uint64
	Steps             []string
	ReplicaBoundaries []ReplicaBoundary
}

// ReplicaBoundary describes existing ownership mechanisms; a restored database
// does not transfer open sockets, in-flight acknowledgments or live leases.
type ReplicaBoundary struct{ Component, Ownership, RecoveryRequirement string }

func offlineReplicaBoundaries() []ReplicaBoundary {
	return []ReplicaBoundary{
		{"host-agent", "registered owner and relay", "drain and reconnect agents; do not replay in-flight commands"},
		{"bastion", "owner lease and fencing token", "terminate or drain live sessions and reconcile recordings before cutover"},
		{"jobs", "database lease", "fence old workers and reconcile inherited running jobs before enabling new workers"},
		{"scheduler", "database advisory lock", "ensure only one environment is enabled; locks in different databases do not coordinate"},
	}
}

func validDatabase(id OfflineDatabaseIdentity) bool {
	return offlineRef.MatchString(id.Cluster) && offlineRef.MatchString(id.Database)
}

// PlanOfflineRecovery validates supplied metadata and emits an operator plan.
// It does not inspect storage, verify the actual bytes or generate commands.
func PlanOfflineRecovery(r OfflineRecoveryRequest) (OfflineRecoveryPlan, error) {
	s, t := r.Source, r.Target
	if !validDatabase(s.Identity) || !validDatabase(t.Identity) || s.Identity == t.Identity || !offlineRef.MatchString(s.BackupRef) || !offlineDigest.MatchString(s.BackupDigest) || !s.EvidenceVerified || s.PostgresMajor < 10 || s.PostgresMajor > 99 || t.PostgresMajor != s.PostgresMajor || s.SnapshotAt.IsZero() {
		return OfflineRecoveryPlan{}, errors.New("invalid or unverified offline recovery metadata")
	}
	if t.State != OfflineNewTarget || !t.Isolated {
		return OfflineRecoveryPlan{}, errors.New("only a newly allocated, isolated recovery target may be planned")
	}
	if !r.InventoryVerified || len(r.KnownDatabases) == 0 || len(r.KnownDatabases) > 10000 {
		return OfflineRecoveryPlan{}, errors.New("verified database inventory is required")
	}
	known := make(map[OfflineDatabaseIdentity]bool, len(r.KnownDatabases))
	for _, id := range r.KnownDatabases {
		if !validDatabase(id) || known[id] {
			return OfflineRecoveryPlan{}, errors.New("invalid or duplicate database identity")
		}
		known[id] = true
	}
	if !known[s.Identity] || known[t.Identity] {
		return OfflineRecoveryPlan{}, errors.New("source must exist and recovery target must not exist in inventory")
	}
	at := r.TargetTime
	switch s.Kind {
	case OfflineLogical:
		if !at.IsZero() && !at.Equal(s.SnapshotAt) {
			return OfflineRecoveryPlan{}, errors.New("logical backups restore only to the recorded snapshot time")
		}
		at = s.SnapshotAt
	case OfflinePITR:
		if s.Identity.Cluster == t.Identity.Cluster {
			return OfflineRecoveryPlan{}, errors.New("physical PITR requires a new isolated PostgreSQL cluster")
		}
		for id := range known {
			if id.Cluster == t.Identity.Cluster {
				return OfflineRecoveryPlan{}, errors.New("PITR target cluster already exists in inventory")
			}
		}
		if at.IsZero() || s.BaseUsableAt.IsZero() || s.WALCoveredThrough.IsZero() || s.BaseUsableAt.Before(s.SnapshotAt) || at.Before(s.BaseUsableAt) || at.After(s.WALCoveredThrough) {
			return OfflineRecoveryPlan{}, errors.New("PITR target is not covered by verified base backup and contiguous WAL")
		}
	default:
		return OfflineRecoveryPlan{}, errors.New("unsupported offline recovery kind")
	}
	items, n, err := offlineAttachments(r.Attachments, at)
	if err != nil {
		return OfflineRecoveryPlan{}, err
	}
	steps := []string{"independently reverify backup, target isolation and required key availability", "restore only into the new target under an approved maintenance plan", "verify recovered row counts, schema compatibility, audit chain and attachment digests", "drain old replicas and fence background workers before considering cutover", "retain the old database unchanged and keep cutover subject to separate approval"}
	return OfflineRecoveryPlan{PreviewOnly: true, Kind: s.Kind, Source: s.Identity, Target: t.Identity, BackupRef: s.BackupRef, TargetTime: at.UTC(), Attachments: items, AttachmentBytes: n, Steps: steps, ReplicaBoundaries: offlineReplicaBoundaries()}, nil
}

func offlineAttachments(items []AttachmentRef, at time.Time) ([]AttachmentRef, uint64, error) {
	if len(items) > 10000 {
		return nil, 0, errors.New("offline attachment manifest limit exceeded")
	}
	out := make([]AttachmentRef, 0, len(items))
	seen := map[string]bool{}
	var size uint64
	for _, a := range items {
		switch a.Kind {
		case "recording", "audit_archive", "attachment":
		default:
			return nil, 0, errors.New("unsupported attachment kind")
		}
		if !offlineRef.MatchString(a.Ref) || !offlineDigest.MatchString(a.Digest) || seen[a.Ref] || a.CapturedAt.IsZero() || a.CapturedAt.After(at) || a.SizeBytes > ^uint64(0)-size {
			return nil, 0, errors.New("invalid, duplicate or out-of-time attachment reference")
		}
		seen[a.Ref] = true
		size += a.SizeBytes
		a.CapturedAt = a.CapturedAt.UTC()
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b AttachmentRef) int {
		if a.Ref < b.Ref {
			return -1
		}
		if a.Ref > b.Ref {
			return 1
		}
		return 0
	})
	return out, size, nil
}
