package observability

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

var (
	ErrScopedOncallDenied      = errors.New("scoped on-call access denied")
	ErrScopedOncallInvalid     = errors.New("invalid scoped on-call input")
	ErrScopedOncallConflict    = errors.New("scoped on-call request conflicts or expired")
	ErrScopedOncallUnavailable = errors.New("scoped on-call store unavailable")
)

const scopedCalendarMaxDays = 31
const scopedCalendarMaxShifts = 4096

type OncallLayer struct {
	Layer         int
	Start         time.Time
	Length        time.Duration
	EscalateAfter time.Duration
	Subjects      []int64
}

// OncallCalendar is one approved, versioned synthetic schedule. Holiday dates
// are interpreted in Timezone; rotations still advance by elapsed time.
type OncallCalendar struct {
	Version  uuid.UUID
	Timezone string
	Layers   []OncallLayer
	Holidays []string
}

type OncallAccess struct {
	Scope              IncidentScope
	ScheduleID         uuid.UUID
	Operation          string
	Layer              int
	Outgoing, Incoming int64
	IncidentID         uuid.UUID
	Swap               *OncallSwap
}

type OncallGrant struct {
	SubjectID int64
	Synthetic bool
	Calendar  OncallCalendar
}

// OncallAuthorizer proves the caller and the exact schedule, including access
// to its projected assignments. Incident operations must also authorize the
// named incident; swaps must authorize both parties and the requested layer.
// The calendar version must change with policy or configuration. No fallback
// scope or production adapter is provided. Callbacks must not reenter this store.
type OncallAuthorizer func(context.Context, *rbac.Principal, OncallAccess) (OncallGrant, error)

type ScopedOncall struct {
	db        store.DB
	authorize OncallAuthorizer
}

func NewScopedOncall(db store.DB, authorize OncallAuthorizer) (*ScopedOncall, error) {
	if db == nil || authorize == nil {
		return nil, ErrScopedOncallDenied
	}
	return &ScopedOncall{db: db, authorize: authorize}, nil
}

func (s *ScopedOncall) grant(ctx context.Context, a OncallAccess) (OncallGrant, error) {
	p := rbac.FromContext(ctx)
	if s == nil || s.db == nil || s.authorize == nil || ctx.Err() != nil || p == nil || p.UserID <= 0 || a.ScheduleID == uuid.Nil ||
		a.Scope.TenantID == uuid.Nil || a.Scope.ClusterID <= 0 || strings.TrimSpace(a.Scope.Environment) == "" || !validIntakeText(a.Scope.Environment, 128) ||
		!rbac.ValidNamespace(a.Scope.Namespace) || !p.CanEnv(a.Scope.Environment) || !p.CanCluster(a.Scope.ClusterID) || !p.CanNamespace(a.Scope.ClusterID, a.Scope.Namespace) {
		return OncallGrant{}, ErrScopedOncallDenied
	}
	perm := "oncall:manage"
	if a.Operation == "calendar" {
		perm = "oncall:read"
	}
	if !p.Can(perm) {
		return OncallGrant{}, ErrScopedOncallDenied
	}
	g, err := s.authorize(ctx, p, a)
	if err != nil || ctx.Err() != nil || g.SubjectID != p.UserID || !g.Synthetic || g.Calendar.Version == uuid.Nil {
		return OncallGrant{}, ErrScopedOncallDenied
	}
	if _, _, err := calendarLayers(g.Calendar); err != nil {
		return OncallGrant{}, ErrScopedOncallDenied
	}
	return g, nil
}

func oncallError(err error) error {
	switch {
	case err == nil, errors.Is(err, ErrScopedOncallDenied), errors.Is(err, ErrScopedOncallInvalid), errors.Is(err, ErrScopedOncallConflict):
		return err
	default:
		return ErrScopedOncallUnavailable
	}
}

func (s *ScopedOncall) recheck(ctx context.Context, a OncallAccess, g OncallGrant) error {
	current, err := s.grant(ctx, a)
	if err != nil || current.SubjectID != g.SubjectID || current.Calendar.Version != g.Calendar.Version {
		return ErrScopedOncallDenied
	}
	return nil
}

func loadScopedTimezone(name string) (*time.Location, error) {
	if name == "" || name == "Local" || len(name) > 128 {
		return nil, ErrScopedOncallInvalid
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, ErrScopedOncallInvalid
	}
	return loc, nil
}

