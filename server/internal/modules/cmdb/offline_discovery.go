package cmdb

import (
	"fmt"
	"slices"
	"strings"
)

// OfflineScope binds a collector and the identity realm it is allowed to reconcile.
// The caller supplies this binding independently of the batch it receives.
type OfflineScope struct {
	Env, Realm, Provider, Account, Region string
}

type OfflineBatch struct {
	Scope       OfflineScope
	Generation  int64
	Mode        string
	RateLimited bool
	Assets      []OfflineAsset
}

// OfflineAsset is an allowlisted projection, not a provider API payload.
// UUID is a product/BIOS UUID; ExternalID is the provider-local immutable ID.
type OfflineAsset struct {
	ExternalID, Kind, Name, IP string
	MachineID, UUID            string
}

type OfflineObservation struct {
	ExternalKey, MergeKey, Type, Name, IP string
	Aliases                               []string
	MissingComplete                       int
}

// OfflineIdentity is an already known asset with an independently assigned
// environment and realm. Cloud IDs in Aliases must be account/region-qualified.
type OfflineIdentity struct {
	Env, Realm, MergeKey string
	Aliases              []string
}

type OfflineCheckpoint struct {
	Scope        OfflineScope
	Generation   int64
	Mode         string
	Observations []OfflineObservation
}

type OfflineResult struct {
	Checkpoint  OfflineCheckpoint
	RateLimited bool
	Drafts      []OfflineObservation
	Unresolved  []string
	Missing     []string
}

// offlineNormalizer is the adapter seam. Adding providers is an explicit
// allowlist change, not a credential, transport, or endpoint registration.
type offlineNormalizer func(OfflineScope, OfflineAsset) (OfflineObservation, error)

func offlineAdapter(provider string) offlineNormalizer {
	switch provider {
	case "aliyun", "tencent", "huawei":
		return normalizeOfflineCloud
	case "vsphere":
		return normalizeOfflineVSphere
	default:
		return nil
	}
}

func scopeToken(s string) bool {
	if s == "" || len(s) > 128 {
		return false
	}
	for _, r := range s {
		if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || r == '-' || r == '_' || r == '.') {
			return false
		}
	}
	return true
}

func offlineKey(s OfflineScope, typ, id string) string {
	return offlinePrefix(s) + typ + "/" + id
}

func offlinePrefix(s OfflineScope) string {
	return "offline:" + s.Provider + "/" + s.Realm + "/" + s.Account + "/" + s.Region + "/"
}

func normalizeOfflineCloud(s OfflineScope, a OfflineAsset) (OfflineObservation, error) {
	var typ string
	switch a.Kind {
	case "instance":
		typ = "host"
	case "database":
		typ = "database"
	case "load_balancer":
		typ = "load_balancer"
	case "object_bucket":
		typ = "object_bucket"
	case "vpc":
		typ = "vpc"
	case "subnet":
		typ = "subnet"
	default:
		return OfflineObservation{}, fmt.Errorf("unsupported cloud asset kind")
	}
	return normalizeOfflineAsset(s, a, typ)
}

// ReconcileOfflineDiscovery consumes a bound snapshot and returns the next
// checkpoint and proposals. It performs no IO and never mutates known assets.
// A caller must persist the result with a generation check before reusing it.
func ReconcileOfflineDiscovery(scope OfflineScope, previous OfflineCheckpoint, batch OfflineBatch, known []OfflineIdentity) (OfflineResult, error) {
	adapter := offlineAdapter(scope.Provider)
	if adapter == nil || !scopeToken(scope.Env) || !scopeToken(scope.Realm) || !scopeToken(scope.Account) || !scopeToken(scope.Region) || batch.Scope != scope {
		return OfflineResult{}, fmt.Errorf("unsupported or mismatched offline discovery scope")
	}
	if batch.Generation < 1 || batch.Generation <= previous.Generation || len(batch.Assets) > 2000 {
		return OfflineResult{}, fmt.Errorf("stale generation or invalid offline batch size")
	}
	if (previous.Generation == 0 && (previous.Scope != (OfflineScope{}) || previous.Mode != "" || len(previous.Observations) > 0)) || (previous.Generation != 0 && (previous.Generation < 0 || previous.Scope != scope)) {
		return OfflineResult{}, fmt.Errorf("checkpoint is not bound to this offline scope")
	}
	mode := batch.Mode
	switch mode {
	case "complete", "partial", "delta":
	case "failed", "not_scanned":
		if len(batch.Assets) > 0 {
			return OfflineResult{}, fmt.Errorf("failed or unscanned batch carries observations")
		}
	default:
		return OfflineResult{}, fmt.Errorf("invalid offline discovery mode")
	}
	if mode == "delta" && (previous.Generation < 1 || batch.Generation != previous.Generation+1 || !slices.Contains([]string{"complete", "partial", "delta"}, previous.Mode)) {
		return OfflineResult{}, fmt.Errorf("offline delta has no contiguous usable baseline")
	}
	if batch.RateLimited && (mode == "complete" || mode == "delta") {
		mode = "partial"
	}
	return reconcileOffline(scope, previous, batch, mode, adapter, known)
}

