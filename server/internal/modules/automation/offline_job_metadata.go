package automation

import (
	"bytes"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/yangguangdijia/xingshu-matrix/server/internal/modules/hosts"
)

var ErrOfflineJobMetadata = errors.New("synthetic job review metadata unavailable")

const maxOfflineJobParameters = 32

// OfflineParameterRule describes a field without holding a name, value,
// default, validation expression, or other executable input.
type OfflineParameterRule struct {
	ID                          uuid.UUID
	Kind                        string
	Required, Sensitive, Redact bool
}

// OfflineJobMetadata identifies a synthetic version by opaque references only.
// The metadata revision must change whenever any description or binding changes.
type OfflineJobMetadata struct {
	Job, Version, Revision uuid.UUID
	Parameters             []OfflineParameterRule
}

type OfflineJobSnapshot struct {
	metadata    OfflineJobMetadata
	targetRef   string
	environment string
	requesterID int64
}

// RecordOfflineJobMetadata accepts trusted fixture metadata and an existing
// authorized host snapshot. It does not receive scripts or create a job.
func RecordOfflineJobMetadata(in OfflineJobMetadata, access hosts.OfflineHostAccess, targets hosts.OfflineHostBatchPlan) (OfflineJobSnapshot, error) {
	if in.Job == uuid.Nil || in.Version == uuid.Nil || in.Revision == uuid.Nil || len(in.Parameters) > maxOfflineJobParameters ||
		access.Principal == nil || !access.Principal.Can("automation:read") {
		return OfflineJobSnapshot{}, ErrOfflineJobMetadata
	}
	ref, err := targets.ReviewSnapshotRef(access)
	if err != nil {
		return OfflineJobSnapshot{}, ErrOfflineJobMetadata
	}
	in.Parameters = slices.Clone(in.Parameters)
	seen := make(map[uuid.UUID]bool, len(in.Parameters))
	for _, p := range in.Parameters {
		if p.ID == uuid.Nil || seen[p.ID] || (p.Sensitive && !p.Redact) {
			return OfflineJobSnapshot{}, ErrOfflineJobMetadata
		}
		switch p.Kind {
		case "text", "integer", "boolean":
		default:
			return OfflineJobSnapshot{}, ErrOfflineJobMetadata
		}
		seen[p.ID] = true
	}
	slices.SortFunc(in.Parameters, func(a, b OfflineParameterRule) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	return OfflineJobSnapshot{metadata: in, targetRef: ref, environment: access.Environment, requesterID: access.Principal.UserID}, nil
}
