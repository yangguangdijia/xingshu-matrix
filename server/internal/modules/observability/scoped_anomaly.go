package observability

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
)

var (
	ErrAnomalyDenied      = errors.New("offline anomaly analysis is not authorized")
	ErrAnomalyInvalid     = errors.New("invalid offline anomaly projection")
	ErrAnomalyConflict    = errors.New("offline anomaly feedback conflicts")
	ErrAnomalyUnavailable = errors.New("offline anomaly feedback store unavailable")
)

const (
	anomalyRuleVersion = "synthetic-statistics/v1"
	anomalyMaxSeries   = 64
	anomalyMaxSamples  = 1024
	anomalyMaxTotal    = 16384
	anomalyMaxAbs      = 1e12
	anomalyMaxHorizon  = 30 * 24 * time.Hour
)

type AnomalyRequest struct {
	Scope        AlertNoiseScope
	ProjectionID uuid.UUID
	From, AsOf   time.Time
}

type AnomalyAccess struct {
	Request       AnomalyRequest
	Operation     string
	SeriesID      uuid.UUID
	DetectionKind string
}

type AnomalyGrant struct {
	SubjectID           int64
	Version             uuid.UUID
	Synthetic, Ordinary bool
}

// AnomalyAuthorizer must bind the exact scope, window and immutable projection
// to the current caller. A new grant version is required for changes in
// projection access, feedback rights, or rules governing visible data.
type AnomalyAuthorizer func(context.Context, *rbac.Principal, AnomalyAccess) (AnomalyGrant, error)

// AnomalyLoader returns an already authorized, immutable local projection. A
// new content snapshot must have a new ProjectionID or version. It never runs
// live queries. Series IDs are stable references within this projection only.
type AnomalyLoader func(context.Context, AnomalyRequest, AnomalyGrant) (AnomalySnapshot, error)

type AnomalySnapshot struct {
	Request             AnomalyRequest
	Version             uuid.UUID
	Synthetic, Ordinary bool
	Series              []AnomalySeries
}

type AnomalySeries struct {
	ID                    uuid.UUID
	Scope                 AlertNoiseScope
	Metric, Service, Unit string
	Step                  time.Duration
	Samples               []AnomalySample
	NoiseFloor            float64  // positive absolute tolerance in Unit
	Period                int      // configured samples per cycle, zero disables seasonal check
	Capacity              *float64 // explicit ceiling; nil disables exhaustion check
	ForecastHorizon       time.Duration
}

type AnomalySample struct {
	At    time.Time
	Value float64
}

type AnomalyDetection struct {
	SeriesID                      uuid.UUID
	Kind, Direction               string
	At                            time.Time
	Observed, Baseline, Threshold float64
	Evidence                      []AnomalySample
	ExhaustionAt                  *time.Time
}

type AnomalyCheck struct {
	SeriesID    uuid.UUID
	Kind, State string // detected, normal, insufficient, not_configured
}

func boundedAnomalyNumber(n float64) bool {
	return !math.IsNaN(n) && !math.IsInf(n, 0) && math.Abs(n) <= anomalyMaxAbs
}

func validateAnomalySeries(r AnomalyRequest, s AnomalySeries) error {
	if s.Scope != r.Scope {
		return ErrAnomalyDenied
	}
	if s.ID == uuid.Nil || strings.TrimSpace(s.Metric) == "" || strings.TrimSpace(s.Unit) == "" || !validIntakeText(s.Metric, 128) ||
		!validIntakeText(s.Service, 128) || !validIntakeText(s.Unit, 64) || s.Step < time.Second || s.Step > 24*time.Hour ||
		s.Step%time.Second != 0 || len(s.Samples) > anomalyMaxSamples || !boundedAnomalyNumber(s.NoiseFloor) || s.NoiseFloor <= 0 ||
		(s.Period != 0 && (s.Period < 2 || s.Period > 256)) || (s.Capacity == nil && s.ForecastHorizon != 0) {
		return ErrAnomalyInvalid
	}
	if s.Capacity != nil && (!boundedAnomalyNumber(*s.Capacity) || *s.Capacity <= 0 || s.ForecastHorizon < time.Second || s.ForecastHorizon > anomalyMaxHorizon) {
		return ErrAnomalyInvalid
	}
	for i, x := range s.Samples {
		if !validIntakeTimestamp(x.At) || x.At.Before(r.From) || x.At.After(r.AsOf) || !boundedAnomalyNumber(x.Value) {
			return ErrAnomalyInvalid
		}
		if i > 0 && !x.At.Equal(s.Samples[i-1].At.Add(s.Step)) {
			return ErrAnomalyInvalid
		}
	}
	return nil
}

