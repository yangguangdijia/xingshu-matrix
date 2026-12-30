package approval

import (
	"cmp"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const maxLedgerWindow = 90 * 24 * time.Hour
const maxChangeSlot = 7 * 24 * time.Hour
const maxLedgerEntries = 4096

type OfflineCalendarScope struct {
	Environment string
	ClusterID   int64
	Namespace   string // empty means the entire cluster
}

type OfflineCalendarFreeze struct {
	ID         string
	Scope      OfflineCalendarScope
	Start, End time.Time
	Level      string // hard or soft
}

type OfflineChangeEntry struct {
	ID         string
	Intent     OfflineChangeIntent
	Start, End time.Time
}

type OfflineCalendarItem struct {
	Entry                            OfflineChangeEntry
	HardFrozen, SoftFrozen, Conflict bool
}

type offlineLedgerEntry struct {
	entry        OfflineChangeEntry
	registeredAt time.Time
	events       []OfflineChangeEvent
}

// OfflineChangeLedger is an isolated synthetic ledger. Construct a separate
// instance per trusted tenant; it has no persistence or runtime integration.
// The caller supplies current principals and a complete resolved freeze snapshot.
type OfflineChangeLedger struct {
	mu      sync.RWMutex
	entries map[string]*offlineLedgerEntry
	freezes []OfflineCalendarFreeze
}

var errLedgerUnavailable = errors.New("offline change unavailable or outside authorized scope")

func NewOfflineChangeLedger(freezes []OfflineCalendarFreeze) (*OfflineChangeLedger, error) {
	if len(freezes) > maxLedgerEntries {
		return nil, errors.New("too many offline freeze windows")
	}
	ids := make(map[string]bool, len(freezes))
	for _, f := range freezes {
		if !validOfflineChangeValue(f.ID) || ids[f.ID] || !validCalendarScope(f.Scope) || !validCalendarSpan(f.Start, f.End, maxLedgerWindow) || (f.Level != "hard" && f.Level != "soft") {
			return nil, errors.New("invalid or duplicate offline freeze window")
		}
		ids[f.ID] = true
	}
	return &OfflineChangeLedger{entries: make(map[string]*offlineLedgerEntry), freezes: slices.Clone(freezes)}, nil
}

func calendarScope(i OfflineChangeIntent) OfflineCalendarScope {
	return OfflineCalendarScope{i.Environment, i.ClusterID, i.Namespace}
}

func validCalendarScope(s OfflineCalendarScope) bool {
	return validOfflineChangeValue(s.Environment) && s.Environment != "*" && s.ClusterID > 0 && (s.Namespace == "" || rbac.ValidNamespace(s.Namespace))
}

func validCalendarSpan(start, end time.Time, limit time.Duration) bool {
	return !start.IsZero() && !end.IsZero() && end.After(start) && end.Sub(start) <= limit
}

func calendarOverlaps(start, end, otherStart, otherEnd time.Time) bool {
	return start.Before(otherEnd) && otherStart.Before(end)
}

func calendarScopesOverlap(a, b OfflineCalendarScope) bool {
	return a.Environment == b.Environment && a.ClusterID == b.ClusterID && (a.Namespace == "" || b.Namespace == "" || a.Namespace == b.Namespace)
}

func calendarContains(outer, inner OfflineCalendarScope) bool {
	return outer.Environment == inner.Environment && outer.ClusterID == inner.ClusterID && (outer.Namespace == "" || outer.Namespace == inner.Namespace)
}

func calendarCan(p *rbac.Principal, s OfflineCalendarScope, perm string) bool {
	return p != nil && p.UserID > 0 && p.Scopes != nil && !p.MustChangePassword && p.CanEnv(s.Environment) &&
		offlineChangeCan(p, OfflineChangeIntent{Environment: s.Environment, ClusterID: s.ClusterID, Namespace: s.Namespace}, perm)
}

// Register adds a synthetic plan even if it overlaps a freeze; planning never
// approves a change. Admission uses the resolved operation permission.
func (l *OfflineChangeLedger) Register(p *rbac.Principal, rule OfflineChangeRule, e OfflineChangeEntry, at time.Time) error {
	scope := calendarScope(e.Intent)
	if !validCalendarScope(scope) || !validOfflineChangeValue(e.ID) || !validOfflineChangeValue(e.Intent.TargetID) ||
		!validOfflineChangeValue(e.Intent.Operation) || !validOfflineChangeValue(e.Intent.OperationRevision) ||
		!validCalendarSpan(e.Start, e.End, maxChangeSlot) || at.IsZero() || e.Start.Before(at) {
		return errors.New("invalid offline change registration")
	}
	if rule.Operation != e.Intent.Operation || !concreteOfflinePermission(rule.RequiredPermission) || !calendarCan(p, scope, rule.RequiredPermission) {
		return errLedgerUnavailable
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.entries == nil || len(l.entries) >= maxLedgerEntries || l.entries[e.ID] != nil {
		return errors.New("offline change cannot be registered")
	}
	e.Start, e.End = e.Start.UTC(), e.End.UTC()
	l.entries[e.ID] = &offlineLedgerEntry{entry: e, registeredAt: at.UTC()}
	return nil
}

// Calendar projects only visible rows before deriving overlap or conflict
// flags. A namespace projection does not disclose freezes or registrations
// whose entire scope is not readable by the caller.
func (l *OfflineChangeLedger) Calendar(p *rbac.Principal, scope OfflineCalendarScope, start, end time.Time) ([]OfflineCalendarItem, error) {
	if !validCalendarScope(scope) || !validCalendarSpan(start, end, maxLedgerWindow) || !calendarCan(p, scope, "cluster:read") {
		return nil, errLedgerUnavailable
	}
	l.mu.RLock()
	defer l.mu.RUnlock()
	visible := make([]OfflineCalendarItem, 0)
	for _, v := range l.entries {
		e := v.entry
		s := calendarScope(e.Intent)
		if calendarContains(scope, s) && calendarCan(p, s, "cluster:read") && calendarOverlaps(start, end, e.Start, e.End) {
			visible = append(visible, OfflineCalendarItem{Entry: e})
		}
	}
	for i := range visible {
		item := &visible[i]
		item.HardFrozen, item.SoftFrozen = l.freezeFlags(item.Entry, start, end, func(f OfflineCalendarFreeze) bool { return calendarCan(p, f.Scope, "cluster:read") })
		for j := range visible {
			if i == j {
				continue
			}
			peer := visible[j].Entry
			if calendarScopesOverlap(calendarScope(item.Entry.Intent), calendarScope(peer.Intent)) && calendarOverlaps(maxCalendarTime(start, item.Entry.Start), minCalendarTime(end, item.Entry.End), peer.Start, peer.End) {
				item.Conflict = true
				break
			}
		}
	}
	slices.SortFunc(visible, func(a, b OfflineCalendarItem) int {
		return cmp.Or(a.Entry.Start.Compare(b.Entry.Start), cmp.Compare(a.Entry.ID, b.Entry.ID))
	})
	return visible, nil
}

func maxCalendarTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
func minCalendarTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (l *OfflineChangeLedger) freezeFlags(e OfflineChangeEntry, start, end time.Time, show func(OfflineCalendarFreeze) bool) (hard, soft bool) {
	for _, f := range l.freezes {
		if show(f) && calendarScopesOverlap(calendarScope(e.Intent), f.Scope) && calendarOverlaps(maxCalendarTime(start, e.Start), minCalendarTime(end, e.End), f.Start, f.End) {
			hard = hard || f.Level == "hard"
			soft = soft || f.Level == "soft"
		}
	}
	return hard, soft
}

// gateFacts intersects the registered plan with the authoritative fixture
// window. It may only add restrictions to the existing production gate.
func (l *OfflineChangeLedger) gateFacts(id string, intent OfflineChangeIntent, f OfflineChangeFacts, at time.Time) (OfflineChangeFacts, error) {
	l.mu.RLock()
	defer l.mu.RUnlock()
	record := l.entries[id]
	if record == nil || record.entry.Intent != intent || f.Registration.ID != id || at.IsZero() || at.Before(record.entry.Start) || !at.Before(record.entry.End) {
		return OfflineChangeFacts{}, errLedgerUnavailable
	}
	hard, soft := l.freezeFlags(record.entry, record.entry.Start, record.entry.End, func(OfflineCalendarFreeze) bool { return true })
	// Keep the parent gate's independent current-window evidence intact, even
	// when the ledger fixture has no intersecting freeze windows.
	f.Window.Frozen = f.Window.Frozen || hard
	f.Rule.AdvisoryWouldBlock = f.Rule.AdvisoryWouldBlock || soft
	return f, nil
}

func (l *OfflineChangeLedger) CaptureApproval(id string, ticket Ticket, intent OfflineChangeIntent, f OfflineChangeFacts, at time.Time) (OfflineChangeApproval, error) {
	facts, err := l.gateFacts(id, intent, f, at)
	if err != nil {
		return OfflineChangeApproval{}, err
	}
	return CaptureOfflineChangeApproval(ticket, intent, facts, at)
}

func (l *OfflineChangeLedger) RecheckApproval(id string, approved OfflineChangeApproval, ticket Ticket, intent OfflineChangeIntent, f OfflineChangeFacts, at time.Time) (OfflineChangeRecheck, error) {
	facts, err := l.gateFacts(id, intent, f, at)
	if err != nil {
		return OfflineChangeRecheck{}, err
	}
	return RecheckOfflineChangeBeforeDispatch(approved, ticket, intent, facts, at)
}
