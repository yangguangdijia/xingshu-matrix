package cluster

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
)

const (
	HelmCatalogVersionLimit       = 1024
	helmCatalogTextLimit          = 512
	helmCatalogChartMetadataLimit = 256 << 10
)

type HelmCatalogSignatureStatus string

const (
	HelmCatalogSignatureVerified HelmCatalogSignatureStatus = "verified"
	HelmCatalogSignatureUnsigned HelmCatalogSignatureStatus = "unsigned"
	HelmCatalogSignatureInvalid  HelmCatalogSignatureStatus = "invalid"
)

type HelmCatalogScanStatus string

const (
	HelmCatalogScanPassed   HelmCatalogScanStatus = "passed"
	HelmCatalogScanFindings HelmCatalogScanStatus = "findings"
)

// HelmCatalogVersion contains server-supplied metadata for one exact archive.
// Source is a display-safe provenance reference, not an archive locator.
// Signature and scan results describe completed checks; the policy decides
// which results, sources and licenses it will admit for a target.
type HelmCatalogVersion struct {
	Binding   HelmArtifactBinding        `json:"binding"`
	Source    string                     `json:"source"`
	License   string                     `json:"license"`
	Signature HelmCatalogSignatureStatus `json:"signature"`
	Scan      HelmCatalogScanStatus      `json:"scan"`
	Admitted  bool                       `json:"-"`
}

// HelmCatalogSnapshot is the current authorization decision and complete set of
// admitted versions for the authenticated caller and exact target. Revision is
// an opaque server value that must change when the policy or scope binding changes.
type HelmCatalogSnapshot struct {
	Target     HelmTarget
	Authorized bool
	Revision   string
	Versions   []HelmCatalogVersion
}

// HelmCatalogPolicy must resolve current caller identity and target scope on
// each invocation using trusted server state, never client-supplied admissions.
// The returned versions must not be concurrently mutated.
type HelmCatalogPolicy func(context.Context, HelmTarget) (HelmCatalogSnapshot, error)

// HelmCatalogArchiveOpener supplies a local archive stream for the exact binding
// after authorization. The stream's reads must honor context cancellation.
type HelmCatalogArchiveOpener func(context.Context, HelmTarget, HelmArtifactBinding) (io.ReadCloser, error)

type HelmCatalogDependencies struct {
	Enabled     bool
	Policy      HelmCatalogPolicy
	OpenArchive HelmCatalogArchiveOpener
}

// HelmCatalog is a read-only catalog, not permission to install or change Helm releases.
// Its zero value is disabled, and normal startup does not configure it.
type HelmCatalog struct {
	inputs HelmCatalogDependencies
}

func NewHelmCatalog(in HelmCatalogDependencies) *HelmCatalog {
	return &HelmCatalog{inputs: in}
}

var _ HelmArtifactSource = (*HelmCatalog)(nil)

func helmCatalogUnavailable() error {
	return httpx.NewError(http.StatusServiceUnavailable, httpx.CodeUnavailable, "Helm catalog is not available")
}

func helmCatalogMetadataText(s string) bool {
	return s != "" && len(s) <= helmCatalogTextLimit && utf8.ValidString(s) &&
		strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) == -1
}

func (v HelmCatalogVersion) complete() bool {
	return v.Admitted && v.Binding.Validate() == nil && helmCatalogMetadataText(v.Source) &&
		helmCatalogMetadataText(v.License) &&
		(v.Signature == HelmCatalogSignatureVerified || v.Signature == HelmCatalogSignatureUnsigned || v.Signature == HelmCatalogSignatureInvalid) &&
		(v.Scan == HelmCatalogScanPassed || v.Scan == HelmCatalogScanFindings)
}

func (c *HelmCatalog) snapshot(ctx context.Context, target HelmTarget) (HelmCatalogSnapshot, error) {
	var none HelmCatalogSnapshot
	if err := ctx.Err(); err != nil {
		return none, err
	}
	if c == nil || !c.inputs.Enabled || c.inputs.Policy == nil || c.inputs.OpenArchive == nil {
		return none, helmCatalogUnavailable()
	}
	if err := target.Validate(); err != nil {
		return none, err
	}
	current, err := c.inputs.Policy(ctx, target)
	if canceled := ctx.Err(); canceled != nil {
		return none, canceled
	}
	if err != nil || !helmCatalogMetadataText(current.Revision) || len(current.Versions) > HelmCatalogVersionLimit {
		return none, helmCatalogUnavailable()
	}
	if !current.Authorized || current.Target != target {
		return none, httpx.Forbidden("Helm catalog target is not authorized")
	}
	versions := make([]HelmCatalogVersion, len(current.Versions))
	copy(versions, current.Versions)
	seen := make(map[[2]string]struct{}, len(versions))
	for _, version := range versions {
		if !version.complete() {
			return none, helmCatalogUnavailable()
		}
		key := [2]string{version.Binding.CatalogID, version.Binding.ChartVersion}
		if _, duplicate := seen[key]; duplicate {
			return none, helmCatalogUnavailable()
		}
		seen[key] = struct{}{}
	}
	slices.SortFunc(versions, func(a, b HelmCatalogVersion) int {
		if byID := strings.Compare(a.Binding.CatalogID, b.Binding.CatalogID); byID != 0 {
			return byID
		}
		return strings.Compare(a.Binding.ChartVersion, b.Binding.ChartVersion)
	})
	current.Versions = versions
	return current, ctx.Err()
}

