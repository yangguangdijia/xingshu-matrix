// Package assetcontract defines the offline ordinary-asset payload. It does not
// authenticate a service identity or grant access to a runtime resource.
package assetcontract

import (
	"regexp"
	"time"
)

const (
	Major           = 1
	Minor           = 0
	MaxAssets       = 512
	MaxPayloadBytes = 256 << 10
	MaxAge          = time.Hour
)

var opaqueID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

type Scope struct {
	Tenant      string `json:"tenant"`
	Space       string `json:"space"`
	Environment string `json:"environment"`
	Partition   string `json:"partition"`
}

type Reader struct {
	ServiceID     string `json:"service_id"`
	GrantRevision string `json:"grant_revision"`
}

// Grant is the local, trusted current posture and authority. It is never read
// from payload bytes and carries no credential or execution privilege.
type Grant struct {
	Scope                 Scope
	Reader                Reader
	ObservedAt, ExpiresAt time.Time
	ReadOnly              bool
}

type Asset struct {
	Key  string `json:"key"`
	Kind string `json:"kind"`
}

type Snapshot struct {
	Major      int       `json:"major"`
	Minor      int       `json:"minor"`
	Scope      Scope     `json:"scope"`
	Reader     Reader    `json:"reader"`
	ObservedAt time.Time `json:"observed_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Coverage   string    `json:"coverage"`
	Assets     []Asset   `json:"assets"`
}

func validGrant(g Grant, now time.Time) bool {
	return g.ReadOnly && validScope(g.Scope) && opaqueID.MatchString(g.Reader.ServiceID) && opaqueID.MatchString(g.Reader.GrantRevision) &&
		validTime(now) && g.ObservedAt.Equal(now) && validTime(g.ExpiresAt) && g.ExpiresAt.After(now)
}

func validScope(s Scope) bool {
	return opaqueID.MatchString(s.Tenant) && opaqueID.MatchString(s.Space) && opaqueID.MatchString(s.Environment) && opaqueID.MatchString(s.Partition)
}

func validTime(t time.Time) bool {
	return !t.IsZero() && t.UTC().Year() >= 1971 && t.UTC().Year() <= 9999
}

func validSnapshot(s Snapshot, g Grant, now time.Time) bool {
	if s.Scope != g.Scope || s.Reader != g.Reader || !validTime(s.ObservedAt) || !validTime(s.ExpiresAt) || s.ObservedAt.After(now) ||
		!s.ExpiresAt.After(s.ObservedAt) || s.ExpiresAt.Sub(s.ObservedAt) > MaxAge || s.ExpiresAt.After(g.ExpiresAt) ||
		(s.Coverage != "complete" && s.Coverage != "partial") || s.Assets == nil || len(s.Assets) > MaxAssets {
		return false
	}
	seen := make(map[string]bool, len(s.Assets))
	for _, a := range s.Assets {
		if !opaqueID.MatchString(a.Key) || seen[a.Key] {
			return false
		}
		seen[a.Key] = true
		switch a.Kind {
		case "cluster", "namespace", "workload", "service", "host":
		default:
			return false
		}
	}
	return true
}
