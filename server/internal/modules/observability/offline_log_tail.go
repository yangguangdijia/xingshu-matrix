package observability

import (
	"errors"
	"slices"
	"time"
)

const (
	maxOfflineTailDuration      = 10 * time.Minute
	maxOfflineTailRows          = 1000
	maxOfflineTailRowsPerSecond = 20
)

// OfflineLogTail is a finite simulation, not a backend capability or a stream.
type OfflineLogTail struct {
	Engine, Mode string
	From, Until  time.Time
	Events       []OfflineLogTailEvent
	Truncated    bool
}

type OfflineLogTailEvent struct {
	Offset time.Duration
	Row    LogRow
}

// ProjectTail narrows the plan's time window and simulates chronological
// delivery with a fixed quota per second relative to the requested start.
// It never sleeps, polls, opens a stream, or returns a resume token.
func (p OfflineLogPlan) ProjectTail(from, until time.Time, fixtures []OfflineLogFixture) (OfflineLogTail, error) {
	switch p.backend {
	case "loki", "victorialogs":
	default:
		return OfflineLogTail{}, ErrOfflineLogUnsupported
	}
	if from.Before(p.from) || until.After(p.to) || !from.Before(until) || until.Sub(from) > maxOfflineTailDuration {
		return OfflineLogTail{}, errors.New("invalid synthetic tail window")
	}
	p.from, p.to = from.UTC(), until.UTC()
	visible, err := p.visibleIndices(fixtures)
	if err != nil {
		return OfflineLogTail{}, err
	}
	slices.SortStableFunc(visible, func(i, j int) int {
		return fixtures[i].Timestamp.Compare(fixtures[j].Timestamp)
	})
	limit := min(p.limit, maxOfflineTailRows)
	out := OfflineLogTail{Engine: p.backend, Mode: "simulated", From: p.from, Until: p.to,
		Events: make([]OfflineLogTailEvent, 0, min(len(visible), limit))}
	bucket, inBucket := time.Duration(-1), 0
	for _, i := range visible {
		if len(out.Events) == limit {
			out.Truncated = true
			break
		}
		fixture := fixtures[i]
		offset := fixture.Timestamp.Sub(p.from)
		if second := offset.Truncate(time.Second); second != bucket {
			bucket, inBucket = second, 0
		}
		if inBucket == maxOfflineTailRowsPerSecond {
			out.Truncated = true
			continue
		}
		row, err := fixture.logRow()
		if err != nil {
			return OfflineLogTail{}, err
		}
		inBucket++
		out.Events = append(out.Events, OfflineLogTailEvent{Offset: offset, Row: row})
	}
	return out, nil
}
