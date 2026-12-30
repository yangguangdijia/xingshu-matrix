package installplan

import (
	"bytes"
	"errors"
	"io"
	"slices"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

const maxMigrationBundle = 16 << 20

type Environment struct {
	Platform              Platform
	Runtime               string // docker or containerd, from independently supplied evidence
	DiskAvailableBytes    int64
	WorkspaceReserveBytes int64 // caller estimates extra unpacked/temporary space
	RuntimeReady          bool
	IsolationConfirmed    bool
}

type Request struct {
	Manifest            Manifest
	ManifestTrusted     bool // the caller authenticated the release manifest independently
	Target              Environment
	RequireClusterAgent bool
	Upgrade             *UpgradeAssets
}

type UpgradeAssets struct {
	Plan                store.OfflineUpgradeRequest
	APIContractRequired bool
	// The caller supplies an independent offline compatibility result bound to
	// the verified contract bytes, not an API call or a local runtime probe.
	APIContract *ContractEvidence
}

type ContractEvidence struct {
	FromRelease, ToRelease, TargetSHA256 string
	Compatible                           bool
	IndependentlyVerified                bool
}

type Preview struct {
	PreviewOnly         bool
	Platform            Platform
	Release             string
	VerifiedArtifacts   []string
	MinimumStagingBytes int64
	Upgrade             *store.OfflineUpgradePlan
	Limitations         []string
}

// Plan reads only finite, synthetic streams owned by the caller. It neither
// opens files nor loads images, and it never executes the returned upgrade plan.
func Plan(in Request, streams map[string]io.Reader) (Preview, error) {
	if !in.ManifestTrusted {
		return Preview{}, errors.New("trusted offline manifest is required")
	}
	if err := validateManifest(in.Manifest); err != nil {
		return Preview{}, err
	}
	t := in.Target
	if !supportedManifestPlatform(t.Platform) || (t.Runtime != "docker" && t.Runtime != "containerd") || !t.RuntimeReady || !t.IsolationConfirmed || t.DiskAvailableBytes < 1 || t.WorkspaceReserveBytes < 1 || t.WorkspaceReserveBytes > t.DiskAvailableBytes {
		return Preview{}, errors.New("offline target runtime, isolation or disk evidence is invalid")
	}
	selected := selectArtifacts(in)
	if !slices.ContainsFunc(selected, func(a Artifact) bool { return a.Component == "matrix-server" && a.Kind == "image" }) {
		return Preview{}, errors.New("offline manifest lacks the target server image")
	}
	if in.RequireClusterAgent && !slices.ContainsFunc(selected, func(a Artifact) bool { return a.Component == "matrix-cluster-agent" && a.Kind == "image" }) {
		return Preview{}, errors.New("offline manifest lacks the target cluster agent image")
	}
	if in.Upgrade != nil && !slices.ContainsFunc(selected, func(a Artifact) bool { return a.Kind == "migration_bundle" }) {
		return Preview{}, errors.New("offline upgrade lacks the target migration bundle")
	}
	if in.Upgrade != nil && in.Upgrade.APIContractRequired && !slices.ContainsFunc(selected, func(a Artifact) bool { return a.Kind == "api_contract" }) {
		return Preview{}, errors.New("offline upgrade lacks the required API contract")
	}
	total := t.WorkspaceReserveBytes
	for _, a := range selected {
		if a.Bytes > t.DiskAvailableBytes-total {
			return Preview{}, errors.New("offline artifact staging exceeds disk budget")
		}
		total += a.Bytes
	}
	out := Preview{PreviewOnly: true, Platform: t.Platform, Release: in.Manifest.Release, MinimumStagingBytes: total, VerifiedArtifacts: []string{}, Limitations: []string{"synthetic evidence only; no runtime or archive inspection", "declared platform matching is not ARM64 or operating-system compatibility verification", "no installation, migration or recovery was performed"}}
	envelope, err := prepareUpgradeEnvelope(in)
	if err != nil {
		return Preview{}, err
	}
	for _, a := range selected {
		reader := streams[a.ID]
		if a.Kind == "migration_bundle" {
			if len(envelope) == 0 || a.Bytes != int64(len(envelope)) {
				return Preview{}, errors.New("migration bundle does not match target plan inputs")
			}
		}
		if err := checkSelectedArtifact(a, reader, envelope); err != nil {
			return Preview{}, err
		}
		if a.Kind == "api_contract" && in.Upgrade.APIContractRequired {
			c := in.Upgrade.APIContract
			if c == nil || !c.IndependentlyVerified || !c.Compatible || c.TargetSHA256 != a.SHA256 || !releasePattern.MatchString(c.FromRelease) || !releasePattern.MatchString(c.ToRelease) || normalizedRelease(c.FromRelease) != normalizedRelease(in.Upgrade.Plan.CurrentVersion) || normalizedRelease(c.ToRelease) != normalizedRelease(in.Manifest.Release) {
				return Preview{}, errors.New("API compatibility evidence does not match selected upgrade assets")
			}
		}
		out.VerifiedArtifacts = append(out.VerifiedArtifacts, a.ID)
	}
	if in.Upgrade != nil {
		plan, err := store.PlanOfflineUpgrade(in.Upgrade.Plan)
		if err != nil {
			return Preview{}, err
		}
		out.Upgrade = &plan
	}
	return out, nil
}

func selectArtifacts(in Request) []Artifact {
	selected := make([]Artifact, 0, 4)
	for _, a := range in.Manifest.Artifacts {
		if a.Kind == "image" && a.Platform == in.Target.Platform && (a.Component == "matrix-server" || in.RequireClusterAgent) ||
			in.Upgrade != nil && (a.Kind == "migration_bundle" || (a.Kind == "api_contract" && in.Upgrade.APIContractRequired)) {
			selected = append(selected, a)
		}
	}
	slices.SortFunc(selected, func(a, b Artifact) int {
		if a.ID < b.ID {
			return -1
		}
		if a.ID > b.ID {
			return 1
		}
		return 0
	})
	return selected
}

func checkSelectedArtifact(a Artifact, r io.Reader, envelope []byte) error {
	if a.Kind != "migration_bundle" {
		return verifyArtifact(a, r)
	}
	if r == nil {
		return errors.New("offline artifact stream missing")
	}
	data, err := io.ReadAll(io.LimitReader(r, a.Bytes+1))
	if err != nil {
		return errors.New("offline migration bundle unreadable")
	}
	if !bytes.Equal(data, envelope) {
		return errors.New("migration bundle does not match target plan inputs")
	}
	return verifyArtifact(a, bytes.NewReader(data))
}
