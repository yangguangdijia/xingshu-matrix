package ordinaryhandoff

import (
	"sync"
	"time"
)

const maxEntries = 1024

type remembered struct {
	binding Binding
	expires time.Time
}

// Ledger remembers correlations only in memory, within a bounded replay window.
// It stores no event contents or receipt and does not survive a restart.
type Ledger struct {
	mu      sync.Mutex
	entries map[string]remembered
}

func (l *Ledger) Record(b Binding, now time.Time) (duplicate bool, err error) {
	if l == nil || b.Schema != Schema || !validScope(b.Scope) || !validSource(b.Source) || !digestID.MatchString(b.Digest) ||
		b.Key != fingerprint([]any{Schema, b.Scope, b.Source.Kind, b.Source.Key}) || !validTime(now) || !validTime(b.ExpiresAt) || !now.Before(b.ExpiresAt) || b.ExpiresAt.Sub(now) > MaxAge {
		return false, ErrUnavailable
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil {
		l.entries = map[string]remembered{}
	}
	for key, entry := range l.entries {
		if !now.Before(entry.expires) {
			delete(l.entries, key)
		}
	}
	if previous, ok := l.entries[b.Key]; ok {
		if previous.binding.Digest != b.Digest || previous.binding.Source != b.Source || previous.binding.Scope != b.Scope || !previous.binding.ExpiresAt.Equal(b.ExpiresAt) {
			return false, ErrConflict
		}
		return true, nil
	}
	if len(l.entries) >= maxEntries {
		return false, ErrUnavailable
	}
	l.entries[b.Key] = remembered{binding: b, expires: now.Add(MaxAge)}
	return false, nil
}
