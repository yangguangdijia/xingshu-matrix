package observability

import (
	"time"

	"github.com/google/uuid"
)

type defenseObsPair struct {
	current, previous *DefenseCoverageObservation
}

func indexDefenseSummaries(asOf time.Time, rules map[uuid.UUID]DefenseCoverageRule, obs []DefenseCoverageObservation, reviews []DefenseCoverageReview) (map[uuid.UUID]defenseObsPair, map[uuid.UUID]DefenseCoverageReview, error) {
	byRule := make(map[uuid.UUID]defenseObsPair, len(rules))
	byObservation := make(map[uuid.UUID]DefenseCoverageObservation, len(obs))
	for _, o := range obs {
		rule, ok := rules[o.RuleID]
		if !ok {
			return nil, nil, ErrDefenseCoverageDenied
		}
		if o.ID == uuid.Nil || o.RuleVersion == uuid.Nil || byObservation[o.ID].ID != uuid.Nil || !validDefenseTime(o.ObservedAt) || o.ObservedAt.After(asOf) {
			return nil, nil, ErrDefenseCoverageInvalid
		}
		switch o.State {
		case "observed", "partial", "missing":
		default:
			return nil, nil, ErrDefenseCoverageInvalid
		}
		o.ObservedAt = o.ObservedAt.UTC()
		byObservation[o.ID] = o
		pair := byRule[o.RuleID]
		if o.RuleVersion == rule.Version {
			if pair.current != nil {
				return nil, nil, ErrDefenseCoverageInvalid
			}
			pair.current = &o
		} else {
			if pair.previous != nil {
				return nil, nil, ErrDefenseCoverageInvalid
			}
			pair.previous = &o
		}
		byRule[o.RuleID] = pair
	}
	seen := map[uuid.UUID]bool{}
	byReview := make(map[uuid.UUID]DefenseCoverageReview, len(reviews))
	for _, v := range reviews {
		o, ok := byObservation[v.ObservationID]
		if !ok || o.RuleID != v.RuleID || o.RuleVersion != v.RuleVersion {
			return nil, nil, ErrDefenseCoverageDenied
		}
		if v.ID == uuid.Nil || seen[v.ID] || byReview[v.ObservationID].ID != uuid.Nil || o.State != "observed" || !validDefenseTime(v.ReviewedAt) ||
			v.ReviewedAt.After(asOf) || v.ReviewedAt.Before(o.ObservedAt) || !validDefenseReview(v) {
			return nil, nil, ErrDefenseCoverageInvalid
		}
		seen[v.ID] = true
		v.ReviewedAt = v.ReviewedAt.UTC()
		byReview[v.ObservationID] = v
	}
	return byRule, byReview, nil
}

func validDefenseReview(v DefenseCoverageReview) bool {
	switch v.Disposition {
	case "false_positive":
		return v.Reason == "expected_activity" || v.Reason == "data_quality"
	case "confirmed":
		return v.Reason == "reviewed_confirmed"
	case "inconclusive":
		return v.Reason == "insufficient_context"
	default:
		return false
	}
}

func explainDefenseCoverage(asOf time.Time, rule DefenseCoverageRule, pair defenseObsPair, reviews map[uuid.UUID]DefenseCoverageReview) DefenseCoverageRow {
	row := DefenseCoverageRow{RuleID: rule.ID, RuleVersion: rule.Version, Enrollment: rule.Enrollment, MaxAge: rule.MaxAge, ReviewState: "absent"}
	switch {
	case rule.Enrollment == "not_covered":
		row.State, row.Reason = "not_covered", "not_enrolled_for_scope"
	case rule.Enrollment == "unknown":
		row.State, row.Reason = "missing", "enrollment_unknown"
	case pair.current == nil && pair.previous != nil:
		row.State, row.Reason = "missing", "current_rule_version_unobserved"
	case pair.current == nil:
		row.State, row.Reason = "missing", "no_observation_summary"
	case pair.current.State == "partial":
		row.State, row.Reason = "missing", "observation_partial"
	case pair.current.State == "missing":
		row.State, row.Reason = "missing", "source_reported_missing"
	case !asOf.Before(pair.current.ObservedAt.Add(rule.MaxAge)):
		row.State, row.Reason = "expired", "freshness_window_elapsed"
	default:
		row.State, row.Reason = "observed", "current_version_summary_within_window"
	}
	row.Observation = pair.current
	if row.Observation == nil {
		row.Observation = pair.previous
	}
	if pair.current != nil && pair.current.State == "observed" {
		age := asOf.Sub(pair.current.ObservedAt)
		if pair.current.ObservedAt.Add(age).Equal(asOf) {
			row.Age = &age
		}
		until := pair.current.ObservedAt.Add(rule.MaxAge)
		if validDefenseTime(until) {
			row.FreshUntil = &until
		}
	}
	for _, o := range []*DefenseCoverageObservation{pair.current, pair.previous} {
		if o == nil {
			continue
		}
		if review, ok := reviews[o.ID]; ok {
			row.Review = &review
			row.ReviewState = "historical"
			if o == pair.current && row.State == "observed" {
				row.ReviewState = "current"
			}
			break
		}
	}
	return row
}
