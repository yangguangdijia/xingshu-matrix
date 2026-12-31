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
	ErrDefenseCoverageDenied  = errors.New("offline defense coverage is not authorized")
	ErrDefenseCoverageInvalid = errors.New("invalid synthetic defense coverage projection")
)

const maxDefenseCoverageRules = 128
const maxDefenseCoverageReviews = 256
const maxDefenseCoverageFreshness = 30 * 24 * time.Hour

type DefenseCoverageRequest struct {
	ClusterID    int64
	Namespace    string
	ProjectionID uuid.UUID
	AsOf         time.Time
}

type DefenseCoverageGrant struct {
	TenantID, Version uuid.UUID
	SubjectID         int64
	Environment       string
	Synthetic         bool
}

// DefenseCoverageAuthorizer must approve exactly the caller-visible policy,
// roster, summary and review projection. Version must change if any such
// access changes; hidden data must not determine local policy or counts.
type DefenseCoverageAuthorizer func(context.Context, *rbac.Principal, DefenseCoverageRequest) (DefenseCoverageGrant, error)

// DefenseCoverageLoader supplies pre-approved synthetic summaries only. It
// does not accept samples, telemetry, detector configurations or actions.
type DefenseCoverageLoader func(context.Context, DefenseCoverageRequest, DefenseCoverageGrant) (DefenseCoverageSnapshot, error)

type DefenseCoverageSnapshot struct {
	Request           DefenseCoverageRequest
	TenantID, Version uuid.UUID
	Synthetic         bool
	Rules             []DefenseCoverageRule
	Observations      []DefenseCoverageObservation
	Reviews           []DefenseCoverageReview
}

type DefenseCoverageRule struct {
	ID, Version uuid.UUID
	Enrollment  string // covered, not_covered, or unknown, supplied by policy
	MaxAge      time.Duration
}

type DefenseCoverageObservation struct {
	ID, RuleID, RuleVersion uuid.UUID
	ObservedAt              time.Time
	State                   string // observed, partial, or missing; not a detection predicate
}

type DefenseCoverageReview struct {
	ID, RuleID, RuleVersion, ObservationID uuid.UUID
	ReviewedAt                             time.Time
	Disposition                            string // false_positive, confirmed, or inconclusive
	Reason                                 string // fixed explanation code, not analyst notes
}

type DefenseCoverageRow struct {
	RuleID, RuleVersion       uuid.UUID
	Enrollment, State, Reason string
	MaxAge                    time.Duration
	Observation               *DefenseCoverageObservation
	Age                       *time.Duration
	FreshUntil                *time.Time
	Review                    *DefenseCoverageReview
	ReviewState               string // absent, current, or historical
}

type DefenseCoverageTotals struct {
	VisibleRules, NotCovered, Missing, Expired, Observed int
	CurrentFalsePositives, HistoricalFalsePositives      int
}

type DefenseCoverageResult struct {
	Request DefenseCoverageRequest
	Version uuid.UUID
	Rows    []DefenseCoverageRow
	Totals  DefenseCoverageTotals
}

type OfflineDefenseCoverage struct {
	authorize DefenseCoverageAuthorizer
	load      DefenseCoverageLoader
}

func NewOfflineDefenseCoverage(authorize DefenseCoverageAuthorizer, load DefenseCoverageLoader) (*OfflineDefenseCoverage, error) {
	if authorize == nil || load == nil {
		return nil, ErrDefenseCoverageDenied
	}
	return &OfflineDefenseCoverage{authorize: authorize, load: load}, nil
}

func validDefenseTime(t time.Time) bool { return t.UTC().Year() >= 1971 && t.UTC().Year() <= 9999 }

