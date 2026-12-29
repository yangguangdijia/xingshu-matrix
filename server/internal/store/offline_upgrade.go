package store

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var offlineVersionPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})(?:\.(0|[1-9][0-9]{0,5}))?$`)
var offlineModulePattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,62}$`)
var offlineMigrationName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
var offlineMigrationDigest = regexp.MustCompile(`^[0-9a-f]{64}$`)

type OfflineUpgradeSource struct {
	Module     string
	Migrations []Migration // target bundle in migrator module order, never a path
	Applied    []OfflineAppliedMigration
}

type OfflineAppliedMigration struct {
	Version  int
	Checksum string
}

type OfflineUpgradeRequest struct {
	CurrentVersion, TargetVersion           string
	HostAgentVersions, ClusterAgentVersions []string
	Sources                                 []OfflineUpgradeSource
	// InventoryVerified attests that the target release bundle and the full
	// applied inventory were independently checked, including module membership.
	InventoryVerified                     bool
	AvailableDiskBytes, RequiredDiskBytes uint64
	MaintenanceWindow                     bool
	Backup                                *OfflineUpgradeBackup
}

type OfflineUpgradeBackup struct {
	Reference, ApplicationVersion string
	SHA256                        string
	Verified                      bool
}

type OfflinePendingMigration struct {
	Module               string
	Version              int
	Name, Classification string
}
type OfflineUpgradePlan struct {
	PreviewOnly                   bool
	CurrentVersion, TargetVersion string
	Pending                       []OfflinePendingMigration
	RequiresMaintenance           bool
	Rollback                      OfflineRollbackPlan
}

type OfflineRollbackPlan struct {
	Mode, BackupReference string
	Steps                 []string
}

type offlineVersion struct{ major, minor, patch int }

func parseOfflineVersion(s string) (offlineVersion, error) {
	m := offlineVersionPattern.FindStringSubmatch(s)
	if m == nil {
		return offlineVersion{}, errors.New("invalid version; expected vMAJOR.MINOR[.PATCH]")
	}
	major, _ := strconv.Atoi(m[1])
	minor, _ := strconv.Atoi(m[2])
	patch, _ := strconv.Atoi(m[3])
	return offlineVersion{major, minor, patch}, nil
}

func (v offlineVersion) String() string { return fmt.Sprintf("v%d.%d.%d", v.major, v.minor, v.patch) }

func checkOfflineAgents(server offlineVersion, agents []string) error {
	if len(agents) > 10000 {
		return errors.New("offline agent version list limit exceeded")
	}
	for _, value := range agents {
		v, err := parseOfflineVersion(value)
		if err != nil || v.major != server.major || v.minor < server.minor-1 || v.minor > server.minor+1 {
			return errors.New("agent version is outside the supported server minor range")
		}
	}
	return nil
}

// PlanOfflineUpgrade preflights caller-supplied release and schema evidence.
// It does not load migrations from disk or invoke the runtime migrator.
func PlanOfflineUpgrade(in OfflineUpgradeRequest) (OfflineUpgradePlan, error) {
	current, err := parseOfflineVersion(in.CurrentVersion)
	if err != nil {
		return OfflineUpgradePlan{}, err
	}
	target, err := parseOfflineVersion(in.TargetVersion)
	if err != nil {
		return OfflineUpgradePlan{}, err
	}
	if current.major != target.major || target.minor < current.minor || target.minor > current.minor+1 || (target.minor == current.minor && target.patch <= current.patch) {
		return OfflineUpgradePlan{}, errors.New("upgrade must move forward within one minor and the same major")
	}
	if !in.InventoryVerified {
		return OfflineUpgradePlan{}, errors.New("verified target and applied schema inventories are required")
	}
	if in.RequiredDiskBytes == 0 || in.AvailableDiskBytes < in.RequiredDiskBytes {
		return OfflineUpgradePlan{}, errors.New("offline upgrade disk budget is insufficient or absent")
	}
	if err := checkOfflineAgents(target, in.HostAgentVersions); err != nil {
		return OfflineUpgradePlan{}, err
	}
	if err := checkOfflineAgents(target, in.ClusterAgentVersions); err != nil {
		return OfflineUpgradePlan{}, err
	}
	pending, offline, err := pendingOfflineUpgrade(in.Sources)
	if err != nil {
		return OfflineUpgradePlan{}, err
	}
	if offline && !in.MaintenanceWindow {
		return OfflineUpgradePlan{}, errors.New("unclassified or offline migrations require a maintenance window")
	}
	rollback := OfflineRollbackPlan{Mode: "application_only", Steps: []string{"restore the prior application version", "verify readiness and version compatibility before allowing writes"}}
	if len(pending) > 0 {
		b := in.Backup
		if b == nil || !b.Verified || !offlineModulePattern.MatchString(b.Reference) || !offlineMigrationDigest.MatchString(b.SHA256) {
			return OfflineUpgradePlan{}, errors.New("verified pre-upgrade snapshot reference is required")
		}
		v, err := parseOfflineVersion(b.ApplicationVersion)
		if err != nil || v != current {
			return OfflineUpgradePlan{}, errors.New("snapshot application version does not match current version")
		}
		// A source annotation alone is not proof that the old binary can use
		// the migrated schema. Conservatively plan snapshot recovery for all changes.
		rollback = OfflineRollbackPlan{Mode: "new_target_snapshot", BackupReference: b.Reference, Steps: []string{"stop rollout and fence all writers and schedulers", "plan recovery of the pre-upgrade snapshot to a new isolated target", "verify both restored data and the prior application version", "reconcile post-snapshot writes separately; do not overwrite the original database"}}
	}
	return OfflineUpgradePlan{PreviewOnly: true, CurrentVersion: current.String(), TargetVersion: target.String(), Pending: pending, RequiresMaintenance: offline, Rollback: rollback}, nil
}