// List returns metadata only, in catalog ID and exact version string order.
func (c *HelmCatalog) List(ctx context.Context, target HelmTarget) ([]HelmCatalogVersion, error) {
	before, err := c.snapshot(ctx, target)
	if err != nil {
		return nil, err
	}
	after, err := c.snapshot(ctx, target)
	if err != nil {
		return nil, err
	}
	if before.Revision != after.Revision || !slices.Equal(before.Versions, after.Versions) {
		return nil, httpx.Conflict("Helm catalog admission changed during listing")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return after.Versions, nil
}

func (s HelmCatalogSnapshot) exactVersion(binding HelmArtifactBinding) (HelmCatalogVersion, bool) {
	for _, version := range s.Versions {
		if version.Binding == binding {
			return version, true
		}
	}
	return HelmCatalogVersion{}, false
}

func (c *HelmCatalog) HelmArtifact(ctx context.Context, target HelmTarget, binding HelmArtifactBinding) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := binding.Validate(); err != nil {
		return nil, err
	}
	before, err := c.snapshot(ctx, target)
	if err != nil {
		return nil, err
	}
	version, admitted := before.exactVersion(binding)
	if !admitted {
		return nil, httpx.Forbidden("exact Helm catalog artifact is not admitted for this target")
	}
	archive, err := c.readArchive(ctx, target, binding)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(archive)
	if hex.EncodeToString(sum[:]) != binding.ArtifactSHA256 {
		return nil, httpx.Conflict("Helm catalog artifact does not match the requested digest")
	}
	if err := helmCatalogCheckChartVersion(ctx, archive, binding.ChartVersion); err != nil {
		return nil, err
	}
	after, err := c.snapshot(ctx, target)
	if err != nil {
		return nil, err
	}
	current, admitted := after.exactVersion(binding)
	if !admitted || before.Revision != after.Revision || current != version {
		return nil, httpx.Conflict("Helm catalog admission changed during artifact read")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return archive, nil
}

func (c *HelmCatalog) readArchive(ctx context.Context, target HelmTarget, binding HelmArtifactBinding) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stream, openErr := c.inputs.OpenArchive(ctx, target, binding)
	if stream == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, helmCatalogUnavailable()
	}
	if openErr != nil {
		_ = stream.Close()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, helmCatalogUnavailable()
	}
	archive, readErr := io.ReadAll(io.LimitReader(helmCatalogContextReader{ctx, stream}, HelmArtifactLimit+1))
	closeErr := stream.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if readErr != nil || closeErr != nil {
		return nil, helmCatalogUnavailable()
	}
	if len(archive) == 0 || len(archive) > HelmArtifactLimit {
		return nil, httpx.Validation("invalid or oversized Helm catalog artifact")
	}
	return archive, nil
}

type helmCatalogContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r helmCatalogContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// Check the root Chart.yaml without recursively unpacking bundled dependencies.
func helmCatalogCheckChartVersion(ctx context.Context, archive []byte, expected string) error {
	invalid := httpx.Validation("invalid or oversized Helm catalog archive")
	z, err := gzip.NewReader(helmCatalogContextReader{ctx, bytes.NewReader(archive)})
	if err != nil {
		if canceled := ctx.Err(); canceled != nil {
			return canceled
		}
		return invalid
	}
	defer z.Close()
	bounded := &io.LimitedReader{R: helmCatalogContextReader{ctx, z}, N: HelmArtifactExpandedLimit + 1}
	entries := tar.NewReader(bounded)
	var root string
	var metadata []byte
	for {
		header, err := entries.Next()
		if err == io.EOF {
			break
		}
		if err != nil || bounded.N == 0 {
			if canceled := ctx.Err(); canceled != nil {
				return canceled
			}
			return invalid
		}
		name := strings.TrimSuffix(header.Name, "/")
		dir, child, nested := strings.Cut(name, "/")
		if name == "" || name != path.Clean(name) || dir == "" || dir == "." || dir == ".." || strings.ContainsAny(name, `\:`) {
			return invalid
		}
		if root == "" {
			root = dir
		}
		if dir != root || (!nested && header.Typeflag != tar.TypeDir) {
			return invalid
		}
		if child != "Chart.yaml" {
			continue
		}
		if metadata != nil || header.Typeflag != tar.TypeReg || header.Size < 1 || header.Size > helmCatalogChartMetadataLimit {
			return invalid
		}
		metadata = make([]byte, int(header.Size))
		if _, err := io.ReadFull(entries, metadata); err != nil {
			if canceled := ctx.Err(); canceled != nil {
				return canceled
			}
			return invalid
		}
	}
	// Drain beyond the tar end marker to enforce the gzip size limit and checksum.
	_, err = io.Copy(io.Discard, bounded)
	if canceled := ctx.Err(); canceled != nil {
		return canceled
	}
	if err != nil || bounded.N == 0 || metadata == nil {
		return invalid
	}
	var chart struct {
		Version string `yaml:"version"`
	}
	decoder := yaml.NewDecoder(bytes.NewReader(metadata))
	var extra yaml.Node
	if decoder.Decode(&chart) != nil || decoder.Decode(&extra) != io.EOF || chart.Version == "" {
		return invalid
	}
	if chart.Version != expected {
		return httpx.Conflict("Helm catalog chart version does not match the requested version")
	}
	return ctx.Err()
}
