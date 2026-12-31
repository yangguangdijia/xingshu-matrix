package sqlchangepreview

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

const (
	SlowQueryComplete = "complete"
	SlowQuerySampled  = "sampled"
	SlowQueryMissing  = "missing"
	maxSlowQueryHours = 168
	maxSlowQueryRows  = 4096
)

var ErrSlowQueryUnavailable = errors.New("offline slow query scope or summary unavailable")

// SlowQueryScope is one exact, synthetic database partition. DatabaseID is an
// opaque inventory reference, not a connection parameter or database name.
type SlowQueryScope struct {
	Tenant     int64
	Project    approval.OfflineCalendarScope
	DatabaseID uuid.UUID
	Engine     Engine
}

type SlowQueryAccess struct {
	Reader        Reader
	Principal     *rbac.Principal
	Scope         SlowQueryScope
	SyntheticOnly bool
}

type SlowQueryCoverage struct {
	Scope SlowQueryScope
	Start time.Time
	State string
}

// SlowQuerySummary contains pre-sanitized count/latency deltas for one hour.
// Its externally supplied UUID is opaque, with no SQL, literals, or plans.
type SlowQuerySummary struct {
	Scope                  SlowQueryScope
	Fingerprint            uuid.UUID
	Start                  time.Time
	Calls                  uint64
	LatencyMeasured        bool
	TotalMicros, MaxMicros uint64
}

type SlowQueryWindow struct{ From, To time.Time }

type slowQueryKey struct {
	from        time.Time
	fingerprint uuid.UUID
}

type SlowQuerySnapshot struct {
	scope    SlowQueryScope
	window   SlowQueryWindow
	coverage map[time.Time]string
	rows     map[slowQueryKey]SlowQuerySummary
}

type SlowQueryHour struct {
	Start time.Time
	State string
}

// PrepareSlowQuerySnapshot consumes trusted fixture projections only. Coverage
// is independent of rows: an hour without a coverage attestation is missing.
func PrepareSlowQuerySnapshot(ctx context.Context, access SlowQueryAccess, scope SlowQueryScope, window SlowQueryWindow, coverage []SlowQueryCoverage, summaries []SlowQuerySummary) (SlowQuerySnapshot, error) {
	if !mayReadSlowQueries(ctx, access, scope) || !slowQueryBoundary(window.From) || !slowQueryBoundary(window.To) ||
		!window.From.Before(window.To) || window.To.Sub(window.From) > maxSlowQueryHours*time.Hour {
		return SlowQuerySnapshot{}, ErrSlowQueryUnavailable
	}
	window.From, window.To = window.From.UTC(), window.To.UTC()
	s := SlowQuerySnapshot{scope: scope, window: window, coverage: make(map[time.Time]string), rows: make(map[slowQueryKey]SlowQuerySummary)}
	for _, c := range coverage {
		if c.Scope != scope || c.Start.Before(window.From) || !c.Start.Before(window.To) {
			continue
		}
		if ctx.Err() != nil || !slowQueryBoundary(c.Start) || (c.State != SlowQueryComplete && c.State != SlowQuerySampled && c.State != SlowQueryMissing) {
			return SlowQuerySnapshot{}, ErrSlowQueryUnavailable
		}
		start := c.Start.UTC()
		if prior := s.coverage[start]; prior != "" && prior != c.State {
			return SlowQuerySnapshot{}, ErrSlowQueryUnavailable
		}
		s.coverage[start] = c.State
	}
	for _, r := range summaries {
		if r.Scope != scope || r.Start.Before(window.From) || !r.Start.Before(window.To) {
			continue
		}
		r.Start = r.Start.UTC()
		if ctx.Err() != nil || !slowQueryBoundary(r.Start) || r.Fingerprint == uuid.Nil || r.Calls == 0 || r.Calls > 1_000_000_000 ||
			!validSlowQueryLatency(r) || (s.coverage[r.Start] != SlowQueryComplete && s.coverage[r.Start] != SlowQuerySampled) {
			return SlowQuerySnapshot{}, ErrSlowQueryUnavailable
		}
		key := slowQueryKey{r.Start, r.Fingerprint}
		if previous, exists := s.rows[key]; exists {
			if previous != r {
				return SlowQuerySnapshot{}, ErrSlowQueryUnavailable
			}
			continue
		}
		if len(s.rows) >= maxSlowQueryRows {
			return SlowQuerySnapshot{}, ErrSlowQueryUnavailable
		}
		s.rows[key] = r
	}
	if ctx.Err() != nil {
		return SlowQuerySnapshot{}, ErrSlowQueryUnavailable
	}
	return s, nil
}

func (s SlowQuerySnapshot) Coverage(ctx context.Context, access SlowQueryAccess) ([]SlowQueryHour, error) {
	if !mayReadSlowQueries(ctx, access, s.scope) {
		return nil, ErrSlowQueryUnavailable
	}
	out := make([]SlowQueryHour, 0, int(s.window.To.Sub(s.window.From)/time.Hour))
	for t := s.window.From; t.Before(s.window.To); t = t.Add(time.Hour) {
		out = append(out, SlowQueryHour{t, s.coverageAt(t)})
	}
	if ctx.Err() != nil {
		return nil, ErrSlowQueryUnavailable
	}
	return out, nil
}

func (s SlowQuerySnapshot) coverageAt(t time.Time) string {
	if state := s.coverage[t]; state != "" {
		return state
	}
	return SlowQueryMissing
}

func mayReadSlowQueries(ctx context.Context, a SlowQueryAccess, scope SlowQueryScope) bool {
	p := rbac.FromContext(ctx)
	return ctx.Err() == nil && a.SyntheticOnly && scope == a.Scope && scope.Tenant > 0 && scope.Tenant == a.Reader.Tenant &&
		scope.DatabaseID != uuid.Nil && (scope.Engine == MySQL || scope.Engine == PostgreSQL) && p != nil && p.UserID == a.Reader.Subject &&
		mayPreview(p, a.Reader, scope.Project) && mayPreview(a.Principal, a.Reader, scope.Project)
}

func slowQueryBoundary(t time.Time) bool {
	return t.Year() >= 1971 && t.Year() <= 9999 && t.Equal(t.Truncate(time.Hour))
}

func validSlowQueryLatency(r SlowQuerySummary) bool {
	if !r.LatencyMeasured {
		return r.TotalMicros == 0 && r.MaxMicros == 0
	}
	return r.TotalMicros <= 1_000_000_000_000_000 && r.MaxMicros <= r.TotalMicros &&
		(r.TotalMicros/r.Calls < r.MaxMicros || (r.TotalMicros/r.Calls == r.MaxMicros && r.TotalMicros%r.Calls == 0))
}
