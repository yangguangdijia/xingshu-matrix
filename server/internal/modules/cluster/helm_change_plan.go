package cluster

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math"
	"path"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Masterminds/semver/v3"
	"github.com/google/uuid"
	yamlv3 "gopkg.in/yaml.v3"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/httpx"
)

const (
	HelmUpgrade   = "helm_upgrade"
	HelmRollback  = "helm_rollback"
	HelmUninstall = "helm_uninstall"

	HelmArtifactLimit         = 8 << 20
	HelmArtifactExpandedLimit = 32 << 20

	helmManifestLimit    = 8 << 20
	helmValuesLimit      = 1 << 20
	helmObjectLimit      = 4096
	helmSummaryKindLimit = 128
	helmSummaryPathLimit = 100
	helmSummaryPathBytes = 256
)

var (
	helmSHA256   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	helmValueKey = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,63}$`)
)

// HelmArtifactBinding identifies an exact, content-addressed catalog version.
type HelmArtifactBinding struct {
	CatalogID      string `json:"catalog_id"`
	ChartVersion   string `json:"chart_version"`
	ArtifactSHA256 string `json:"artifact_sha256"`
}

func (b HelmArtifactBinding) Validate() error {
	if len(b.CatalogID) > 128 || len(validation.IsDNS1123Subdomain(b.CatalogID)) != 0 ||
		len(b.ChartVersion) > 128 || !helmSHA256.MatchString(b.ArtifactSHA256) {
		return httpx.Validation("an exact Helm catalog ID, chart version and artifact SHA-256 are required")
	}
	if _, err := semver.StrictNewVersion(b.ChartVersion); err != nil {
		return httpx.Validation("an exact semantic Helm chart version is required")
	}
	return nil
}

// HelmArtifactSource supplies the archive of an admitted catalog version for the
// authorized target. It must fail closed when the exact binding is not admitted;
// *httpx.Error reasons are returned to the caller. The caller hashes the bytes
// again, and this interface does not authorize a change.
type HelmArtifactSource interface {
	HelmArtifact(context.Context, HelmTarget, HelmArtifactBinding) ([]byte, error)
}

type HelmTarget struct {
	ClusterID int64  `json:"cluster_id"`
	Namespace string `json:"namespace"`
	Release   string `json:"release"`
}

func (t HelmTarget) Validate() error {
	if t.ClusterID < 1 || len(validation.IsDNS1123Label(t.Namespace)) != 0 || chartutil.ValidateReleaseName(t.Release) != nil {
		return httpx.Validation("invalid Helm cluster, namespace or release")
	}
	return nil
}

type HelmChangeOptions struct {
	Wait           bool `json:"wait"`
	TimeoutSeconds int  `json:"timeout_seconds"`
	Atomic         bool `json:"atomic"`
}

type HelmChangeRequest struct {
	Target           HelmTarget           `json:"target"`
	Operation        string               `json:"operation"`
	ExpectedRevision int                  `json:"expected_revision"`
	RollbackRevision int                  `json:"rollback_revision,omitempty"`
	Artifact         *HelmArtifactBinding `json:"artifact,omitempty"`
	Options          HelmChangeOptions    `json:"options"`
}

// HelmPlanRevision is trusted source material, never an API response or persisted plan.
// Values are Helm user overrides, not merged chart defaults.
type HelmPlanRevision struct {
	HelmReleaseRevision
	StorageUID     string          `json:"-"`
	StorageVersion string          `json:"-"`
	Values         json.RawMessage `json:"-"`
	Manifest       string          `json:"-"`
	Hooks          []string        `json:"-"`
}

type HelmPlanningInputs struct {
	Target       HelmTarget
	NamespaceUID string
	Current      HelmPlanRevision
	Rollback     *HelmPlanRevision
	Capabilities *chartutil.Capabilities
}

// HelmPlanningSource must return the latest complete, consistent release snapshot,
// the requested history revision if any, and authoritative scopes for the same target.
// Unknown scope is an error; implementations must not infer scope from YAML namespaces.
type HelmPlanningSource interface {
	HelmPlanningInputs(context.Context, HelmTarget, int) (HelmPlanningInputs, error)
	HelmKindNamespaced(context.Context, HelmTarget, schema.GroupVersionKind) (bool, error)
}

// HelmValuesDiff lists changed user-value keys, never values. Keys that are not
// plain identifiers are masked because map keys can carry data.
type HelmValuesDiff struct {
	Added        int      `json:"added"`
	Removed      int      `json:"removed"`
	Changed      int      `json:"changed"`
	AddedPaths   []string `json:"added_paths"`
	RemovedPaths []string `json:"removed_paths"`
	ChangedPaths []string `json:"changed_paths"`
	Truncated    bool     `json:"paths_truncated"`
}

// HelmResourceDiff counts objects that differ between the two manifests.
type HelmResourceDiff struct {
	Added   int `json:"added"`
	Removed int `json:"removed"`
	Changed int `json:"changed"`
}

type HelmManifestCounts struct {
	Namespaced    int `json:"namespaced"`
	ClusterScoped int `json:"cluster_scoped"`
	Hooks         int `json:"hooks"`
	// BundledCRDs come from a chart's crds/ directory, which Helm does not
	// apply on upgrade; they are scope-checked but left out of Kinds and diffs.
	BundledCRDs int            `json:"bundled_crds"`
	Kinds       map[string]int `json:"kinds"`
}

type HelmPlanSummary struct {
	Request          HelmChangeRequest  `json:"request"`
	FromChart        string             `json:"from_chart"`
	FromChartVersion string             `json:"from_chart_version"`
	ToChart          string             `json:"to_chart,omitempty"`
	ToChartVersion   string             `json:"to_chart_version,omitempty"`
	Values           HelmValuesDiff     `json:"values_diff"`
	Resources        HelmResourceDiff   `json:"resource_diff"`
	Before           HelmManifestCounts `json:"before"`
	After            HelmManifestCounts `json:"after"`
}

type helmSnapshotBinding struct {
	NamespaceUID   string `json:"namespace_uid"`
	CurrentUID     string `json:"current_uid"`
	CurrentVersion string `json:"current_version"`
	HistoryUID     string `json:"history_uid,omitempty"`
	HistoryVersion string `json:"history_version,omitempty"`
}

type helmPlanEvidence struct {
	Snapshot helmSnapshotBinding
	Digest   [sha256.Size]byte
}

func isHelmChangeAction(action string) bool {
	return action == HelmUpgrade || action == HelmRollback || action == HelmUninstall
}

func normalizeHelmChange(in HelmChangeRequest) (HelmChangeRequest, error) {
	if err := in.Target.Validate(); err != nil {
		return in, err
	}
	if in.ExpectedRevision < 1 || in.ExpectedRevision == math.MaxInt || !isHelmChangeAction(in.Operation) {
		return in, httpx.Validation("invalid Helm operation or expected revision")
	}
	if in.Options.TimeoutSeconds == 0 {
		in.Options.TimeoutSeconds = 300
	}
	if in.Options.TimeoutSeconds < 1 || in.Options.TimeoutSeconds > 1800 {
		return in, httpx.Validation("Helm timeout must be between 1 and 1800 seconds")
	}
	if in.Options.Atomic {
		if in.Operation != HelmUpgrade {
			return in, httpx.Validation("atomic is only supported for Helm upgrade")
		}
		in.Options.Wait = true
	}
	switch in.Operation {
	case HelmUpgrade:
		if in.Artifact == nil || in.RollbackRevision != 0 {
			return in, httpx.Validation("upgrade requires only an exact Helm catalog artifact")
		}
		binding := *in.Artifact
		if err := binding.Validate(); err != nil {
			return in, err
		}
		in.Artifact = &binding
	case HelmRollback:
		if in.Artifact != nil || in.RollbackRevision < 1 || in.RollbackRevision >= in.ExpectedRevision {
			return in, httpx.Validation("rollback requires an explicit earlier Helm revision")
		}
	case HelmUninstall:
		if in.Artifact != nil || in.RollbackRevision != 0 {
			return in, httpx.Validation("uninstall cannot specify a chart or rollback revision")
		}
	}
	return in, nil
}

// DecodeHelmPlanRevision reuses the Helm listing decoder's size limits and
// identity checks, then extracts ephemeral fields for a trusted source adapter.
func DecodeHelmPlanRevision(target HelmTarget, secret corev1.Secret) (HelmPlanRevision, error) {
	meta := helmRevision(secret)
	if err := target.Validate(); err != nil {
		return HelmPlanRevision{}, err
	}
	if string(secret.Type) != helmSecretType || meta.ParseError != "" || meta.Name != target.Release || meta.Namespace != target.Namespace ||
		secret.Name != "sh.helm.release.v1."+target.Release+".v"+strconv.Itoa(meta.Revision) || secret.UID == "" || secret.ResourceVersion == "" {
		return HelmPlanRevision{}, httpx.Conflict("Helm release revision identity could not be verified")
	}
	decoded, err := helmReleaseJSON(secret.Data["release"])
	if err != nil {
		return HelmPlanRevision{}, httpx.Conflict("Helm release revision could not be decoded")
	}
	var raw struct {
		Config   json.RawMessage `json:"config"`
		Manifest string          `json:"manifest"`
		Hooks    []struct {
			Manifest string `json:"manifest"`
		} `json:"hooks"`
	}
	if json.Unmarshal(decoded, &raw) != nil {
		return HelmPlanRevision{}, httpx.Conflict("Helm release revision could not be decoded")
	}
	out := HelmPlanRevision{HelmReleaseRevision: meta, StorageUID: string(secret.UID), StorageVersion: secret.ResourceVersion, Values: raw.Config, Manifest: raw.Manifest}
	for _, hook := range raw.Hooks {
		out.Hooks = append(out.Hooks, hook.Manifest)
	}
	return out, nil
}

func helmPlanRevisionMatches(r HelmPlanRevision, target HelmTarget, revision int) bool {
	// Helm accepts installed chart versions such as "v1.2"; only new catalog
	// artifacts require a strict version.
	_, err := semver.NewVersion(r.ChartVersion)
	return r.Name == target.Release && r.Namespace == target.Namespace && r.Revision == revision && r.ParseError == "" &&
		r.StorageUID != "" && r.StorageVersion != "" && len(r.ChartVersion) <= 128 && err == nil
}

func helmPlanValues(raw json.RawMessage) (map[string]any, error) {
	v := map[string]any{}
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return v, nil
	}
	if len(raw) > helmValuesLimit || !json.Valid(raw) {
		return nil, httpx.Validation("invalid or oversized Helm values")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil || v == nil {
		return nil, httpx.Validation("Helm values must be an object")
	}
	return v, nil
}

// helmValuesDiff compares user values key by key; arrays count as one value.
func helmValuesDiff(before, after map[string]any) HelmValuesDiff {
	var added, removed, changed []string
	// Cutting each path keeps deeply nested values from growing it quadratically.
	join := func(prefix, key string) string {
		if helmValueKey.MatchString(key) {
			key = strings.ReplaceAll(key, ".", `\.`)
		} else {
			key = "*"
		}
		name := prefix + key
		if len(name) > helmSummaryPathBytes {
			return name[:helmSummaryPathBytes] + "..."
		}
		return name
	}
	var walk func(string, map[string]any, map[string]any)
	walk = func(prefix string, before, after map[string]any) {
		for key, v := range before {
			w, ok := after[key]
			if !ok {
				removed = append(removed, join(prefix, key))
				continue
			}
			a, aOK := v.(map[string]any)
			b, bOK := w.(map[string]any)
			if aOK && bOK {
				walk(join(prefix, key)+".", a, b)
			} else if !reflect.DeepEqual(v, w) {
				changed = append(changed, join(prefix, key))
			}
		}
		for key := range after {
			if _, ok := before[key]; !ok {
				added = append(added, join(prefix, key))
			}
		}
	}
	walk("", before, after)

	d := HelmValuesDiff{Added: len(added), Removed: len(removed), Changed: len(changed)}
	budget := helmSummaryPathLimit
	// Sorted so that a rebuilt plan compares equal despite map iteration order.
	take := func(paths []string) []string {
		slices.Sort(paths)
		n := min(len(paths), budget)
		budget -= n
		d.Truncated = d.Truncated || n < len(paths)
		return append([]string{}, paths[:n]...)
	}
	d.AddedPaths = take(added)
	d.RemovedPaths = take(removed)
	d.ChangedPaths = take(changed)
	return d
}

type helmManifestPart struct {
	Text string
	Hook bool
	CRD  bool
}

func helmRevisionParts(r HelmPlanRevision) []helmManifestPart {
	parts := []helmManifestPart{{Text: r.Manifest}}
	for _, hook := range r.Hooks {
		parts = append(parts, helmManifestPart{Text: hook, Hook: true})
	}
	return parts
}

// helmSingleDocument reports whether doc holds at most one YAML document with
// nothing after it. Kubernetes reads concatenated JSON objects as a stream,
// while YAML parsing stops after the first node, so trailing content could hide
// an object from the scope checks.
func helmSingleDocument(doc []byte) bool {
	dec := yamlv3.NewDecoder(bytes.NewReader(doc))
	var node yamlv3.Node
	err := dec.Decode(&node)
	if err == nil {
		err = dec.Decode(&node)
	}
	return errors.Is(err, io.EOF)
}

// summarizeHelmManifest classifies every object and refuses anything it cannot
// classify. It also returns a content digest per object identity for diffing.
func summarizeHelmManifest(ctx context.Context, source HelmPlanningSource, target HelmTarget, parts []helmManifestPart, allowCluster bool) (HelmManifestCounts, map[string][sha256.Size]byte, error) {
	out := HelmManifestCounts{Kinds: map[string]int{}}
	objects := map[string][sha256.Size]byte{}
	var total int
	scopes := map[schema.GroupVersionKind]bool{}
	for _, part := range parts {
		if len(part.Text) > helmManifestLimit-total {
			return out, nil, httpx.Validation("Helm manifest exceeds the planning limit")
		}
		total += len(part.Text)
		docs := utilyaml.NewYAMLReader(bufio.NewReader(strings.NewReader(part.Text)))
		for {
			if err := ctx.Err(); err != nil {
				return out, nil, err
			}
			doc, err := docs.Read()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return out, nil, httpx.Validation("invalid Helm manifest document")
			}
			if !helmSingleDocument(doc) {
				return out, nil, httpx.Validation("each Helm manifest document must hold exactly one object")
			}
			var obj map[string]any
			if yaml.UnmarshalStrict(doc, &obj) != nil {
				return out, nil, httpx.Validation("invalid or ambiguous Helm manifest document")
			}
			if obj == nil {
				continue
			}
			// Kubernetes expands an object that has items into the listed objects.
			for key := range obj {
				if strings.EqualFold(key, "items") {
					return out, nil, httpx.Validation("Helm manifest resource lists are not supported")
				}
			}
			api, _ := obj["apiVersion"].(string)
			kind, _ := obj["kind"].(string)
			gv, err := schema.ParseGroupVersion(api)
			metadata, _ := obj["metadata"].(map[string]any)
			if err != nil || gv.Version == "" || kind == "" || strings.HasSuffix(kind, "List") || metadata == nil {
				return out, nil, httpx.Validation("unsupported or invalid Helm manifest resource")
			}
			ns, namespaceString := metadata["namespace"].(string)
			if raw, hasNamespace := metadata["namespace"]; hasNamespace && raw != nil && !namespaceString {
				return out, nil, httpx.Validation("invalid Helm manifest namespace")
			}
			if ns != "" && ns != target.Namespace {
				return out, nil, httpx.Forbidden("Helm manifest targets a different namespace")
			}
			gvk := gv.WithKind(kind)
			namespaced, ok := scopes[gvk]
			if !ok {
				namespaced, err = source.HelmKindNamespaced(ctx, target, gvk)
				if err != nil {
					return out, nil, httpx.Validation("Helm manifest kind scope is unknown")
				}
				scopes[gvk] = namespaced
			}
			if namespaced {
				out.Namespaced++
			} else {
				if !allowCluster || ns != "" {
					return out, nil, httpx.Forbidden("cluster-scoped Helm resources require cluster-wide administrator access and no namespace")
				}
				out.ClusterScoped++
			}
			annotations, _ := metadata["annotations"].(map[string]any)
			if part.Hook || annotations["helm.sh/hook"] != nil {
				out.Hooks++
			}
			if out.Namespaced+out.ClusterScoped > helmObjectLimit {
				return out, nil, httpx.Validation("Helm manifest contains too many objects")
			}
			if part.CRD {
				out.BundledCRDs++
				continue
			}
			out.Kinds[api+"/"+kind]++
			if len(out.Kinds) > helmSummaryKindLimit {
				return out, nil, httpx.Validation("Helm manifest contains too many resource kinds")
			}
			name, _ := metadata["name"].(string)
			if name == "" {
				name, _ = metadata["generateName"].(string)
			}
			namespace := ""
			if namespaced {
				namespace = target.Namespace
			}
			delete(metadata, "namespace")
			content, err := json.Marshal(obj)
			if err != nil {
				return out, nil, httpx.Validation("Helm manifest content is not serializable")
			}
			key := strings.Join([]string{gv.Group, kind, namespace, name}, "/")
			for _, duplicate := objects[key]; duplicate; _, duplicate = objects[key] {
				key += "#"
			}
			objects[key] = sha256.Sum256(content)
		}
	}
	return out, objects, nil
}

func helmResourceDiff(before, after map[string][sha256.Size]byte) HelmResourceDiff {
	var d HelmResourceDiff
	for key, old := range before {
		if current, ok := after[key]; !ok {
			d.Removed++
		} else if current != old {
			d.Changed++
		}
	}
	for key := range after {
		if _, ok := before[key]; !ok {
			d.Added++
		}
	}
	return d
}

type helmRendering struct {
	Chart  string
	Values json.RawMessage
	Parts  []helmManifestPart
}

func renderHelmUpgrade(ctx context.Context, source HelmArtifactSource, in HelmChangeRequest, caps *chartutil.Capabilities, proposed json.RawMessage) (helmRendering, error) {
	var out helmRendering
	if source == nil || caps == nil {
		return out, helmPlanningUnavailable()
	}
	// Helm passes templates float64 numbers; json.Number would break their
	// comparisons and arithmetic.
	overrides := map[string]any{}
	if len(bytes.TrimSpace(proposed)) != 0 {
		if err := json.Unmarshal(proposed, &overrides); err != nil {
			return out, httpx.Validation("Helm values must be an object")
		}
		if overrides == nil {
			overrides = map[string]any{}
		}
	}
	archive, err := source.HelmArtifact(ctx, in.Target, *in.Artifact)
	if err != nil {
		var reason *httpx.Error
		if errors.As(err, &reason) {
			return out, reason
		}
		return out, helmPlanningUnavailable()
	}
	if len(archive) == 0 || len(archive) > HelmArtifactLimit {
		return out, httpx.Validation("invalid or oversized Helm catalog artifact")
	}
	sum := sha256.Sum256(archive)
	if hex.EncodeToString(sum[:]) != in.Artifact.ArtifactSHA256 {
		return out, httpx.Conflict("Helm catalog artifact does not match the requested digest")
	}
	z, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return out, httpx.Validation("invalid Helm catalog archive")
	}
	_, err = io.CopyN(io.Discard, z, HelmArtifactExpandedLimit+1)
	_ = z.Close()
	if !errors.Is(err, io.EOF) {
		return out, httpx.Validation("invalid or oversized Helm catalog archive")
	}
	ch, err := loader.LoadArchive(bytes.NewReader(archive))
	if err != nil || ch.Metadata == nil || ch.Metadata.Type == "library" || ch.Metadata.Version != in.Artifact.ChartVersion {
		return out, httpx.Validation("invalid Helm chart or chart version mismatch")
	}
	// Helm refuses these at upgrade time, so such a plan must not be approved.
	for _, dependency := range ch.Metadata.Dependencies {
		if !slices.ContainsFunc(ch.Dependencies(), func(sub *chart.Chart) bool { return sub.Name() == dependency.Name }) {
			return out, httpx.Validation("Helm chart is missing a declared dependency")
		}
	}
	if v := ch.Metadata.KubeVersion; v != "" && !chartutil.IsCompatibleRange(v, caps.KubeVersion.Version) {
		return out, httpx.Validation("Helm chart does not support the target Kubernetes version")
	}
	if err := chartutil.ProcessDependencies(ch, overrides); err != nil {
		return out, httpx.Validation("Helm chart dependencies could not be resolved locally")
	}
	values, err := chartutil.ToRenderValues(ch, overrides, chartutil.ReleaseOptions{
		Name: in.Target.Release, Namespace: in.Target.Namespace, Revision: in.ExpectedRevision + 1, IsUpgrade: true,
	}, caps.Copy())
	if err != nil {
		return out, httpx.Validation("Helm chart values failed validation")
	}
	effective, err := values.Table("Values")
	if err != nil {
		return out, httpx.Validation("Helm chart has invalid effective values")
	}
	// Taken before rendering: templates can write random data into .Values.
	out.Values, err = json.Marshal(effective)
	if err != nil {
		return out, httpx.Validation("Helm chart has invalid effective values")
	}
	rendered, err := (engine.Engine{}).Render(ch, values)
	if err != nil {
		return out, httpx.Validation("Helm chart rendering failed")
	}
	for _, file := range sortedHelmPaths(rendered) {
		if path.Base(file) != "NOTES.txt" {
			out.Parts = append(out.Parts, helmManifestPart{Text: rendered[file]})
		}
	}
	// CRDs are inspected even when a future Helm upgrade would skip crds/.
	for _, crd := range ch.CRDObjects() {
		out.Parts = append(out.Parts, helmManifestPart{Text: string(crd.File.Data), CRD: true})
	}
	out.Chart = ch.Metadata.Name
	return out, nil
}

func sortedHelmPaths(rendered map[string]string) []string {
	paths := make([]string, 0, len(rendered))
	for file := range rendered {
		paths = append(paths, file)
	}
	slices.Sort(paths)
	return paths
}

// buildHelmPlan never exposes raw inputs. The digest is sealed before persistence
// so low-entropy values or manifest content cannot be guessed against a public hash.
func buildHelmPlan(ctx context.Context, in HelmChangeRequest, proposed json.RawMessage, source HelmPlanningSource, artifacts HelmArtifactSource, allowCluster bool) (HelmPlanSummary, helmPlanEvidence, error) {
	var summary HelmPlanSummary
	var evidence helmPlanEvidence
	if source == nil {
		return summary, evidence, helmPlanningUnavailable()
	}
	if in.Operation != HelmUpgrade && len(bytes.TrimSpace(proposed)) != 0 {
		return summary, evidence, httpx.Validation("only Helm upgrade may specify new values")
	}
	snapshot, err := source.HelmPlanningInputs(ctx, in.Target, in.RollbackRevision)
	if err != nil {
		return summary, evidence, helmPlanningUnavailable()
	}
	// Helm can roll back or uninstall a failed release. An upgrade would be
	// compared with values that may never have taken effect.
	status := snapshot.Current.Status
	if snapshot.Target != in.Target ||
		!helmSnapshotIdentity(snapshot.Current.StorageVersion, snapshot.NamespaceUID, snapshot.Current.StorageUID) ||
		!helmPlanRevisionMatches(snapshot.Current, in.Target, in.ExpectedRevision) ||
		(status != "deployed" && (in.Operation == HelmUpgrade || status != "failed")) {
		return summary, evidence, httpx.Conflict("Helm namespace or release revision no longer matches the request")
	}
	summary.Request = in
	summary.FromChart, summary.FromChartVersion = snapshot.Current.Chart, snapshot.Current.ChartVersion
	evidence.Snapshot = helmSnapshotBinding{NamespaceUID: snapshot.NamespaceUID, CurrentUID: snapshot.Current.StorageUID, CurrentVersion: snapshot.Current.StorageVersion}
	beforeValues, err := helmPlanValues(snapshot.Current.Values)
	if err != nil {
		return summary, evidence, err
	}
	beforeParts := helmRevisionParts(snapshot.Current)
	var beforeObjects, afterObjects map[string][sha256.Size]byte
	summary.Before, beforeObjects, err = summarizeHelmManifest(ctx, source, in.Target, beforeParts, allowCluster)
	if err != nil {
		return summary, evidence, err
	}
	// Upgrade output is not hashed because templates may call random or time
	// functions; the artifact, values and capabilities that produce it are.
	bound := struct {
		Before, After    map[string]any
		Effective        json.RawMessage
		Current, History []helmManifestPart
		KubeVersion      string
		APIVersions      []string
	}{Before: beforeValues, Current: beforeParts}
	var afterParts []helmManifestPart
	switch in.Operation {
	case HelmUpgrade:
		summary.ToChartVersion = in.Artifact.ChartVersion
		bound.After, err = helmPlanValues(proposed)
		if err != nil {
			return summary, evidence, err
		}
		rendered, err := renderHelmUpgrade(ctx, artifacts, in, snapshot.Capabilities, proposed)
		if err != nil {
			return summary, evidence, err
		}
		summary.ToChart, bound.Effective, afterParts = rendered.Chart, rendered.Values, rendered.Parts
		bound.KubeVersion = snapshot.Capabilities.KubeVersion.Version
		bound.APIVersions = append(bound.APIVersions, snapshot.Capabilities.APIVersions...)
		slices.Sort(bound.APIVersions)
	case HelmRollback:
		r := snapshot.Rollback
		if r == nil || !helmSnapshotIdentity(r.StorageVersion, r.StorageUID) ||
			!helmPlanRevisionMatches(*r, in.Target, in.RollbackRevision) || (r.Status != "superseded" && r.Status != "deployed") {
			return summary, evidence, httpx.Conflict("Helm rollback revision could not be verified as a previous deployment")
		}
		evidence.Snapshot.HistoryUID, evidence.Snapshot.HistoryVersion = r.StorageUID, r.StorageVersion
		summary.ToChart, summary.ToChartVersion = r.Chart, r.ChartVersion
		bound.After, err = helmPlanValues(r.Values)
		if err != nil {
			return summary, evidence, err
		}
		afterParts = helmRevisionParts(*r)
		bound.History = afterParts
	}
	summary.Values = helmValuesDiff(beforeValues, bound.After)
	summary.After, afterObjects, err = summarizeHelmManifest(ctx, source, in.Target, afterParts, allowCluster)
	if err != nil {
		return summary, evidence, err
	}
	summary.Resources = helmResourceDiff(beforeObjects, afterObjects)
	content, err := json.Marshal(bound)
	if err != nil {
		return summary, evidence, httpx.Validation("Helm plan content is not serializable")
	}
	evidence.Digest = sha256.Sum256(content)
	return summary, evidence, nil
}

// helmSnapshotIdentity checks object UIDs; a resourceVersion is opaque.
func helmSnapshotIdentity(resourceVersion string, uids ...string) bool {
	for _, uid := range uids {
		if _, err := uuid.Parse(uid); err != nil {
			return false
		}
	}
	return resourceVersion != "" && len(resourceVersion) <= 128
}
