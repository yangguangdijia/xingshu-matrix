package sqlchangepreview

import (
	"bytes"
	"cmp"
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
)

const maxSlowQueryTop = 50

type SlowQueryLatency struct {
	TotalMicros, MaxMicros uint64
	AverageMicros          float64
}

type SlowQueryPoint struct {
	Start         time.Time
	Coverage      string
	ObservedCalls *uint64
	Latency       *SlowQueryLatency
}

type SlowQueryFrequency struct {
	Fingerprint                         uuid.UUID
	ObservedCalls                       uint64
	FirstObservedHour, LastObservedHour time.Time
	Latency                             *SlowQueryLatency
}

type SlowQueryRanking struct {
	CompleteHours, SampledHours, MissingHours int
	Items                                     []SlowQueryFrequency
}

type SlowQueryDiagnosis struct {
	Points []SlowQueryPoint
	Notes  []string
}

// TopByObservedCalls ranks only the observed counts in one authorized scope;
// sampled counts are not extrapolated. Ties use the opaque fingerprint.
func (s SlowQuerySnapshot) TopByObservedCalls(ctx context.Context, access SlowQueryAccess, limit int) (SlowQueryRanking, error) {
	if limit < 1 || limit > maxSlowQueryTop {
		return SlowQueryRanking{}, ErrSlowQueryUnavailable
	}
	hours, err := s.Coverage(ctx, access)
	if err != nil {
		return SlowQueryRanking{}, err
	}
	var out SlowQueryRanking
	for _, h := range hours {
		switch h.State {
		case SlowQueryComplete:
			out.CompleteHours++
		case SlowQuerySampled:
			out.SampledHours++
		case SlowQueryMissing:
			out.MissingHours++
		}
	}
	type accumulator struct {
		SlowQueryFrequency
		allLatency bool
		total, max uint64
	}
	byFingerprint := make(map[uuid.UUID]accumulator)
	for _, row := range s.rows {
		a, exists := byFingerprint[row.Fingerprint]
		if !exists {
			a.Fingerprint, a.FirstObservedHour, a.LastObservedHour, a.allLatency = row.Fingerprint, row.Start, row.Start, true
		}
		if row.Start.Before(a.FirstObservedHour) {
			a.FirstObservedHour = row.Start
		}
		if row.Start.After(a.LastObservedHour) {
			a.LastObservedHour = row.Start
		}
		// At most 4096 rows of at most 10^15 microseconds each.
		a.ObservedCalls += row.Calls
		a.total += row.TotalMicros
		a.max = max(a.max, row.MaxMicros)
		a.allLatency = a.allLatency && row.LatencyMeasured
		byFingerprint[row.Fingerprint] = a
	}
	items := make([]SlowQueryFrequency, 0, len(byFingerprint))
	for _, a := range byFingerprint {
		if a.allLatency {
			a.Latency = offlineSlowQueryLatency(a.ObservedCalls, a.total, a.max)
		}
		items = append(items, a.SlowQueryFrequency)
	}
	slices.SortFunc(items, func(a, b SlowQueryFrequency) int {
		if n := cmp.Compare(b.ObservedCalls, a.ObservedCalls); n != 0 {
			return n
		}
		return bytes.Compare(a.Fingerprint[:], b.Fingerprint[:])
	})
	if !mayReadSlowQueries(ctx, access, s.scope) {
		return SlowQueryRanking{}, ErrSlowQueryUnavailable
	}
	out.Items = slices.Clip(items[:min(limit, len(items))])
	return out, nil
}

// Diagnose returns the given summary series and fixed read-only guidance. It
// never runs EXPLAIN or infers a query plan from latency alone.
func (s SlowQuerySnapshot) Diagnose(ctx context.Context, access SlowQueryAccess, fingerprint uuid.UUID) (SlowQueryDiagnosis, error) {
	if fingerprint == uuid.Nil {
		return SlowQueryDiagnosis{}, ErrSlowQueryUnavailable
	}
	hours, err := s.Coverage(ctx, access)
	if err != nil {
		return SlowQueryDiagnosis{}, err
	}
	out := SlowQueryDiagnosis{Points: make([]SlowQueryPoint, 0, len(hours))}
	var missing, sampled, latencyMissing, observed bool
	for _, h := range hours {
		point := SlowQueryPoint{Start: h.Start, Coverage: h.State}
		missing = missing || h.State == SlowQueryMissing
		sampled = sampled || h.State == SlowQuerySampled
		if row, ok := s.rows[slowQueryKey{h.Start, fingerprint}]; ok {
			point.ObservedCalls = &row.Calls
			observed = true
			if row.LatencyMeasured {
				point.Latency = offlineSlowQueryLatency(row.Calls, row.TotalMicros, row.MaxMicros)
			} else {
				latencyMissing = true
			}
		} else if h.State == SlowQueryComplete {
			zero := uint64(0)
			point.ObservedCalls = &zero
		}
		out.Points = append(out.Points, point)
	}
	if missing || sampled {
		out.Notes = append(out.Notes, "compare_complete_coverage_before_interpreting_changes")
	}
	if latencyMissing {
		out.Notes = append(out.Notes, "latency_unavailable_for_some_observed_hours")
	}
	if observed {
		out.Notes = append(out.Notes, "compare_call_frequency_and_observed_latency_separately", "ask_database_owner_to_review_sanitized_plan_evidence")
	} else {
		out.Notes = append(out.Notes, "no_positive_observation_for_this_fingerprint")
	}
	if !mayReadSlowQueries(ctx, access, s.scope) {
		return SlowQueryDiagnosis{}, ErrSlowQueryUnavailable
	}
	return out, nil
}

func offlineSlowQueryLatency(calls, total, max uint64) *SlowQueryLatency {
	return &SlowQueryLatency{TotalMicros: total, MaxMicros: max, AverageMicros: float64(total) / float64(calls)}
}
