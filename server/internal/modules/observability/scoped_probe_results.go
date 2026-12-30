package observability

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

var (
	ErrProbeResultsDenied      = errors.New("offline probe results are not authorized")
	ErrProbeResultsInvalid     = errors.New("invalid offline probe observations")
	ErrProbeResultsConflict    = errors.New("offline probe snapshot conflicts with accepted history")
	ErrProbeResultsUnavailable = errors.New("offline probe state unavailable")
)

const (
	probeMaxMembers       = 32
	probeMaxRounds        = 128
	probeMaxFailureStreak = 24
	probeMaxLatency       = time.Hour
)

type ProbeResultScope struct {
	TenantID    uuid.UUID
	Environment string
	ClusterID   int64
	Namespace   string
}

type ProbeResultRequest struct {
	Scope        ProbeResultScope
	CheckID      uuid.UUID
	ProjectionID uuid.UUID
	AsOf         time.Time
}

type ProbeResultAccess struct {
	Request   ProbeResultRequest
	Operation string
}

type ProbeResultGrant struct {
	SubjectID     int64
	PolicyVersion uuid.UUID
	Synthetic     bool
}

// ProbeResultAuthorizer approves the exact check and local synthetic projection.
// PolicyVersion identifies the current subject-visible roster and rules and
// must change when visibility, check boundaries or these rules change.
type ProbeResultAuthorizer func(context.Context, *rbac.Principal, ProbeResultAccess) (ProbeResultGrant, error)

// ProbeResultLoader supplies pre-existing synthetic observations only. The
// roster is the entire authorized local roster; it is not a filtered global
// result with precomputed totals. No destination or transport is accepted.
type ProbeResultLoader func(context.Context, ProbeResultRequest, ProbeResultGrant) (ProbeResultSnapshot, error)

type ProbeResultSnapshot struct {
	Request       ProbeResultRequest
	PolicyVersion uuid.UUID
	Synthetic     bool
	Policy        ProbeResultPolicy
	Rounds        []ProbeResultRound
}

type ProbeResultPolicy struct {
	Members          []uuid.UUID
	M, N, K          int
	Interval, MaxAge time.Duration
}

type ProbeResultRound struct {
	At           time.Time
	Observations []ProbeObservation
}

type ProbeObservation struct {
	MemberID    uuid.UUID
	At          time.Time
	Outcome     string // success or failure; no raw error strings
	FailureCode string
	Latency     []ProbePhaseLatency
}

type ProbePhaseLatency struct {
	Phase    string // dns, connect, tls, first_byte, transfer
	Duration time.Duration
}

type ProbeMemberDetail struct {
	MemberID                     uuid.UUID
	State                        string // success, failure, missing, expired
	FailureCode                  string
	ObservedAt                   *time.Time
	Latency                      []ProbePhaseLatency
	FailureStreak, SuccessStreak int
}

type ProbeLatencySummary struct {
	Phase          string
	Count          int
	Min, Max, Mean time.Duration
}

type ProbeRoundResult struct {
	At                                                   time.Time
	State                                                string // down, degraded, healthy, unknown
	Success, Failure, Missing, Expired, SustainedFailure int
	Members                                              []ProbeMemberDetail
	Latency                                              []ProbeLatencySummary
	RecoveryReady                                        bool
}

func normalizeProbeRequest(req ProbeResultRequest) (ProbeResultRequest, error) {
	if req.Scope.TenantID == uuid.Nil || req.Scope.ClusterID <= 0 || strings.TrimSpace(req.Scope.Environment) == "" ||
		!validIntakeText(req.Scope.Environment, 128) || !rbac.ValidNamespace(req.Scope.Namespace) || req.CheckID == uuid.Nil || req.ProjectionID == uuid.Nil ||
		!validIntakeTimestamp(req.AsOf) || req.AsOf.Nanosecond()%1000 != 0 {
		return ProbeResultRequest{}, ErrProbeResultsInvalid
	}
	req.AsOf = req.AsOf.UTC()
	return req, nil
}

func validateProbePolicy(p ProbeResultPolicy) error {
	if len(p.Members) == 0 || len(p.Members) > probeMaxMembers || p.M < 1 || p.M > len(p.Members) || p.N < 1 || p.N > p.M || p.K < 1 || p.K > probeMaxFailureStreak ||
		p.Interval < 30*time.Second || p.Interval > time.Hour || p.Interval%time.Second != 0 || p.MaxAge < time.Second || p.MaxAge > p.Interval || p.MaxAge%time.Second != 0 {
		return ErrProbeResultsInvalid
	}
	seen := map[uuid.UUID]bool{}
	for _, id := range p.Members {
		if id == uuid.Nil || seen[id] {
			return ErrProbeResultsInvalid
		}
		seen[id] = true
	}
	return nil
}

