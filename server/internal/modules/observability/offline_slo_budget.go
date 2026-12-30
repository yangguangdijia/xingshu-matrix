package observability

import "time"

const (
	OfflineSLOFreezeReview   = "freeze_review"
	OfflineSLOFreezeWatch    = "watch"
	OfflineSLOFreezeNoSignal = "no_freeze_signal"
	OfflineSLOFreezeUnknown  = "unknown"
)

type OfflineSLOBudgetPeriod struct {
	Kind        string // rolling, calendar_month, or calendar_quarter
	RollingDays int
	Location    *time.Location
}

// OfflineSLOCalendarAllowance is trusted synthetic input for the full period,
// not an estimate inferred from elapsed requests or a partial traffic sample.
type OfflineSLOCalendarAllowance struct {
	Scope          OfflineSLOScope
	Template       OfflineSLITemplate
	Start, End     time.Time
	ExpectedEvents uint64
}

type OfflineSLOFreezeView struct {
	Scope                        OfflineSLOScope
	PeriodStart, PeriodEnd, AsOf time.Time
	State, Reason                string
	RemainingPercent             *float64
}

// FreezeView exposes the budget signal only. It never writes a freeze or
// authorizes a release, including when the budget is known and unspent.
func (e OfflineSLOEvaluation) FreezeView(period OfflineSLOBudgetPeriod, allowance *OfflineSLOCalendarAllowance) (OfflineSLOFreezeView, error) {
	if e.asOf.IsZero() {
		return OfflineSLOFreezeView{}, errOfflineSLO
	}
	start, end, ok := offlineSLOBudgetBounds(e.asOf, period)
	if !ok || (period.Kind == "rolling" && allowance != nil) {
		return OfflineSLOFreezeView{}, errOfflineSLO
	}
	view := OfflineSLOFreezeView{Scope: e.definition.Scope, PeriodStart: start, PeriodEnd: end, AsOf: e.asOf,
		State: OfflineSLOFreezeUnknown}
	w, counts := e.window(start)
	if w.State != "known" {
		view.Reason = w.State
		return view, nil
	}
	entitledEvents := counts.total
	if period.Kind != "rolling" {
		if allowance == nil || allowance.Scope != e.definition.Scope || allowance.Template != e.definition.Template ||
			!allowance.Start.Equal(start) || !allowance.End.Equal(end) || allowance.ExpectedEvents < counts.total ||
			allowance.ExpectedEvents > uint64(end.Sub(start)/offlineSLIStep)*maxOfflineSLIBucketTotal {
			view.Reason = "calendar_allowance_unavailable"
			return view, nil
		}
		entitledEvents = allowance.ExpectedEvents
	}
	unitsAllowed := entitledEvents * uint64(offlineSLOObjectiveScale-e.definition.ObjectivePPM)
	unitsUsed := (counts.total - counts.good) * offlineSLOObjectiveScale
	remaining := (1 - float64(unitsUsed)/float64(unitsAllowed)) * 100
	view.RemainingPercent = &remaining
	switch {
	case unitsUsed > unitsAllowed:
		view.State, view.Reason = OfflineSLOFreezeReview, "budget_overspent"
	// The 93-day bound and per-bucket count cap keep these products in uint64.
	case unitsUsed*4 > unitsAllowed*3:
		view.State, view.Reason = OfflineSLOFreezeWatch, "budget_below_quarter"
	default:
		view.State, view.Reason = OfflineSLOFreezeNoSignal, "budget_at_or_above_watch_threshold"
	}
	return view, nil
}

func offlineSLOBudgetBounds(at time.Time, p OfflineSLOBudgetPeriod) (time.Time, time.Time, bool) {
	if p.Kind == "rolling" {
		if p.Location != nil || p.RollingDays < 1 || p.RollingDays > 93 {
			return time.Time{}, time.Time{}, false
		}
		return at.Add(-time.Duration(p.RollingDays) * 24 * time.Hour), at, true
	}
	if p.Location == nil || p.RollingDays != 0 {
		return time.Time{}, time.Time{}, false
	}
	local := at.In(p.Location)
	month, step := local.Month(), 1
	switch p.Kind {
	case "calendar_month":
	case "calendar_quarter":
		month = ((month-1)/3)*3 + 1
		step = 3
	default:
		return time.Time{}, time.Time{}, false
	}
	start := time.Date(local.Year(), month, 1, 0, 0, 0, 0, p.Location)
	end := time.Date(local.Year(), month+time.Month(step), 1, 0, 0, 0, 0, p.Location)
	if start.Day() != 1 || end.Day() != 1 || start.Hour() != 0 || end.Hour() != 0 || start.Minute() != 0 || end.Minute() != 0 ||
		!offlineSLIBoundary(start) || !offlineSLIBoundary(end) || at.Before(start) || !at.Before(end) ||
		end.Sub(start) > 93*24*time.Hour {
		return time.Time{}, time.Time{}, false
	}
	return start, end, true
}
