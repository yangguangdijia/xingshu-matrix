// Package installplan validates offline release inputs without performing an install.
package installplan

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"regexp"
	"strings"
)

const ManifestVersion = 1
const maxArtifactBytes = 16 << 30

type Platform struct{ OS, Architecture string }

type Artifact struct {
	ID        string
	Kind      string // image, migration_bundle or api_contract
	Component string
	Platform  Platform // required for images only
	Bytes     int64
	SHA256    string // digest of the supplied bytes, not the registry image digest
}

type Manifest struct {
	Version   int
	Release   string
	Artifacts []Artifact
}

var idPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)
var releasePattern = regexp.MustCompile(`^v(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})(?:\.(0|[1-9][0-9]{0,5}))?$`)
var shaPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func supportedManifestPlatform(p Platform) bool {
	return p.OS == "linux" && (p.Architecture == "amd64" || p.Architecture == "arm64")
}

func validateManifest(m Manifest) error {
	if m.Version != ManifestVersion || !releasePattern.MatchString(m.Release) || len(m.Artifacts) == 0 || len(m.Artifacts) > 128 {
		return errors.New("invalid offline manifest version, release or artifact count")
	}
	ids := map[string]bool{}
	imageKeys := map[struct {
		component string
		platform  Platform
	}]bool{}
	kinds := map[string]bool{}
	for _, a := range m.Artifacts {
		if !idPattern.MatchString(a.ID) || ids[a.ID] || a.Bytes < 1 || a.Bytes > maxArtifactBytes || !shaPattern.MatchString(a.SHA256) {
			return errors.New("invalid or duplicate offline artifact metadata")
		}
		ids[a.ID] = true
		switch a.Kind {
		case "image":
			if (a.Component != "matrix-server" && a.Component != "matrix-cluster-agent") || !supportedManifestPlatform(a.Platform) {
				return errors.New("unsupported offline image component or declared platform")
			}
			key := struct {
				component string
				platform  Platform
			}{a.Component, a.Platform}
			if imageKeys[key] {
				return errors.New("duplicate offline image component and platform")
			}
			imageKeys[key] = true
		case "migration_bundle", "api_contract":
			if a.Component != "matrix-server" || a.Platform != (Platform{}) || kinds[a.Kind] {
				return errors.New("invalid or duplicate offline upgrade asset")
			}
			kinds[a.Kind] = true
		default:
			return errors.New("unsupported offline artifact kind")
		}
	}
	return nil
}

// verifyArtifact checks only length and SHA-256 of the caller-supplied stream.
// It does not inspect image contents, verify signatures, or establish trust in
// the manifest. The manifest and platform declaration are separate evidence.
func verifyArtifact(a Artifact, r io.Reader) error {
	if r == nil {
		return errors.New("offline artifact stream missing")
	}
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(r, a.Bytes+1))
	if err != nil {
		return errors.New("offline artifact stream unreadable")
	}
	if n != a.Bytes || hex.EncodeToString(h.Sum(nil)) != a.SHA256 {
		return errors.New("offline artifact size or digest mismatch")
	}
	return nil
}

func normalizedRelease(v string) string {
	v = strings.TrimPrefix(v, "v")
	if strings.Count(v, ".") == 1 {
		v += ".0"
	}
	return "v" + v
}
