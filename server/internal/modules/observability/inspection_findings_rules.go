package observability

import (
	"cmp"
	"errors"
	"slices"
	"time"

	"github.com/google/uuid"
)

var ErrInspectionFindingsConflict = errors.New("inspection observation or exemption conflicts with recorded state")

const inspectionFindingRuleVersion = "synthetic-health/v1"
const inspectionFindingLimit = 256

const (
	InspectionReplicaShortfall = "replica_shortfall"
	InspectionCPUSaturation    = "cpu_saturation"
	InspectionPendingVolume    = "pending_volume"
)

// InspectionCheck identifies a rule on one opaque, stable resource instance.
// An adapter must not reuse a resource ID after replacement.
type InspectionCheck struct {
	ResourceID uuid.UUID
	Rule       string
}

// InspectionSample contains only the allowlisted operands of its rule. A nil
// Value is explicitly unknown; it is not zero or passing. For replicas Value
// is ready and Desired is desired; for CPU Value is basis points; for pending
// volumes Value is seconds pending (zero means not pending).
type InspectionSample struct {
	Check   InspectionCheck
	Value   *int64
	Desired *int64
}

type InspectionFindingBatch struct {
	Request                     InspectionFindingRequest
	TenantID, Version, SourceID uuid.UUID
	Synthetic, Complete         bool
	ObservedAt                  time.Time
	Expected                    []InspectionCheck
	Samples                     []InspectionSample
}

type InspectionRuleEvidence struct {
	ObservedAt       time.Time
	Value, Threshold int64
	Comparator       string
}

type InspectionFinding struct {
	Check           InspectionCheck
	Status          string
	FirstDetectedAt time.Time
	LastFailure     InspectionRuleEvidence
	Recovery        *InspectionRuleEvidence
	Exemption       *InspectionFindingExemption
}

type InspectionFindingExemption struct {
	RequestID uuid.UUID
	Reason    string
	ExpiresAt time.Time
}

type inspectionJudgment struct {
	Check    InspectionCheck
	Evidence *InspectionRuleEvidence
	Failed   bool
}

func validInspectionCheck(k InspectionCheck) bool {
	return k.ResourceID != uuid.Nil && (k.Rule == InspectionReplicaShortfall || k.Rule == InspectionCPUSaturation || k.Rule == InspectionPendingVolume)
}

func inspectionCheckOrder(a, b InspectionCheck) int {
	return cmp.Or(cmp.Compare(a.Rule, b.Rule), cmp.Compare(a.ResourceID.String(), b.ResourceID.String()))
}

func evaluateInspectionSample(s InspectionSample, at time.Time) (inspectionJudgment, error) {
	j := inspectionJudgment{Check: s.Check}
	if s.Value == nil {
		if s.Desired != nil {
			return j, ErrInspectionInvalid
		}
		return j, nil
	}
	v := *s.Value
	e := InspectionRuleEvidence{ObservedAt: at, Value: v, Comparator: ">="}
	if v < 0 {
		return j, ErrInspectionInvalid
	}
	switch s.Check.Rule {
	case InspectionReplicaShortfall:
		if s.Desired == nil || *s.Desired < 0 || *s.Desired > 100000 || v > 100000 {
			return j, ErrInspectionInvalid
		}
		e.Threshold, e.Comparator = *s.Desired, "<"
		j.Failed = v < e.Threshold
	case InspectionCPUSaturation:
		if s.Desired != nil || v > 10000 {
			return j, ErrInspectionInvalid
		}
		e.Threshold = 9000
		j.Failed = v >= e.Threshold
	case InspectionPendingVolume:
		if s.Desired != nil || v > 365*24*3600 {
			return j, ErrInspectionInvalid
		}
		e.Threshold = 300
		j.Failed = v >= e.Threshold
	default:
		return j, ErrInspectionInvalid
	}
	j.Evidence = &e
	return j, nil
}

func evaluateInspectionBatch(b InspectionFindingBatch) ([]inspectionJudgment, bool, error) {
	if len(b.Expected) < 1 || len(b.Expected) > inspectionFindingLimit || len(b.Samples) > len(b.Expected) {
		return nil, false, ErrInspectionInvalid
	}
	seen := make(map[InspectionCheck]bool, len(b.Expected))
	for _, k := range b.Expected {
		if !validInspectionCheck(k) || seen[k] {
			return nil, false, ErrInspectionInvalid
		}
		seen[k] = true
	}
	samples := make(map[InspectionCheck]InspectionSample, len(b.Samples))
	for _, s := range b.Samples {
		if !seen[s.Check] {
			return nil, false, ErrInspectionDenied
		}
		if _, ok := samples[s.Check]; ok {
			return nil, false, ErrInspectionInvalid
		}
		samples[s.Check] = s
	}
	out := make([]inspectionJudgment, 0, len(b.Expected))
	complete := b.Complete
	for k := range seen {
		s := samples[k]
		s.Check = k
		j, err := evaluateInspectionSample(s, b.ObservedAt.UTC())
		if err != nil {
			return nil, false, err
		}
		complete = complete && j.Evidence != nil
		out = append(out, j)
	}
	slices.SortFunc(out, func(a, b inspectionJudgment) int { return inspectionCheckOrder(a.Check, b.Check) })
	return out, complete, nil
}
