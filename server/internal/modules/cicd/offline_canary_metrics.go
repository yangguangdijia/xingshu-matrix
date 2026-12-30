package cicd

import (
	"cmp"
	"slices"
	"time"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/approval"
)

const maxCanaryObservedRequests = 1_000_000_000
const maxCanaryP95Micros = 3_600_000_000

type OfflineCanaryPolicy struct {
	MinRequests                              uint64
	Windows, FailureLimit, InconclusiveLimit int
	WindowDuration                           time.Duration
	MaxErrorBP, MaxErrorIncreaseBP           uint64
	MaxP95Micros, MaxP95IncreaseMicros       uint64
}

type OfflineCanarySide struct {
	Service          OfflineCanaryService
	Requests, Errors uint64
	P95Micros        *uint64 // nil means absent; not zero
}

type OfflineCanarySample struct {
	Scope                         OfflineCanaryScope
	RouteRevision, TargetRevision string
	Start, End                    time.Time
	Complete                      bool
	Stable, Canary                OfflineCanarySide
}

type OfflineCanaryFinding struct {
	WindowStart time.Time
	Verdict     string
	Reasons     []string
}

type OfflineCanaryDecision struct {
	PreviewOnly bool
	State       string // continue, pause, reject, manual_rollback_pending
	Reasons     []string
	Findings    []OfflineCanaryFinding
}

func validOfflineCanaryPolicy(p OfflineCanaryPolicy) bool {
	return p.MinRequests > 0 && p.MinRequests <= maxCanaryObservedRequests && p.Windows >= 1 && p.Windows <= 12 && p.FailureLimit >= 0 && p.FailureLimit < p.Windows && p.InconclusiveLimit >= 0 && p.InconclusiveLimit < p.Windows &&
		p.WindowDuration >= 15*time.Second && p.WindowDuration <= 5*time.Minute && p.MaxErrorBP <= 10000 && p.MaxErrorIncreaseBP <= 10000 && p.MaxP95Micros >= 1 && p.MaxP95Micros <= maxCanaryP95Micros && p.MaxP95IncreaseMicros <= maxCanaryP95Micros
}

