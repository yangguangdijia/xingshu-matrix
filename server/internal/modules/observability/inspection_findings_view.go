package observability

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/rbac"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/store"
)

const inspectionExemptionMaxAge = 30 * 24 * time.Hour

// Exempt applies a time-bounded disposition to one open finding. It does not
// change the underlying finding status or stop collecting synthetic evidence.
func (s *ScopedInspectionFindings) Exempt(ctx context.Context, r InspectionFindingRequest, k InspectionCheck, x InspectionFindingExemption) error {
	x.ExpiresAt = x.ExpiresAt.UTC()
	if !validInspectionCheck(k) || x.RequestID == uuid.Nil || x.ExpiresAt.Nanosecond()%1000 != 0 || x.ExpiresAt.Year() < 1971 || x.ExpiresAt.Year() > 9999 {
		return ErrInspectionInvalid
	}
	switch x.Reason {
	case "accepted_risk", "planned_maintenance", "known_exception":
	default:
		return ErrInspectionInvalid
	}
	a := InspectionFindingAccess{Request: r, Operation: "exempt", Check: k, Exemption: &x}
	g, err := s.grant(ctx, a)
	if err != nil {
		return err
	}
	return inspectionFindingsError(store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		if err := lockInspectionFindings(ctx, tx, r, g); err != nil {
			return err
		}
		state, _, expiry, err := readInspectionFindingState(ctx, tx, r, g)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrInspectionDenied
		}
		if err != nil {
			return err
		}
		now := time.Now()
		for i := range state.Findings {
			f := &state.Findings[i]
			if f.Check != k {
				continue
			}
			if f.Status != "open" {
				return ErrInspectionFindingsConflict
			}
			if old := f.Exemption; old != nil {
				if old.RequestID == x.RequestID {
					if old.Reason != x.Reason || !old.ExpiresAt.Equal(x.ExpiresAt) {
						return ErrInspectionFindingsConflict
					}
					return s.recheck(ctx, a, g)
				}
				if old.ExpiresAt.After(now) {
					return ErrInspectionFindingsConflict
				}
			}
			if !x.ExpiresAt.After(now) || x.ExpiresAt.After(expiry) || x.ExpiresAt.After(now.Add(inspectionExemptionMaxAge)) {
				return ErrInspectionInvalid
			}
			f.Exemption = &x
			raw, err := json.Marshal(state)
			if err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `UPDATE obs_scoped_inspection_findings SET state=$9::jsonb WHERE `+inspectionFindingWhere, append(inspectionFindingArgs(r, g), string(raw))...)
			if err != nil {
				return err
			}
			return s.recheck(ctx, a, g)
		}
		return ErrInspectionDenied
	}))
}

type InspectionFindingView struct {
	ObservedAt, EvaluatedAt                          time.Time
	RuleVersion                                      string
	Complete                                         bool
	Expected, Known, Failed, Open, Exempt, Recovered int
	Score                                            *int // percent of roster without unexempted failures; nil for incomplete data
	Findings                                         []InspectionFinding
}

func (s *ScopedInspectionFindings) Read(ctx context.Context, r InspectionFindingRequest) (InspectionFindingView, error) {
	a := InspectionFindingAccess{Request: r, Operation: "read"}
	g, err := s.grant(ctx, a)
	if err != nil {
		return InspectionFindingView{}, err
	}
	var view InspectionFindingView
	err = store.InTx(ctx, s.db, func(tx pgx.Tx) error {
		state, at, expiry, err := readInspectionFindingState(ctx, tx, r, g)
		if err != nil {
			return err
		}
		if err := s.recheck(ctx, a, g); err != nil {
			return err
		}
		now := time.Now().UTC()
		if !expiry.After(now) {
			return ErrInspectionDenied
		}
		view = InspectionFindingView{ObservedAt: at.UTC(), EvaluatedAt: now, RuleVersion: inspectionFindingRuleVersion, Complete: state.Complete,
			Expected: len(state.Checks), Known: state.Known, Failed: state.Failed, Findings: state.Findings}
		for i := range view.Findings {
			f := &view.Findings[i]
			switch {
			case f.Status == "recovered":
				view.Recovered++
			case f.Exemption != nil && f.Exemption.ExpiresAt.After(now):
				view.Exempt++
			default:
				view.Open++
				f.Exemption = nil
			}
		}
		if view.Complete && view.Known == view.Expected && view.Open <= view.Expected {
			score := 100 * (view.Expected - view.Open) / view.Expected
			view.Score = &score
		}
		return nil
	})
	if err != nil {
		return InspectionFindingView{}, inspectionFindingsError(err)
	}
	return view, nil
}

// InspectionReportReference is a private locator. Its only supported consumer
// is the existing report reader under a fresh current authorization check.
type InspectionReportReference struct {
	Scope       InspectionScope
	CapturedAt  time.Time
	RuleVersion string
}

// ReferenceReport checks both projections for the same subject and scope. It
// neither stores the private report data nor treats the report as evidence of
// the synthetic finding or its recovery.
func (s *ScopedInspectionFindings) ReferenceReport(ctx context.Context, r InspectionFindingRequest, day string, reports *PrivateInspectionReports) (InspectionReportReference, error) {
	scope := InspectionScope{ClusterID: r.ClusterID, Namespace: r.Namespace, Day: day}
	if _, err := inspectionDay(scope); err != nil {
		return InspectionReportReference{}, err
	}
	a := InspectionFindingAccess{Request: r, Operation: "reference_report", ReportScope: &scope}
	g, err := s.grant(ctx, a)
	if err != nil {
		return InspectionReportReference{}, err
	}
	p := rbac.FromContext(ctx)
	if !reports.ready() {
		return InspectionReportReference{}, ErrInspectionDenied
	}
	before, _, err := reports.readGrant(ctx, p, scope)
	if err != nil || before.TenantID != g.TenantID || before.SubjectID != g.SubjectID || before.Environment != g.Environment {
		return InspectionReportReference{}, ErrInspectionDenied
	}
	read := InspectionFindingAccess{Request: r, Operation: "read"}
	if err := s.recheck(ctx, read, g); err != nil {
		return InspectionReportReference{}, err
	}
	if _, err := s.Read(ctx, r); err != nil {
		return InspectionReportReference{}, err
	}
	report, err := reports.ReadDay(ctx, scope)
	if err != nil {
		return InspectionReportReference{}, err
	}
	after, _, err := reports.readGrant(ctx, p, scope)
	if err != nil || after != before {
		return InspectionReportReference{}, ErrInspectionDenied
	}
	if err := s.recheck(ctx, read, g); err != nil {
		return InspectionReportReference{}, err
	}
	if err := s.recheck(ctx, a, g); err != nil {
		return InspectionReportReference{}, err
	}
	return InspectionReportReference{Scope: scope, CapturedAt: report.CapturedAt, RuleVersion: report.RuleVersion}, nil
}
