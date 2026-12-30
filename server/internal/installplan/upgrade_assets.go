package installplan

import (
	"encoding/json"
	"errors"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

const maxUpgradeSources = 256
const maxUpgradeMigrations = 4096

type upgradeEnvelope struct {
	Version int                     `json:"version"`
	Release string                  `json:"release"`
	Sources []upgradeEnvelopeSource `json:"sources"`
}

type upgradeEnvelopeSource struct {
	Module     string            `json:"module"`
	Migrations []store.Migration `json:"migrations"`
}

// EncodeUpgradeBundle defines the synthetic release bundle bytes expected by
// the preflight. Applied history is target-environment evidence and must not
// be mixed into the release bundle. Module and migration order are preserved.
func EncodeUpgradeBundle(release string, sources []store.OfflineUpgradeSource) ([]byte, error) {
	if !releasePattern.MatchString(release) || len(sources) == 0 || len(sources) > maxUpgradeSources {
		return nil, errors.New("invalid offline upgrade bundle scope")
	}
	bundle := upgradeEnvelope{Version: ManifestVersion, Release: normalizedRelease(release), Sources: make([]upgradeEnvelopeSource, 0, len(sources))}
	total, n := 0, 0
	for _, s := range sources {
		if !idPattern.MatchString(s.Module) || len(s.Migrations) == 0 || len(s.Migrations) > maxUpgradeMigrations-n {
			return nil, errors.New("invalid offline upgrade bundle inventory")
		}
		n += len(s.Migrations)
		for _, m := range s.Migrations {
			if len(m.Name) > 128 || len(m.Checksum) != 64 || len(m.SQL) > maxMigrationBundle-total {
				return nil, errors.New("invalid or excessive offline migration data")
			}
			total += len(m.SQL)
		}
		bundle.Sources = append(bundle.Sources, upgradeEnvelopeSource{s.Module, s.Migrations})
	}
	data, err := json.Marshal(bundle)
	if err != nil {
		return nil, err
	}
	if len(data) > maxMigrationBundle {
		return nil, errors.New("offline migration bundle size exceeded")
	}
	return data, nil
}

func prepareUpgradeEnvelope(in Request) ([]byte, error) {
	if in.Upgrade == nil {
		return nil, nil
	}
	plan := in.Upgrade.Plan
	if !releasePattern.MatchString(plan.TargetVersion) || normalizedRelease(plan.TargetVersion) != normalizedRelease(in.Manifest.Release) {
		return nil, errors.New("offline manifest release differs from upgrade target")
	}
	return EncodeUpgradeBundle(in.Manifest.Release, plan.Sources)
}
