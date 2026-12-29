package cmdb

import (
	"fmt"
	"slices"
	"strings"

	"github.com/google/uuid"
)

func normalizeOfflineVSphere(s OfflineScope, a OfflineAsset) (OfflineObservation, error) {
	var typ string
	switch a.Kind {
	case "vcenter":
		typ = "vcenter"
	case "datacenter":
		typ = "idc"
	case "cluster":
		typ = "cluster"
	case "esxi", "vm":
		typ = "host"
	default:
		return OfflineObservation{}, fmt.Errorf("unsupported vSphere asset kind")
	}
	return normalizeOfflineAsset(s, a, typ)
}

func normalizeOfflineAsset(s OfflineScope, a OfflineAsset, typ string) (OfflineObservation, error) {
	name := strings.TrimSpace(a.Name)
	if !scopeToken(a.ExternalID) || name == "" || len(name) > 128 || strings.ContainsRune(name, 0) {
		return OfflineObservation{}, fmt.Errorf("invalid offline asset identity or name")
	}
	ip := canonicalIP(a.IP)
	if a.IP != "" && ip == "" {
		return OfflineObservation{}, fmt.Errorf("invalid offline asset IP")
	}
	key := offlineKey(s, a.Kind, a.ExternalID)
	item := OfflineObservation{ExternalKey: key, MergeKey: key, Type: typ, Name: name, IP: ip, Aliases: []string{key}}
	if typ != "host" && (a.MachineID != "" || a.UUID != "") {
		return OfflineObservation{}, fmt.Errorf("host identity on non-host asset")
	}
	if a.MachineID != "" {
		id := strings.ToLower(strings.TrimSpace(a.MachineID))
		if !scopeToken(id) || strings.Trim(id, "0") == "" {
			return OfflineObservation{}, fmt.Errorf("invalid offline machine identity")
		}
		item.Aliases = append(item.Aliases, "host:"+id)
	}
	if a.UUID != "" {
		id, err := uuid.Parse(a.UUID)
		if err != nil || id == uuid.Nil || id.String() == "ffffffff-ffff-ffff-ffff-ffffffffffff" {
			return OfflineObservation{}, fmt.Errorf("invalid offline BIOS identity")
		}
		item.Aliases = append(item.Aliases, "host:uuid:"+id.String())
	}
	// An instance ID is already available and stronger than a reused address.
	// Do not merge across collectors by IP, even in the same environment.
	return item, nil
}

type offlineIdentities struct {
	keys     map[string]bool
	byAlias  map[string]map[string]bool
	incoming map[string]int
}

func indexOfflineIdentities(scope OfflineScope, known []OfflineIdentity, previous, incoming []OfflineObservation) offlineIdentities {
	i := offlineIdentities{keys: make(map[string]bool), byAlias: make(map[string]map[string]bool), incoming: make(map[string]int)}
	add := func(key string, aliases []string) {
		if key == "" {
			return
		}
		i.keys[key] = true
		for _, alias := range aliases {
			if alias == "" {
				continue
			}
			if i.byAlias[alias] == nil {
				i.byAlias[alias] = make(map[string]bool)
			}
			i.byAlias[alias][key] = true
		}
	}
	for _, item := range known {
		if item.Env != scope.Env || item.Realm != scope.Realm {
			continue
		}
		add(item.MergeKey, append(slices.Clone(item.Aliases), item.MergeKey))
	}
	for _, item := range previous {
		// A draft proposal is not a governed asset. It can resolve to a
		// newly supplied authoritative identity on the next observation.
		if item.MergeKey != item.ExternalKey || i.keys[item.MergeKey] {
			add(item.MergeKey, item.Aliases)
		}
	}
	for _, item := range incoming {
		for _, alias := range item.Aliases {
			i.incoming[alias]++
		}
	}
	return i
}

func (i offlineIdentities) knownKey(key string) bool { return i.keys[key] }

func (i offlineIdentities) resolve(item, prior OfflineObservation) (string, bool) {
	key := prior.MergeKey
	if key == prior.ExternalKey && !i.knownKey(key) {
		key = ""
	}
	for _, alias := range item.Aliases {
		if i.incoming[alias] > 1 {
			return "", true
		}
		for candidate := range i.byAlias[alias] {
			if key != "" && key != candidate {
				return "", true
			}
			key = candidate
		}
	}
	if key == "" {
		key = item.ExternalKey
	}
	return key, false
}