func pendingOfflineUpgrade(sources []OfflineUpgradeSource) ([]OfflinePendingMigration, bool, error) {
	if len(sources) == 0 || len(sources) > 256 {
		return nil, false, errors.New("target migration inventory is required")
	}
	modules := map[string]bool{}
	pending := []OfflinePendingMigration{}
	maintenance := false
	total := 0
	sqlBytes := 0
	for _, source := range sources {
		if !offlineModulePattern.MatchString(source.Module) || modules[source.Module] || len(source.Migrations) == 0 {
			return nil, false, errors.New("invalid migration module inventory")
		}
		modules[source.Module] = true
		total += len(source.Migrations)
		if total > 4096 || len(source.Applied) > len(source.Migrations) {
			return nil, false, errors.New("offline migration metadata limit exceeded")
		}
		migrations := slices.Clone(source.Migrations)
		slices.SortFunc(migrations, func(a, b Migration) int {
			if a.Version < b.Version {
				return -1
			}
			if a.Version > b.Version {
				return 1
			}
			return 0
		})
		applied := make(map[int]string, len(source.Applied))
		for _, m := range source.Applied {
			if m.Version < 1 || !offlineMigrationDigest.MatchString(m.Checksum) || applied[m.Version] != "" {
				return nil, false, errors.New("invalid applied migration metadata")
			}
			applied[m.Version] = m.Checksum
		}
		last := 0
		seenPending := false
		for _, m := range migrations {
			sqlBytes += len(m.SQL)
			if sqlBytes > 16<<20 || m.Version <= last || m.Version > 999999 || !offlineMigrationName.MatchString(m.Name) || strings.TrimSpace(m.SQL) == "" || m.Checksum != migrationChecksum([]byte(m.SQL)) {
				return nil, false, errors.New("invalid target migration metadata")
			}
			last = m.Version
			if checksum, ok := applied[m.Version]; ok {
				if seenPending || !migrationChecksumMatches(checksum, []byte(m.SQL)) {
					return nil, false, errors.New("applied migration differs from target or creates a history gap")
				}
				delete(applied, m.Version)
				continue
			}
			seenPending = true
			classification := offlineMigrationClass(m.SQL)
			if classification != "online" {
				maintenance = true
			}
			pending = append(pending, OfflinePendingMigration{Module: source.Module, Version: m.Version, Name: m.Name, Classification: classification})
		}
		if len(applied) > 0 {
			return nil, false, errors.New("target bundle omits an applied migration")
		}
	}
	return pending, maintenance, nil
}

func offlineMigrationClass(sql string) string {
	first, _, _ := strings.Cut(strings.TrimSpace(sql), "\n")
	switch strings.TrimSpace(first) {
	case "-- xs:online":
		return "online"
	case "-- xs:offline":
		return "offline"
	default:
		return "unclassified"
	}
}