// Evaluate is a read-only presentation of one synthetic projection. Observed
// asserts freshness, not effectiveness, and never permits an operation.
func (s *OfflineDefenseCoverage) Evaluate(ctx context.Context, r DefenseCoverageRequest) (DefenseCoverageResult, error) {
	p := rbac.FromContext(ctx)
	if s == nil || s.authorize == nil || s.load == nil || p == nil || p.UserID <= 0 || ctx.Err() != nil || !p.Can(PermAlertRead) ||
		!p.CanCluster(r.ClusterID) || !p.CanNamespace(r.ClusterID, r.Namespace) {
		return DefenseCoverageResult{}, ErrDefenseCoverageDenied
	}
	if r.ClusterID <= 0 || !rbac.ValidNamespace(r.Namespace) || r.ProjectionID == uuid.Nil || !validDefenseTime(r.AsOf) {
		return DefenseCoverageResult{}, ErrDefenseCoverageInvalid
	}
	r.AsOf = r.AsOf.UTC()
	g, err := s.authorize(ctx, p, r)
	if err != nil || ctx.Err() != nil || g.SubjectID != p.UserID || g.TenantID == uuid.Nil || g.Version == uuid.Nil || !g.Synthetic ||
		strings.TrimSpace(g.Environment) == "" || !p.CanEnv(g.Environment) {
		return DefenseCoverageResult{}, ErrDefenseCoverageDenied
	}
	x, err := s.load(ctx, r, g)
	if err != nil || ctx.Err() != nil || !x.Synthetic || x.TenantID != g.TenantID || x.Version != g.Version || x.Request.ClusterID != r.ClusterID ||
		x.Request.Namespace != r.Namespace || x.Request.ProjectionID != r.ProjectionID || !x.Request.AsOf.Equal(r.AsOf) {
		return DefenseCoverageResult{}, ErrDefenseCoverageDenied
	}
	result, err := evaluateDefenseCoverage(r, x)
	if err != nil {
		return DefenseCoverageResult{}, err
	}
	if current, err := s.authorize(ctx, p, r); err != nil || ctx.Err() != nil || current != g {
		return DefenseCoverageResult{}, ErrDefenseCoverageDenied
	}
	return result, nil
}

func evaluateDefenseCoverage(r DefenseCoverageRequest, x DefenseCoverageSnapshot) (DefenseCoverageResult, error) {
	if len(x.Rules) > maxDefenseCoverageRules || len(x.Observations) > 2*maxDefenseCoverageRules || len(x.Reviews) > maxDefenseCoverageReviews {
		return DefenseCoverageResult{}, ErrDefenseCoverageInvalid
	}
	rules := make(map[uuid.UUID]DefenseCoverageRule, len(x.Rules))
	for _, v := range x.Rules {
		if v.ID == uuid.Nil || v.Version == uuid.Nil || rules[v.ID].ID != uuid.Nil || v.MaxAge < time.Second || v.MaxAge > maxDefenseCoverageFreshness {
			return DefenseCoverageResult{}, ErrDefenseCoverageInvalid
		}
		switch v.Enrollment {
		case "covered", "not_covered", "unknown":
		default:
			return DefenseCoverageResult{}, ErrDefenseCoverageInvalid
		}
		rules[v.ID] = v
	}
	obs, reviews, err := indexDefenseSummaries(r.AsOf, rules, x.Observations, x.Reviews)
	if err != nil {
		return DefenseCoverageResult{}, err
	}
	result := DefenseCoverageResult{Request: r, Version: x.Version, Rows: make([]DefenseCoverageRow, 0, len(rules))}
	for id, rule := range rules {
		row := explainDefenseCoverage(r.AsOf, rule, obs[id], reviews[id])
		result.Rows = append(result.Rows, row)
		result.Totals.VisibleRules++
		switch row.State {
		case "not_covered":
			result.Totals.NotCovered++
		case "missing":
			result.Totals.Missing++
		case "expired":
			result.Totals.Expired++
		case "observed":
			result.Totals.Observed++
		}
		if row.Review != nil && row.Review.Disposition == "false_positive" {
			if row.ReviewState == "current" {
				result.Totals.CurrentFalsePositives++
			} else {
				result.Totals.HistoricalFalsePositives++
			}
		}
	}
	slices.SortFunc(result.Rows, func(a, b DefenseCoverageRow) int { return strings.Compare(a.RuleID.String(), b.RuleID.String()) })
	return result, nil
}
