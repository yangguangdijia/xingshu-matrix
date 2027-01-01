// Package serviceidentity models an opt-in, process-local service identity
// lifecycle for synthetic exercises. It cannot create a platform principal,
// sign credentials or authorize any platform operation.
package serviceidentity

import (
	"errors"
	"sync"
	"time"
)

var (
	ErrUnavailable = errors.New("synthetic service identity unavailable")
	ErrConflict    = errors.New("synthetic service identity revision conflict")
)

const (
	maxLifetime = 24 * time.Hour
	maxRecords  = 1024
)

type Duty string

const (
	Request Duty = "request"
	Approve Duty = "approve"
	Revoke  Duty = "revoke"
	Observe Duty = "observe"
)

// Operator is an already bound synthetic subject. It does not carry a token
// or a requested duty. Duties are fixed by the trusted host at construction.
type Operator struct {
	Space   int64
	Subject int64
}

type Assignment struct {
	Operator Operator
	Duty     Duty
}
type Ref struct {
	Space int64
	ID    uint64
}
type State string

const (
	Pending State = "pending"
	Active  State = "active"
	Expired State = "expired"
	Revoked State = "revoked"
)

type View struct {
	Ref                                Ref
	Revision                           uint64
	State                              State
	RequestedBy, ApprovedBy, RevokedBy int64
	CreatedAt, ExpiresAt, RevokedAt    time.Time
}

// Registry deliberately does not implement the auth or RBAC service. It
// models lifecycle state, not a reusable authorization or live credential.
type Registry struct {
	mu         sync.Mutex
	duties     map[Operator]Duty
	identities map[Ref]View
	now        func() time.Time
	observed   time.Time
}

// New requires explicit enablement and a closed list of synthetic actors.
// No subject may occupy multiple duties in the same space.
func New(enabled bool, assignments []Assignment) (*Registry, error) {
	if !enabled || len(assignments) == 0 || len(assignments) > maxRecords {
		return nil, ErrUnavailable
	}
	duties := make(map[Operator]Duty, len(assignments))
	for _, entry := range assignments {
		if entry.Operator.Space <= 0 || entry.Operator.Subject <= 0 || duties[entry.Operator] != "" {
			return nil, ErrUnavailable
		}
		switch entry.Duty {
		case Request, Approve, Revoke, Observe:
		default:
			return nil, ErrUnavailable
		}
		duties[entry.Operator] = entry.Duty
	}
	return &Registry{duties: duties, identities: make(map[Ref]View), now: time.Now}, nil
}

// allowed is checked before any lookup; foreign and absent identities have
// the same result. The caller must bind a from trusted synthetic context.
func (r *Registry) allowed(a Operator, ref Ref, duty Duty) bool {
	return r != nil && ref.Space == a.Space && ref.ID != 0 && r.duties[a] == duty
}

func (r *Registry) currentTime() time.Time {
	t := r.now().UTC()
	if t.After(r.observed) {
		r.observed = t
	}
	return r.observed
}

func at(v View, now time.Time) View {
	if v.State != Revoked && !now.Before(v.ExpiresAt) {
		v.State = Expired
	}
	return v
}

// Propose registers a finite window. Approval never starts a new window and
// there is no renewal or reuse of an expired or revoked reference.
func (r *Registry) Propose(a Operator, ref Ref, lifetime time.Duration) (View, error) {
	if !r.allowed(a, ref, Request) || lifetime <= 0 || lifetime > maxLifetime {
		return View{}, ErrUnavailable
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.identities[ref]; ok {
		return View{}, ErrConflict
	}
	if len(r.identities) >= maxRecords {
		return View{}, ErrUnavailable
	}
	now := r.currentTime()
	v := View{Ref: ref, Revision: 1, State: Pending, RequestedBy: a.Subject, CreatedAt: now, ExpiresAt: now.Add(lifetime)}
	r.identities[ref] = v
	return v, nil
}

func (r *Registry) Approve(a Operator, ref Ref, expected uint64) (View, error) {
	return r.change(a, ref, expected, Approve)
}

func (r *Registry) Revoke(a Operator, ref Ref, expected uint64) (View, error) {
	return r.change(a, ref, expected, Revoke)
}

func (r *Registry) change(a Operator, ref Ref, expected uint64, duty Duty) (View, error) {
	if !r.allowed(a, ref, duty) {
		return View{}, ErrUnavailable
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.identities[ref]
	if !ok || a.Subject == v.RequestedBy || (duty == Revoke && a.Subject == v.ApprovedBy) {
		return View{}, ErrUnavailable
	}
	now := r.currentTime()
	v = at(v, now)
	if v.Revision != expected {
		return View{}, ErrConflict
	}
	switch duty {
	case Approve:
		if v.State != Pending {
			return View{}, ErrConflict
		}
		v.State, v.ApprovedBy = Active, a.Subject
	case Revoke:
		if v.State != Pending && v.State != Active {
			return View{}, ErrConflict
		}
		v.State, v.RevokedBy, v.RevokedAt = Revoked, a.Subject, now
	default:
		return View{}, ErrUnavailable
	}
	v.Revision++
	r.identities[ref] = v
	return v, nil
}

// Status recomputes expiry under the same lock used for revocation. It is
// read-only and cannot turn a simulated Active state into platform access.
func (r *Registry) Status(a Operator, ref Ref) (View, error) {
	if !r.allowed(a, ref, Observe) {
		return View{}, ErrUnavailable
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.identities[ref]
	if !ok {
		return View{}, ErrUnavailable
	}
	return at(v, r.currentTime()), nil
}
