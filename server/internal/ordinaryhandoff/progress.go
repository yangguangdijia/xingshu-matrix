package ordinaryhandoff

import (
	"context"
	"time"
)

// Authority returns the currently authorized manual decision for a synthetic
// ordinary event. It never signs or sends a request to another system.
type Authority interface {
	CurrentHandoff(context.Context, Scope, Source) (Grant, error)
}

type Start struct {
	Binding   *Binding `json:"binding,omitempty"`
	Duplicate bool     `json:"duplicate"`
}

// StartPreview binds an explicit manual decision and deduplicates the local
// correlation. It creates no operation, notification, network or writeback.
func (l *Ledger) StartPreview(ctx context.Context, r Request, auth Authority) (Start, error) {
	b, err := authorizedBinding(ctx, r, auth)
	if err != nil {
		return Start{}, err
	}
	duplicate, err := l.Record(b, time.Now())
	if err != nil {
		return Start{}, err
	}
	return Start{Binding: &b, Duplicate: duplicate}, nil
}

const Unknown = "unknown"

type Progress struct {
	State      string     `json:"state"`
	ObservedAt *time.Time `json:"observed_at,omitempty"`
}

// ProjectProgress compares an already supplied synthetic receipt with exact
// current authorization and a known correlation. Missing or ambiguous results
// are neutral; the projection contains no action to retry or modify the event.
func (l *Ledger) ProjectProgress(ctx context.Context, r Request, receipt *Receipt, auth Authority) Progress {
	unknown := Progress{State: Unknown}
	if l == nil || receipt == nil {
		return unknown
	}
	b, err := authorizedBinding(ctx, r, auth)
	if err != nil {
		return unknown
	}
	now := time.Now()
	if !Matches(*receipt, b, now) || receipt.ObservedAt.Before(r.ObservedAt) || !l.contains(b, now) {
		return unknown
	}
	observed := receipt.ObservedAt.UTC()
	return Progress{State: receipt.State, ObservedAt: &observed}
}

func authorizedBinding(ctx context.Context, r Request, auth Authority) (Binding, error) {
	if auth == nil || ctx.Err() != nil || !validScope(r.Scope) || !validSource(r.Source) {
		return Binding{}, ErrUnavailable
	}
	first, err := auth.CurrentHandoff(ctx, r.Scope, r.Source)
	if err != nil || ctx.Err() != nil {
		return Binding{}, ErrUnavailable
	}
	b, err := Bind(r, first, time.Now())
	if err != nil {
		return Binding{}, err
	}
	current, err := auth.CurrentHandoff(ctx, r.Scope, r.Source)
	if err != nil || ctx.Err() != nil {
		return Binding{}, ErrUnavailable
	}
	latest, err := Bind(r, current, time.Now())
	if err != nil || latest.Digest != b.Digest {
		return Binding{}, ErrUnavailable
	}
	return latest, nil
}

func (l *Ledger) contains(b Binding, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry, ok := l.entries[b.Key]
	return ok && now.Before(entry.expires) && now.Before(b.ExpiresAt) && entry.binding.Digest == b.Digest && entry.binding.Scope == b.Scope && entry.binding.Source == b.Source && entry.binding.ExpiresAt.Equal(b.ExpiresAt)
}
