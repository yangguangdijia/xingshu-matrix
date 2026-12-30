package approval

import (
	"errors"
	"slices"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const maxOfflineChangeEvents = 128

// OfflineChangeEvent records an observed synthetic status. Recording an event
// never runs or approves an operation, nor does it verify an external outcome.
type OfflineChangeEvent struct {
	Kind string
	At   time.Time
}

// AppendEvent uses the resolved operation permission and a compare-and-append
// sequence so unrelated concurrent fixture writers cannot reorder a timeline.
func (l *OfflineChangeLedger) AppendEvent(p *rbac.Principal, id string, rule OfflineChangeRule, expected int, event OfflineChangeEvent) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.entries[id]
	if r == nil || rule.Operation != r.entry.Intent.Operation || !concreteOfflinePermission(rule.RequiredPermission) || !calendarCan(p, calendarScope(r.entry.Intent), rule.RequiredPermission) {
		return errLedgerUnavailable
	}
	if expected != len(r.events) || len(r.events) >= maxOfflineChangeEvents || event.At.IsZero() {
		return errors.New("offline change timeline changed or event invalid")
	}
	previous := OfflineChangeEvent{Kind: "registered", At: r.registeredAt}
	if n := len(r.events); n > 0 {
		previous = r.events[n-1]
	}
	if event.At.Before(previous.At) || !allowedOfflineTimelineTransition(previous.Kind, event.Kind) {
		return errors.New("invalid offline change timeline transition")
	}
	if event.Kind == "started" && (event.At.Before(r.entry.Start) || !event.At.Before(r.entry.End)) {
		return errors.New("offline start is outside registration window")
	}
	event.At = event.At.UTC()
	r.events = append(r.events, event)
	return nil
}

func allowedOfflineTimelineTransition(previous, next string) bool {
	switch previous {
	case "registered":
		return next == "submitted" || next == "cancelled"
	case "submitted":
		return next == "reviewed" || next == "rejected" || next == "cancelled"
	case "reviewed":
		return next == "started" || next == "cancelled"
	case "started":
		return next == "result_reported" || next == "failed" || next == "unknown"
	case "unknown":
		return next == "result_reported" || next == "failed"
	case "result_reported":
		return next == "verified" || next == "failed" || next == "unknown"
	case "verified":
		return next == "completed" || next == "failed"
	case "failed":
		return next == "rollback_reported"
	case "rollback_reported":
		return next == "rollback_verified" || next == "rollback_failed"
	}
	return false
}

func (l *OfflineChangeLedger) Timeline(p *rbac.Principal, id string) ([]OfflineChangeEvent, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	r := l.entries[id]
	if r == nil || !calendarCan(p, calendarScope(r.entry.Intent), "cluster:read") {
		return nil, errLedgerUnavailable
	}
	return append([]OfflineChangeEvent{{Kind: "registered", At: r.registeredAt}}, slices.Clone(r.events)...), nil
}
