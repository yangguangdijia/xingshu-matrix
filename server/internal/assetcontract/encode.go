package assetcontract

import (
	"cmp"
	"encoding/json"
	"errors"
	"slices"
	"time"
)

// Observation is an ordinary synthetic asset already classified by its source.
// Only confirmed observations in the authorized partition are eligible.
type Observation struct {
	Scope     Scope
	Asset     Asset
	Confirmed bool
}

// EncodeSnapshot projects a single exact scope using an already-resolved grant.
// complete describes source coverage of that projection, not global inventory.
func EncodeSnapshot(now time.Time, grant Grant, observedAt, expiresAt time.Time, complete bool, rows []Observation) ([]byte, error) {
	invalid := errors.New("ordinary asset snapshot unavailable")
	if !validGrant(grant, now) || !expiresAt.After(now) {
		return nil, invalid
	}
	s := Snapshot{Major: Major, Minor: Minor, Scope: grant.Scope, Reader: grant.Reader,
		ObservedAt: observedAt.UTC(), ExpiresAt: expiresAt.UTC(), Coverage: "partial", Assets: []Asset{}}
	if complete {
		s.Coverage = "complete"
	}
	for _, row := range rows {
		if row.Scope != grant.Scope || !row.Confirmed {
			continue
		}
		if len(s.Assets) == MaxAssets {
			return nil, invalid
		}
		s.Assets = append(s.Assets, row.Asset)
	}
	if !validSnapshot(s, grant, now) {
		return nil, invalid
	}
	slices.SortFunc(s.Assets, func(a, b Asset) int { return cmp.Compare(a.Key, b.Key) })
	data, err := json.Marshal(s)
	if err != nil || len(data) > MaxPayloadBytes {
		return nil, invalid
	}
	return data, nil
}