func analyzeAnomalySeries(r AnomalyRequest, s AnomalySeries) ([]AnomalyDetection, []AnomalyCheck) {
	var detections []AnomalyDetection
	checks := make([]AnomalyCheck, 0, 4)
	add := func(kind, state string, d *AnomalyDetection) {
		if d != nil {
			state = "detected"
			detections = append(detections, *d)
		}
		checks = append(checks, AnomalyCheck{SeriesID: s.ID, Kind: kind, State: state})
	}
	n := len(s.Samples)
	fresh := n > 0 && r.AsOf.Sub(s.Samples[n-1].At) < s.Step
	if s.Period == 0 {
		add("seasonal", "not_configured", nil)
	} else if !fresh || n < 1+3*s.Period {
		add("seasonal", "insufficient", nil)
	} else {
		phase := []AnomalySample{s.Samples[n-1-3*s.Period], s.Samples[n-1-2*s.Period], s.Samples[n-1-s.Period]}
		last := s.Samples[n-1]
		add("seasonal", "normal", pointAnomaly(s, "seasonal", last, phase, 5))
	}
	if !fresh || n < 12 {
		add("change_point", "insufficient", nil)
	} else {
		left, right := s.Samples[n-12:n-4], s.Samples[n-4:]
		baseline, mad := anomalyMedianMAD(left)
		observed, _ := anomalyMedianMAD(right)
		threshold := math.Max(s.NoiseFloor, 4*1.4826*mad)
		coherent := 0
		for _, x := range right {
			if (observed > baseline && x.Value-baseline > threshold) || (observed < baseline && baseline-x.Value > threshold) {
				coherent++
			}
		}
		var d *AnomalyDetection
		if coherent >= 3 && math.Abs(observed-baseline) > threshold {
			d = anomalyDetection(s, "change_point", s.Samples[n-1].At, observed, baseline, threshold, s.Samples[n-12:])
		}
		add("change_point", "normal", d)
	}
	if !fresh || n < 9 {
		add("outlier", "insufficient", nil)
	} else {
		add("outlier", "normal", pointAnomaly(s, "outlier", s.Samples[n-1], s.Samples[n-9:n-1], 6))
	}
	if s.Capacity == nil {
		add("exhaustion", "not_configured", nil)
	} else if !fresh || n < 6 {
		add("exhaustion", "insufficient", nil)
	} else {
		lookback := min(n, 12)
		add("exhaustion", "normal", exhaustionAnomaly(s, s.Samples[n-lookback:]))
	}
	return detections, checks
}

func anomalyDetection(s AnomalySeries, kind string, at time.Time, observed, base, threshold float64, points []AnomalySample) *AnomalyDetection {
	dir := "increase"
	if observed < base {
		dir = "decrease"
	}
	evidence := slices.Clone(points)
	for i := range evidence {
		evidence[i].At = evidence[i].At.UTC()
	}
	return &AnomalyDetection{SeriesID: s.ID, Kind: kind, Direction: dir, At: at.UTC(), Observed: observed, Baseline: base, Threshold: threshold, Evidence: evidence}
}

func anomalyMedian(values []float64) float64 {
	slices.Sort(values)
	n := len(values)
	if n%2 == 1 {
		return values[n/2]
	}
	return (values[n/2-1] + values[n/2]) / 2
}

func anomalyMedianMAD(points []AnomalySample) (float64, float64) {
	values := make([]float64, len(points))
	for i, p := range points {
		values[i] = p.Value
	}
	m := anomalyMedian(values)
	for i := range values {
		values[i] = math.Abs(values[i] - m)
	}
	return m, anomalyMedian(values)
}

func pointAnomaly(s AnomalySeries, kind string, last AnomalySample, baseline []AnomalySample, multiplier float64) *AnomalyDetection {
	center, mad := anomalyMedianMAD(baseline)
	threshold := math.Max(s.NoiseFloor, multiplier*1.4826*mad)
	if math.Abs(last.Value-center) <= threshold {
		return nil
	}
	return anomalyDetection(s, kind, last.At, last.Value, center, threshold, append(slices.Clone(baseline), last))
}

func exhaustionAnomaly(s AnomalySeries, points []AnomalySample) *AnomalyDetection {
	last := points[len(points)-1]
	cap := *s.Capacity
	if last.Value >= cap {
		d := anomalyDetection(s, "exhaustion", last.At, last.Value, cap, 0, points)
		d.Direction = "increase"
		at := last.At.UTC()
		d.ExhaustionAt = &at
		return d
	}
	// Fit an ordinary least-squares line to relative sample indices. Project
	// from the fitted final value only for a positive, sufficiently linear trend.
	n := float64(len(points))
	meanX := (n - 1) / 2
	meanY := 0.0
	for _, p := range points {
		meanY += p.Value / n
	}
	var xx, xy, yy float64
	for i, p := range points {
		x, y := float64(i)-meanX, p.Value-meanY
		xx += x * x
		xy += x * y
		yy += y * y
	}
	if yy == 0 || xy <= 0 || xy*xy/(xx*yy) < 0.8 {
		return nil
	}
	slope := xy / xx
	fitted := meanY + slope*meanX
	seconds := math.Ceil((cap - fitted) / slope * s.Step.Seconds())
	if math.IsNaN(seconds) || seconds <= 0 || seconds > s.ForecastHorizon.Seconds() {
		return nil
	}
	projected := last.At.UTC().Add(time.Duration(seconds) * time.Second)
	if !validIntakeTimestamp(projected) {
		return nil
	}
	d := anomalyDetection(s, "exhaustion", last.At, last.Value, cap, 0, points)
	d.Direction = "increase"
	d.ExhaustionAt = &projected
	return d
}