// EvaluateOfflineCanary rechecks the Matrix gate first. A continue result
// describes a synthetic review only; it does not change traffic or create an
// authorization token. This evaluator has no execution or rollback callback.
func EvaluateOfflineCanary(ledger *approval.OfflineChangeLedger, a OfflineCanaryApproval, ticket approval.Ticket, d OfflineCanaryDeclaration, facts approval.OfflineChangeFacts, samples []OfflineCanarySample, at time.Time) OfflineCanaryDecision {
	out := OfflineCanaryDecision{PreviewOnly: true, State: "reject", Reasons: []string{}, Findings: []OfflineCanaryFinding{}}
	if ledger == nil || a.at.IsZero() || d != a.declaration || !canaryIntentMatches(d, a.intent, facts) || !ReviewOfflineCanaryDeclaration(facts.Applicant.Principal, d).Compatible {
		out.Reasons = append(out.Reasons, "declaration_or_scope_changed")
		return out
	}
	gate, err := ledger.RecheckApproval(a.registrationID, a.change, ticket, a.intent, facts, at)
	if err != nil {
		out.Reasons = append(out.Reasons, "current_gate_rejected")
		return out
	}
	if gate.AdvisoryWouldBlock {
		out.State = "pause"
		out.Reasons = append(out.Reasons, "current_gate_advisory")
		return out
	}
	p := a.policy
	if !validOfflineCanaryPolicy(p) || len(samples) > p.Windows {
		out.Reasons = append(out.Reasons, "invalid_sample_inputs")
		return out
	}
	if d.Canary.Weight == 0 {
		out.State = "pause"
		out.Reasons = append(out.Reasons, "canary_has_no_observed_weight")
		return out
	}
	ordered := slices.Clone(samples)
	slices.SortFunc(ordered, func(x, y OfflineCanarySample) int { return cmp.Or(x.Start.Compare(y.Start), x.End.Compare(y.End)) })
	// Validate the entire batch before emitting findings. A mismatched scope in
	// a later item must not yield a partial report for an invalid batch.
	for i, s := range ordered {
		if s.Scope != d.Scope || s.RouteRevision != d.RouteRevision || s.TargetRevision != d.TargetRevision || s.Stable.Service != d.Stable || s.Canary.Service != d.Canary ||
			s.Start.Before(a.at) || !s.End.After(s.Start) || s.End.Sub(s.Start) != p.WindowDuration || s.End.After(at) ||
			(i > 0 && s.Start.Before(ordered[i-1].End)) || !validOfflineCanarySide(s.Stable) || !validOfflineCanarySide(s.Canary) {
			out.Reasons = append(out.Reasons, "invalid_or_out_of_scope_samples")
			return out
		}
	}
	failed, inconclusive := 0, 0
	for _, s := range ordered {
		verdict := evaluateCanaryWindow(p, s)
		out.Findings = append(out.Findings, verdict)
		switch verdict.Verdict {
		case "fail":
			failed++
		case "inconclusive":
			inconclusive++
		}
	}
	switch {
	case failed > p.FailureLimit:
		out.State = "manual_rollback_pending"
		out.Reasons = append(out.Reasons, "failure_budget_exceeded")
	case inconclusive > p.InconclusiveLimit:
		out.State = "pause"
		out.Reasons = append(out.Reasons, "inconclusive_budget_exceeded")
	case len(ordered) != p.Windows || !contiguousCanaryWindows(ordered) || inconclusive > 0 || failed > 0:
		out.State = "pause"
		out.Reasons = append(out.Reasons, "observations_not_all_conclusive_and_passing")
	default:
		out.State = "continue"
		out.Reasons = append(out.Reasons, "all_required_observations_passed")
	}
	return out
}

func validOfflineCanarySide(s OfflineCanarySide) bool {
	return s.Requests <= maxCanaryObservedRequests && s.Errors <= s.Requests && (s.P95Micros == nil || (s.Requests > 0 && *s.P95Micros <= maxCanaryP95Micros))
}

func contiguousCanaryWindows(ss []OfflineCanarySample) bool {
	for i := 1; i < len(ss); i++ {
		if !ss[i].Start.Equal(ss[i-1].End) {
			return false
		}
	}
	return true
}

func evaluateCanaryWindow(p OfflineCanaryPolicy, s OfflineCanarySample) OfflineCanaryFinding {
	out := OfflineCanaryFinding{WindowStart: s.Start.UTC(), Verdict: "pass", Reasons: []string{}}
	if !s.Complete || s.Stable.Requests < p.MinRequests || s.Canary.Requests < p.MinRequests || s.Stable.P95Micros == nil || s.Canary.P95Micros == nil {
		out.Verdict = "inconclusive"
		out.Reasons = append(out.Reasons, "incomplete_metrics_or_insufficient_samples")
		return out
	}
	canaryBP := canaryErrorBP(s.Canary)
	stableBP := s.Stable.Errors * 10000 / s.Stable.Requests
	if canaryBP > p.MaxErrorBP || canaryBP > stableBP+p.MaxErrorIncreaseBP {
		out.Reasons = append(out.Reasons, "canary_error_budget_exceeded")
	}
	if *s.Canary.P95Micros > p.MaxP95Micros || *s.Canary.P95Micros > *s.Stable.P95Micros+p.MaxP95IncreaseMicros {
		out.Reasons = append(out.Reasons, "canary_latency_budget_exceeded")
	}
	if len(out.Reasons) > 0 {
		out.Verdict = "fail"
	}
	return out
}

func canaryErrorBP(s OfflineCanarySide) uint64 { return (s.Errors*10000 + s.Requests - 1) / s.Requests }