func calendarLayers(c OncallCalendar) ([]Rotation, *time.Location, error) {
	loc, err := loadScopedTimezone(c.Timezone)
	if err != nil || len(c.Layers) < 1 || len(c.Layers) > 9 || len(c.Holidays) > 366 {
		return nil, nil, ErrScopedOncallInvalid
	}
	seen := map[int]bool{}
	ordered := slices.Clone(c.Layers)
	slices.SortFunc(ordered, func(a, b OncallLayer) int { return a.Layer - b.Layer })
	var prior time.Duration = -1
	out := make([]Rotation, 0, len(c.Layers))
	for _, l := range ordered {
		if l.Layer < 1 || l.Layer > 9 || seen[l.Layer] || !validIntakeTimestamp(l.Start) || l.Start.Nanosecond() != 0 || l.Length < time.Hour || l.Length > 30*24*time.Hour || l.Length%time.Second != 0 || len(l.Subjects) > 128 || l.EscalateAfter <= prior || l.EscalateAfter > 7*24*time.Hour {
			return nil, nil, ErrScopedOncallInvalid
		}
		seen[l.Layer] = true
		prior = l.EscalateAfter
		r := Rotation{Layer: l.Layer, Start: l.Start.UTC(), Length: l.Length}
		for _, id := range l.Subjects {
			if id <= 0 {
				return nil, nil, ErrScopedOncallInvalid
			}
			r.Members = append(r.Members, strconv.FormatInt(id, 10))
		}
		out = append(out, r)
	}
	for _, h := range c.Holidays {
		if d, err := time.Parse("2006-01-02", h); err != nil || d.Format("2006-01-02") != h {
			return nil, nil, ErrScopedOncallInvalid
		}
	}
	slices.SortFunc(out, func(a, b Rotation) int { return a.Layer - b.Layer })
	return out, loc, nil
}

type OncallSlot struct {
	Layer      int
	SubjectID  int64 // zero means explicitly uncovered
	Start, End time.Time
	Reason     string
}

type OncallWindow struct {
	Timezone string
	Slots    []OncallSlot
}

func validCalendarWindow(from, to time.Time) bool {
	return validIntakeTimestamp(from) && validIntakeTimestamp(to) && from.Nanosecond() == 0 && to.Nanosecond() == 0 && to.After(from) && to.Sub(from) <= scopedCalendarMaxDays*24*time.Hour
}

func activeBaseShift(r Rotation, at time.Time) (Shift, bool) {
	if at.Before(r.Start) {
		return Shift{}, false
	}
	// CurrentShift uses Duration; move the anchor by full cycles first so years
	// of elapsed time do not saturate that duration or change member order.
	if n := int64(len(r.Members)); n > 0 {
		cycle := int64(r.Length/time.Second) * n
		r.Start = time.Unix(r.Start.Unix()+((at.Unix()-r.Start.Unix())/cycle)*cycle, 0).UTC()
	}
	return CurrentShift(r, nil, at)
}

func buildOncallWindow(c OncallCalendar, overrides []Override, from, to time.Time) (OncallWindow, error) {
	if !validCalendarWindow(from, to) {
		return OncallWindow{}, ErrScopedOncallInvalid
	}
	rotations, loc, err := calendarLayers(c)
	if err != nil {
		return OncallWindow{}, err
	}
	out := OncallWindow{Timezone: c.Timezone, Slots: make([]OncallSlot, 0)}
	holidays := make(map[string]bool, len(c.Holidays))
	for _, h := range c.Holidays {
		holidays[h] = true
	}
	for _, r := range rotations {
		for at := from.UTC(); at.Before(to); {
			if len(out.Slots) >= scopedCalendarMaxShifts {
				return OncallWindow{}, ErrScopedOncallInvalid
			}
			local := at.In(loc)
			_, offset := local.Zone()
			// First split on the next date boundary under the current offset,
			// or on the timezone transition, whichever happens first. This also
			// covers jurisdictions that skip or repeat midnight.
			y, m, d := local.Date()
			nextDate := time.Date(y, m, d+1, 0, 0, 0, 0, time.UTC).Add(-time.Duration(offset) * time.Second)
			_, zoneEnd := local.ZoneBounds()
			end := earlierOncallTime(to, nextDate)
			if !zoneEnd.IsZero() && zoneEnd.After(at) {
				end = earlierOncallTime(end, zoneEnd)
			}
			slot := OncallSlot{Layer: r.Layer, Start: at, Reason: "uncovered"}
			if holidays[local.Format("2006-01-02")] {
				slot.Reason = "holiday"
			} else {
				if r.Start.After(at) {
					end = earlierOncallTime(end, r.Start)
				}
				if sh, ok := activeBaseShift(r, at); ok {
					end = earlierOncallTime(end, sh.End)
					slot.SubjectID, _ = strconv.ParseInt(sh.Username, 10, 64)
					slot.Reason = "rotation"
				}
				for _, o := range overrides {
					if o.Layer != r.Layer || !o.End.After(at) {
						continue
					}
					if o.Start.After(at) {
						end = earlierOncallTime(end, o.Start)
						continue
					}
					slot.SubjectID, _ = strconv.ParseInt(o.Username, 10, 64)
					slot.Reason = "confirmed_swap"
					end = earlierOncallTime(end, o.End)
				}
			}
			if !end.After(at) {
				return OncallWindow{}, ErrScopedOncallUnavailable
			}
			slot.End = end.UTC()
			out.Slots = append(out.Slots, slot)
			at = end
		}
	}
	return out, nil
}

