// Package ordinaryhandoff handles pre-supplied synthetic normal-operations handoffs.
// A binding is a correlation reference, never permission to dispatch or execute.
package ordinaryhandoff

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

const Schema = "matrix.warden.ordinary-handoff/v1"
const MaxAge = time.Hour

var opaqueID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
var digestID = regexp.MustCompile(`^[0-9a-f]{64}$`)
var ErrUnavailable = errors.New("ordinary synthetic handoff unavailable")
var ErrConflict = errors.New("ordinary synthetic source already has a different binding")

type Scope struct {
	Tenant      string `json:"tenant"`
	Space       string `json:"space"`
	Environment string `json:"environment"`
	Partition   string `json:"partition"`
}

type Source struct {
	Kind    string `json:"kind"`
	Key     string `json:"key"`
	Version string `json:"version"`
}

type Request struct {
	Schema        string    `json:"schema"`
	Scope         Scope     `json:"scope"`
	Source        Source    `json:"source"`
	Actor         string    `json:"actor"`
	Decision      string    `json:"decision"`
	GrantRevision string    `json:"grant_revision"`
	ObservedAt    time.Time `json:"observed_at"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// Grant is a current decision from the trusted local caller. Wire fields only
// bind a request to this decision; they confer no permissions on their own.
type Grant struct {
	Scope          Scope
	Source         Source
	Actor          string
	Decision       string
	Revision       string
	ExpiresAt      time.Time
	ManualApproved bool
}

type Binding struct {
	Schema    string    `json:"schema"`
	Scope     Scope     `json:"scope"`
	Source    Source    `json:"source"`
	Key       string    `json:"key"`
	Digest    string    `json:"digest"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Receipt describes only an offline preview and carries no operational handle.
type Receipt struct {
	Binding    Binding   `json:"binding"`
	State      string    `json:"state"`
	ObservedAt time.Time `json:"observed_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

const (
	PendingHumanReview = "pending_human_review"
	NeedsDetails       = "needs_details"
)

func Bind(r Request, g Grant, now time.Time) (Binding, error) {
	if r.Schema != Schema || !validScope(r.Scope) || !validSource(r.Source) || !opaqueID.MatchString(r.Actor) || !opaqueID.MatchString(r.Decision) || !opaqueID.MatchString(r.GrantRevision) ||
		!g.ManualApproved || g.Scope != r.Scope || g.Source != r.Source || g.Actor != r.Actor || g.Decision != r.Decision || g.Revision != r.GrantRevision ||
		!validWindow(r.ObservedAt, r.ExpiresAt, now) || !validTime(g.ExpiresAt) || r.ExpiresAt.After(g.ExpiresAt) {
		return Binding{}, ErrUnavailable
	}
	r.ObservedAt, r.ExpiresAt = r.ObservedAt.UTC(), r.ExpiresAt.UTC()
	// One handoff per ordinary source in one exact scope, independent of actor or
	// revision. Changing a binding cannot create another preview by changing its key.
	key := fingerprint([]any{Schema, r.Scope, r.Source.Kind, r.Source.Key})
	return Binding{Schema: Schema, Scope: r.Scope, Source: r.Source, Key: key, Digest: fingerprint(r), ExpiresAt: r.ExpiresAt}, nil
}

func validScope(s Scope) bool {
	return opaqueID.MatchString(s.Tenant) && opaqueID.MatchString(s.Space) && opaqueID.MatchString(s.Environment) && opaqueID.MatchString(s.Partition)
}
func validSource(s Source) bool {
	switch s.Kind {
	case "ordinary_alert", "ordinary_incident", "ordinary_change":
	default:
		return false
	}
	return opaqueID.MatchString(s.Key) && opaqueID.MatchString(s.Version)
}
func validTime(t time.Time) bool {
	return !t.IsZero() && t.UTC().Year() >= 1971 && t.UTC().Year() <= 9999
}
func validWindow(observed, expires, now time.Time) bool {
	return validTime(observed) && validTime(expires) && validTime(now) && !observed.After(now) && now.Before(expires) && expires.Sub(observed) <= MaxAge
}
func fingerprint(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Matches checks scope, source version and the exact existing correlation before
// a receipt may influence a projection. Unknown/invalid receipts grant no state.
func Matches(r Receipt, b Binding, now time.Time) bool {
	return r.Binding.Schema == Schema && r.Binding.Scope == b.Scope && r.Binding.Source == b.Source && r.Binding.Key == b.Key && r.Binding.Digest == b.Digest &&
		r.Binding.ExpiresAt.Equal(b.ExpiresAt) && digestID.MatchString(b.Key) && digestID.MatchString(b.Digest) &&
		validWindow(r.ObservedAt, r.ExpiresAt, now) && !r.ExpiresAt.After(b.ExpiresAt) &&
		(r.State == PendingHumanReview || r.State == NeedsDetails)
}