func validateProbeObservation(o ProbeObservation) error {
	if !validIntakeTimestamp(o.At) || o.At.Nanosecond()%1000 != 0 || len(o.Latency) > 5 {
		return ErrProbeResultsInvalid
	}
	switch o.Outcome {
	case "success":
		if o.FailureCode != "" {
			return ErrProbeResultsInvalid
		}
	case "failure":
		switch o.FailureCode {
		case "timeout", "dns", "connect", "tls", "response", "other":
		default:
			return ErrProbeResultsInvalid
		}
	default:
		return ErrProbeResultsInvalid
	}
	seen := map[string]bool{}
	var total time.Duration
	for _, lat := range o.Latency {
		switch lat.Phase {
		case "dns", "connect", "tls", "first_byte", "transfer":
		default:
			return ErrProbeResultsInvalid
		}
		if seen[lat.Phase] || lat.Duration < 0 || lat.Duration > probeMaxLatency {
			return ErrProbeResultsInvalid
		}
		seen[lat.Phase] = true
		total += lat.Duration
	}
	if total > probeMaxLatency {
		return ErrProbeResultsInvalid
	}
	return nil
}

type probeLatencyTotals struct {
	count           int
	min, max, total time.Duration
}

// evaluateProbeRounds replays only supplied slots. A gap resets streaks; a
// missing or stale sample is never failure or success. All unique members
// share the same half-open slot, based on its declared end time.
func evaluateProbeRounds(req ProbeResultRequest, s ProbeResultSnapshot) ([]ProbeRoundResult, error) {
	p := s.Policy
	if err := validateProbePolicy(p); err != nil {
		return nil, err
	}
	if len(s.Rounds) == 0 || len(s.Rounds) > probeMaxRounds {
		return nil, ErrProbeResultsInvalid
	}
	members := slices.Clone(p.Members)
	slices.SortFunc(members, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	known := map[uuid.UUID]bool{}
	for _, id := range members {
		known[id] = true
	}
	streaks := map[uuid.UUID]int{}
	out := make([]ProbeRoundResult, 0, len(s.Rounds))
	for i, r := range s.Rounds {
		if !validIntakeTimestamp(r.At) || r.At.Nanosecond()%1000 != 0 || r.At.After(req.AsOf) || req.AsOf.Sub(r.At) > 31*24*time.Hour || len(r.Observations) > len(members) {
			return nil, ErrProbeResultsInvalid
		}
		at := r.At.UTC()
		if i > 0 {
			delta := at.Sub(s.Rounds[i-1].At)
			if delta < p.Interval || delta%p.Interval != 0 {
				return nil, ErrProbeResultsInvalid
			}
			if delta != p.Interval {
				clear(streaks)
			}
		}
		obs := make(map[uuid.UUID]ProbeObservation, len(r.Observations))
		for _, o := range r.Observations {
			if !known[o.MemberID] {
				return nil, ErrProbeResultsDenied
			}
			if _, ok := obs[o.MemberID]; ok {
				return nil, ErrProbeResultsInvalid
			}
			if err := validateProbeObservation(o); err != nil {
				return nil, err
			}
			if o.At.After(at) || o.At.Before(at.Add(-31*24*time.Hour)) {
				return nil, ErrProbeResultsInvalid
			}
			obs[o.MemberID] = o
		}
		rollup := ProbeRoundResult{At: at, Members: make([]ProbeMemberDetail, 0, len(members)), Latency: make([]ProbeLatencySummary, 0, 5)}
		var latency = map[string]probeLatencyTotals{}
		allRecovered := true
		for _, id := range members {
			d := ProbeMemberDetail{MemberID: id}
			o, ok := obs[id]
			switch {
			case !ok:
				d.State = "missing"
				rollup.Missing++
				delete(streaks, id)
			case at.Sub(o.At) > p.MaxAge || !o.At.After(at.Add(-p.Interval)):
				d.State = "expired"
				rollup.Expired++
				delete(streaks, id)
			default:
				when := o.At.UTC()
				d.ObservedAt = &when
				d.State = o.Outcome
				d.FailureCode = o.FailureCode
				d.Latency = slices.Clone(o.Latency)
				slices.SortFunc(d.Latency, func(a, b ProbePhaseLatency) int { return strings.Compare(a.Phase, b.Phase) })
				if o.Outcome == "failure" {
					rollup.Failure++
					streaks[id] = min(0, streaks[id]) - 1
					d.FailureStreak = -streaks[id]
					if d.FailureStreak >= p.K {
						rollup.SustainedFailure++
					}
				} else {
					rollup.Success++
					streaks[id] = max(0, streaks[id]) + 1
					d.SuccessStreak = streaks[id]
					for _, l := range d.Latency {
						a := latency[l.Phase]
						if a.count == 0 {
							a.min = l.Duration
						}
						a.count++
						a.min = min(a.min, l.Duration)
						a.max = max(a.max, l.Duration)
						a.total += l.Duration
						latency[l.Phase] = a
					}
				}
			}
			if d.SuccessStreak < 2 {
				allRecovered = false
			}
			rollup.Members = append(rollup.Members, d)
		}
		for _, phase := range []string{"dns", "connect", "tls", "first_byte", "transfer"} {
			if a, ok := latency[phase]; ok {
				rollup.Latency = append(rollup.Latency, ProbeLatencySummary{Phase: phase, Count: a.count, Min: a.min, Max: a.max, Mean: a.total / time.Duration(a.count)})
			}
		}
		switch {
		case rollup.Success+rollup.Failure < p.M:
			rollup.State = "unknown"
		case rollup.SustainedFailure >= p.N:
			rollup.State = "down"
		case rollup.Failure > 0:
			rollup.State = "degraded"
		default:
			rollup.State = "healthy"
		}
		rollup.RecoveryReady = allRecovered
		out = append(out, rollup)
	}
	return out, nil
}
