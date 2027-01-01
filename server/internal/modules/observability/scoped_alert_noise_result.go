package observability

import (
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

// AlertNoiseTransition supplies an immutable reference to an observation in
// this local projection. Times describe actual state transitions, not receipt
// times. The same event ID may be replayed only with identical fields.
type AlertNoiseTransition struct {
	ID     uuid.UUID
	At     time.Time
	Status string
}

type AlertNoiseReason struct {
	Kind         string
	PolicyID     uuid.UUID
	SourceSeries uuid.UUID
}

type AlertNoiseFinding struct {
	SeriesID     uuid.UUID
	Status       string
	Reasons      []AlertNoiseReason
	Recovery     *AlertNoiseTransition
	HistoryKnown bool
	Transitions  int
	Flapping     bool
}

type AlertNoiseGroup struct {
	AlertName, Service string // Environment is fixed by AlertNoiseResult.Scope.
	Findings           []AlertNoiseFinding
}

type AlertNoiseTotals struct {
	VisibleSeries, FiringSeries, ResolvedSeries                                int
	SuppressedFiringSeries, MaintenanceSeries, SilencedSeries, InhibitedSeries int
	FlappingSeries, UnknownHistorySeries, RecoveredWithEvidence                int
}

type AlertNoiseResult struct {
	Scope                 AlertNoiseScope
	ProjectionID, Version uuid.UUID
	From, AsOf            time.Time
	Groups                []AlertNoiseGroup
	Totals                AlertNoiseTotals
}

func evaluateAlertNoise(req AlertNoiseRequest, s AlertNoiseSnapshot) (AlertNoiseResult, error) {
	threshold := s.FlapThreshold
	if threshold == 0 {
		threshold = 4
	}
	if threshold < 2 || threshold > maxPerAlertNoiseTransitions {
		return AlertNoiseResult{}, ErrAlertNoiseInvalid
	}
	windows, inhibitions, err := prepareNoiseRules(req.Scope, s)
	if err != nil {
		return AlertNoiseResult{}, err
	}
	series, err := prepareNoiseSeries(req.Scope, s.Alerts)
	if err != nil {
		return AlertNoiseResult{}, err
	}
	res := AlertNoiseResult{Scope: req.Scope, ProjectionID: req.ProjectionID, Version: s.Version, From: req.From, AsOf: req.AsOf, Groups: make([]AlertNoiseGroup, 0)}
	groupIndex := map[[2]string]int{}
	recordOwner := map[uuid.UUID]uuid.UUID{}
	// Pre-match guards by rule, not by every source/target pair. A muted source
	// is still firing; suppression does not alter or propagate source state.
	type eligibleSource struct {
		index         int
		matchesTarget bool
	}
	sources := make([][]eligibleSource, len(inhibitions))
	matchesSource := make([][]bool, len(inhibitions))
	for i, r := range inhibitions {
		matchesSource[i] = make([]bool, len(series))
		for j, a := range series {
			if a.data.Status == "firing" && matchAll(r.source, a.labels) {
				matchesSource[i][j] = true
				sources[i] = append(sources[i], eligibleSource{index: j, matchesTarget: matchAll(r.target, a.labels)})
			}
		}
	}
	for j, a := range series {
		f, err := noiseFinding(req, a.data, threshold, recordOwner)
		if err != nil {
			return AlertNoiseResult{}, err
		}
		t := &res.Totals
		t.VisibleSeries++
		if f.HistoryKnown {
			if f.Flapping {
				t.FlappingSeries++
			}
		} else {
			t.UnknownHistorySeries++
		}
		if f.Recovery != nil {
			t.RecoveredWithEvidence++
		}
		if f.Status == "resolved" {
			t.ResolvedSeries++
		} else {
			t.FiringSeries++
			var maintenance, silence, inhibited bool
			for _, r := range windows {
				if req.AsOf.Before(r.rule.Start) || !req.AsOf.Before(r.rule.End) || !matchAll(r.matchers, a.labels) {
					continue
				}
				f.Reasons = append(f.Reasons, AlertNoiseReason{Kind: r.rule.Kind, PolicyID: r.rule.ID})
				if r.rule.Kind == "maintenance" {
					maintenance = true
				} else {
					silence = true
				}
			}
			for i, r := range inhibitions {
				if !matchAll(r.target, a.labels) {
					continue
				}
				for _, candidate := range sources[i] {
					if candidate.index == j || (matchesSource[i][j] && candidate.matchesTarget) {
						continue
					}
					source := series[candidate.index]
					if !noiseEqualLabels(source.labels, a.labels, r.rule.EqualLabels) {
						continue
					}
					f.Reasons = append(f.Reasons, AlertNoiseReason{Kind: "inhibition", PolicyID: r.rule.ID, SourceSeries: source.data.ID})
					inhibited = true
					break
				}
			}
			if len(f.Reasons) > 0 {
				t.SuppressedFiringSeries++
			}
			if maintenance {
				t.MaintenanceSeries++
			}
			if silence {
				t.SilencedSeries++
			}
			if inhibited {
				t.InhibitedSeries++
			}
		}
		key := [2]string{a.data.AlertName, a.data.Service}
		i, ok := groupIndex[key]
		if !ok {
			i = len(res.Groups)
			groupIndex[key] = i
			res.Groups = append(res.Groups, AlertNoiseGroup{AlertName: key[0], Service: key[1]})
		}
		res.Groups[i].Findings = append(res.Groups[i].Findings, f)
	}
	slices.SortFunc(res.Groups, func(a, b AlertNoiseGroup) int {
		if c := strings.Compare(a.AlertName, b.AlertName); c != 0 {
			return c
		}
		return strings.Compare(a.Service, b.Service)
	})
	return res, nil
}

func noiseFinding(req AlertNoiseRequest, a AlertNoiseSeries, threshold int, owners map[uuid.UUID]uuid.UUID) (AlertNoiseFinding, error) {
	f := AlertNoiseFinding{SeriesID: a.ID, Status: a.Status, HistoryKnown: a.CompleteHistory, Reasons: make([]AlertNoiseReason, 0)}
	if (a.CompleteHistory && !noiseStatus(a.InitialStatus)) || (a.InitialStatus != "" && !noiseStatus(a.InitialStatus)) {
		return AlertNoiseFinding{}, ErrAlertNoiseInvalid
	}
	seen := make(map[uuid.UUID]AlertNoiseTransition, len(a.Transitions))
	rows := make([]AlertNoiseTransition, 0, len(a.Transitions))
	for _, x := range a.Transitions {
		if x.ID == uuid.Nil || !noiseStatus(x.Status) || !validIntakeTimestamp(x.At) || x.At.Before(req.From) || x.At.After(req.AsOf) {
			return AlertNoiseFinding{}, ErrAlertNoiseInvalid
		}
		x.At = x.At.UTC()
		if owner, ok := owners[x.ID]; ok && owner != a.ID {
			return AlertNoiseFinding{}, ErrAlertNoiseInvalid
		}
		owners[x.ID] = a.ID
		if old, ok := seen[x.ID]; ok {
			if old.Status != x.Status || !old.At.Equal(x.At) {
				return AlertNoiseFinding{}, ErrAlertNoiseInvalid
			}
			continue
		}
		seen[x.ID] = x
		rows = append(rows, x)
	}
	slices.SortFunc(rows, func(a, b AlertNoiseTransition) int {
		if c := a.At.Compare(b.At); c != 0 {
			return c
		}
		return strings.Compare(a.ID.String(), b.ID.String())
	})
	var prior *AlertNoiseTransition
	var recovery *AlertNoiseTransition
	current := a.InitialStatus
	for i := range rows {
		x := &rows[i]
		if prior != nil && prior.At.Equal(x.At) && prior.Status != x.Status {
			return AlertNoiseFinding{}, ErrAlertNoiseInvalid
		}
		if current != "" && current != x.Status {
			f.Transitions++
			if x.Status == "resolved" {
				recovery = x
			}
		}
		current, prior = x.Status, x
	}
	if a.CompleteHistory && current != a.Status {
		return AlertNoiseFinding{}, ErrAlertNoiseInvalid
	}
	if a.Status == "resolved" && current == "resolved" {
		f.Recovery = recovery
	}
	f.Flapping = f.HistoryKnown && f.Transitions >= threshold
	return f, nil
}