func earlierOncallTime(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

func oncallScopeArgs(scope IncidentScope, id uuid.UUID) []any {
	return []any{scope.TenantID, id, scope.Environment, scope.ClusterID, scope.Namespace}
}

const oncallScopeWhere = `tenant_id=$1 AND schedule_id=$2 AND environment=$3 AND cluster_id=$4 AND namespace=$5`

func calendarOverrides(ctx context.Context, tx pgx.Tx, a OncallAccess, version uuid.UUID, from, to time.Time) ([]Override, error) {
	rows, err := tx.Query(ctx, `SELECT layer,incoming,starts_at,ends_at FROM obs_scoped_oncall_swaps WHERE `+oncallScopeWhere+
		` AND version=$6 AND confirmed_at IS NOT NULL AND starts_at<$8 AND ends_at>$7 ORDER BY layer,starts_at LIMIT 4097`,
		append(oncallScopeArgs(a.Scope, a.ScheduleID), version, from, to)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Override
	for rows.Next() {
		var o Override
		var id int64
		if err := rows.Scan(&o.Layer, &id, &o.Start, &o.End); err != nil {
			return nil, err
		}
		o.Username = strconv.FormatInt(id, 10)
		out = append(out, o)
	}
	if len(out) > scopedCalendarMaxShifts {
		return nil, ErrScopedOncallInvalid
	}
	return out, rows.Err()
}

func (s *ScopedOncall) Calendar(ctx context.Context, scope IncidentScope, schedule uuid.UUID, from, to time.Time) (OncallWindow, error) {
	a := OncallAccess{Scope: scope, ScheduleID: schedule, Operation: "calendar"}
	g, err := s.grant(ctx, a)
	if err != nil {
		return OncallWindow{}, err
	}
	if !validCalendarWindow(from, to) {
		return OncallWindow{}, ErrScopedOncallInvalid
	}
	var out OncallWindow
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		ovs, err := calendarOverrides(ctx, tx, a, g.Calendar.Version, from, to)
		if err != nil {
			return err
		}
		out, err = buildOncallWindow(g.Calendar, ovs, from, to)
		if err != nil {
			return err
		}
		return s.recheck(ctx, a, g)
	})
	if err != nil {
		return OncallWindow{}, oncallError(err)
	}
	return out, nil
}

// CalendarICS exports only coverage, not the subject identifiers or free text.
// UTC DTSTART/DTEND are exact and DTEND is exclusive; no feed or sync is created.
func (s *ScopedOncall) CalendarICS(ctx context.Context, scope IncidentScope, schedule uuid.UUID, from, to time.Time) (string, error) {
	p, err := s.Calendar(ctx, scope, schedule, from, to)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Matrix//Scoped Oncall//EN\r\nCALSCALE:GREGORIAN\r\n")
	const stamp = "20060102T150405Z"
	for _, slot := range p.Slots {
		kind := "Covered"
		if slot.SubjectID == 0 {
			kind = "Uncovered"
			if slot.Reason == "holiday" {
				kind = "Holiday (uncovered)"
			}
		}
		// UUID, one-digit layer and compact time keep the UID line within 75 octets.
		fmt.Fprintf(&b, "BEGIN:VEVENT\r\nUID:%s-%d-%s\r\nDTSTAMP:%s\r\nDTSTART:%s\r\nDTEND:%s\r\nSUMMARY:%s layer %d\r\nEND:VEVENT\r\n", schedule, slot.Layer, slot.Start.Format(stamp), slot.Start.Format(stamp), slot.Start.Format(stamp), slot.End.Format(stamp), kind, slot.Layer)
	}
	b.WriteString("END:VCALENDAR\r\n")
	return b.String(), nil
}