func reconcileOffline(scope OfflineScope, previous OfflineCheckpoint, batch OfflineBatch, mode string, adapter offlineNormalizer, known []OfflineIdentity) (OfflineResult, error) {
	out := OfflineResult{Checkpoint: OfflineCheckpoint{Scope: scope, Generation: batch.Generation, Mode: mode}, RateLimited: batch.RateLimited}
	prefix := offlinePrefix(scope)
	last := make(map[string]OfflineObservation, len(previous.Observations))
	for _, item := range previous.Observations {
		if !strings.HasPrefix(item.ExternalKey, prefix) || item.MergeKey == "" || item.MissingComplete < 0 || item.MissingComplete > 2 {
			return OfflineResult{}, fmt.Errorf("invalid offline observation checkpoint")
		}
		item.Aliases = slices.Clone(item.Aliases)
		if _, exists := last[item.ExternalKey]; exists {
			return OfflineResult{}, fmt.Errorf("duplicate offline observation checkpoint")
		}
		last[item.ExternalKey] = item
	}
	if mode == "failed" || mode == "not_scanned" {
		for _, item := range last {
			out.Checkpoint.Observations = append(out.Checkpoint.Observations, item)
		}
		slices.SortFunc(out.Checkpoint.Observations, compareOfflineObservations)
		return out, nil
	}
	items := make([]OfflineObservation, 0, len(batch.Assets))
	seen := make(map[string]bool, len(batch.Assets))
	for _, asset := range batch.Assets {
		item, err := adapter(scope, asset)
		if err != nil {
			return OfflineResult{}, err
		}
		if seen[item.ExternalKey] {
			return OfflineResult{}, fmt.Errorf("duplicate offline observation")
		}
		seen[item.ExternalKey] = true
		items = append(items, item)
	}
	identities := indexOfflineIdentities(scope, known, previous.Observations, items)
	resolved := make(map[string]string, len(items))
	matches := make(map[string]int, len(items))
	for _, item := range items {
		if key, conflict := identities.resolve(item, last[item.ExternalKey]); !conflict {
			resolved[item.ExternalKey] = key
			matches[key]++
		}
	}
	for _, item := range items {
		prior := last[item.ExternalKey]
		delete(last, item.ExternalKey)
		key := resolved[item.ExternalKey]
		if key == "" || matches[key] != 1 {
			out.Unresolved = append(out.Unresolved, item.ExternalKey)
			// Positive evidence cancels an absence streak even when its new identity is ambiguous.
			if prior.ExternalKey != "" {
				prior.MissingComplete = 0
				out.Checkpoint.Observations = append(out.Checkpoint.Observations, prior)
			}
			continue
		}
		item.MergeKey = key
		out.Checkpoint.Observations = append(out.Checkpoint.Observations, item)
		if prior.MergeKey == "" && !identities.knownKey(key) {
			out.Drafts = append(out.Drafts, item)
		}
	}
	// Ambiguous rows could describe another previously observed asset; do not
	// treat such a run as authoritative evidence of any absence.
	if len(out.Unresolved) > 0 && mode == "complete" {
		out.Checkpoint.Mode = "partial"
	}
	for _, item := range last {
		if out.Checkpoint.Mode == "complete" {
			item.MissingComplete = min(2, item.MissingComplete+1)
			if item.MissingComplete == 2 {
				out.Missing = append(out.Missing, item.ExternalKey)
			}
		}
		out.Checkpoint.Observations = append(out.Checkpoint.Observations, item)
	}
	slices.SortFunc(out.Checkpoint.Observations, compareOfflineObservations)
	slices.SortFunc(out.Drafts, compareOfflineObservations)
	slices.Sort(out.Unresolved)
	slices.Sort(out.Missing)
	return out, nil
}

func compareOfflineObservations(a, b OfflineObservation) int {
	return strings.Compare(a.ExternalKey, b.ExternalKey)
}
