package bastion

import (
	"context"
	"slices"
	"time"

	"github.com/google/uuid"
)

const offlineArchiveMaxSegments = 256

// OfflineArchiveSegmentMetadata contains only the supplied identity, size and
// version of one immutable synthetic segment. Revision is not a file name,
// digest or credential. The trusted source must bind it to the exact segment.
type OfflineArchiveSegmentMetadata struct {
	Sequence int
	Revision uuid.UUID
	Size     int64
}

type OfflineArchiveSegmentSummary struct {
	Segment          OfflineArchiveSegmentMetadata
	StoredAt         time.Time
	ReadbackAt       time.Time
	ReadbackRevision uuid.UUID
	ReadbackSize     int64
	Verified         OfflineCheck
}

type OfflineArchiveFacts struct {
	Request                              OfflineEvidenceAccess
	Scope                                OfflineBastionScope
	PermissionRevision, MetadataRevision uint64
	SyntheticOnly                        bool
	ArchiveRevision                      uuid.UUID
	FinalizedAt                          time.Time
	CheckedAt                            time.Time
	Expected                             []OfflineArchiveSegmentMetadata
	Segments                             []OfflineArchiveSegmentSummary
}

// OfflineArchiveSource supplies a complete finalized manifest and prior
// independent readback assertions. It must not perform storage I/O or infer
// Verified from upload acknowledgement, an object listing, or a size match.
// ArchiveRevision changes whenever the manifest or its assertions change.
type OfflineArchiveSource func(context.Context, OfflineEvidenceAccess, OfflineEvidenceAccessFacts) (OfflineArchiveFacts, error)

type OfflineArchiveSegmentStatus struct {
	Sequence int
	State    string
}

type OfflineArchiveSummary struct {
	State              string
	MetadataRevision   uint64
	Expected, Verified int
	ReadbackComplete   bool // evidence only; never permission to delete
	Segments           []OfflineArchiveSegmentStatus
}

// ArchiveReadback evaluates supplied facts. It never performs readback, writes
// storage, identifies objects/paths or authorizes cleanup.
func (s *OfflineSensitiveEvidence) ArchiveReadback(ctx context.Context, a OfflineEvidenceAccess, load OfflineArchiveSource) (OfflineArchiveSummary, error) {
	if load == nil || a.Projection != OfflineReadArchiveMetadata {
		return OfflineArchiveSummary{}, ErrOfflineSessionUnavailable
	}
	g, d := s.check(ctx, a)
	if !d.Allowed {
		return OfflineArchiveSummary{}, ErrOfflineSessionUnavailable
	}
	x, err := load(ctx, a, g)
	now := time.Now()
	if err != nil || ctx.Err() != nil || !x.SyntheticOnly || x.Request != a || x.Scope != g.Scope || x.PermissionRevision != g.PermissionRevision ||
		x.MetadataRevision != g.MetadataRevision || x.ArchiveRevision == uuid.Nil || x.CheckedAt.Before(g.CheckedAt) || x.CheckedAt.After(now) ||
		now.Sub(x.CheckedAt) >= offlineEvidenceCheckMaxAge {
		return OfflineArchiveSummary{}, ErrOfflineSessionUnavailable
	}
	result, err := summarizeOfflineArchive(x)
	if err != nil {
		return OfflineArchiveSummary{}, err
	}
	current, again := s.check(ctx, a)
	if !again.Allowed || !sameEvidenceGrant(current, g) {
		return OfflineArchiveSummary{}, ErrOfflineSessionUnavailable
	}
	return result, nil
}

func summarizeOfflineArchive(x OfflineArchiveFacts) (OfflineArchiveSummary, error) {
	out := OfflineArchiveSummary{State: "not_final", MetadataRevision: x.MetadataRevision}
	if len(x.Expected) > offlineArchiveMaxSegments || len(x.Segments) > offlineArchiveMaxSegments {
		return OfflineArchiveSummary{}, ErrOfflineSessionUnavailable
	}
	if x.FinalizedAt.IsZero() {
		return out, nil
	}
	if x.FinalizedAt.After(x.CheckedAt) || len(x.Expected) == 0 {
		return OfflineArchiveSummary{}, ErrOfflineSessionUnavailable
	}
	expected := make(map[int]OfflineArchiveSegmentMetadata, len(x.Expected))
	usedRevision := make(map[uuid.UUID]bool, len(x.Expected))
	for _, v := range x.Expected {
		if v.Sequence < 1 || v.Sequence > len(x.Expected) || v.Revision == uuid.Nil || v.Size <= 0 || expected[v.Sequence].Sequence != 0 || usedRevision[v.Revision] {
			return OfflineArchiveSummary{}, ErrOfflineSessionUnavailable
		}
		expected[v.Sequence] = v
		usedRevision[v.Revision] = true
	}
	reported := make(map[int]OfflineArchiveSegmentSummary, len(x.Segments))
	for _, v := range x.Segments {
		i := v.Segment.Sequence
		if expected[i].Sequence == 0 || reported[i].Segment.Sequence != 0 {
			return OfflineArchiveSummary{}, ErrOfflineSessionUnavailable
		}
		reported[i] = v
	}
	out.Expected = len(expected)
	out.Segments = make([]OfflineArchiveSegmentStatus, 0, len(expected))
	out.State = "readback_confirmed"
	for i, want := range expected {
		v, exists := reported[i]
		state := offlineArchiveSegmentState(x, want, v, exists)
		out.Segments = append(out.Segments, OfflineArchiveSegmentStatus{Sequence: i, State: state})
		switch state {
		case "verified":
			out.Verified++
		case "mismatch":
			out.State = "mismatch"
		default:
			if out.State != "mismatch" {
				out.State = "pending_readback"
			}
		}
	}
	slices.SortFunc(out.Segments, func(a, b OfflineArchiveSegmentStatus) int { return a.Sequence - b.Sequence })
	out.ReadbackComplete = out.Verified == out.Expected && out.Expected > 0
	return out, nil
}

func offlineArchiveSegmentState(x OfflineArchiveFacts, want OfflineArchiveSegmentMetadata, v OfflineArchiveSegmentSummary, exists bool) string {
	if !exists {
		return "missing"
	}
	if v.Segment != want {
		return "mismatch"
	}
	if v.StoredAt.IsZero() {
		return "not_archived"
	}
	if v.StoredAt.Before(x.FinalizedAt) || v.StoredAt.After(x.CheckedAt) {
		return "mismatch"
	}
	if v.ReadbackAt.IsZero() {
		return "readback_missing"
	}
	if !v.ReadbackAt.After(v.StoredAt) || v.ReadbackAt.After(x.CheckedAt) || v.ReadbackRevision != want.Revision || v.ReadbackSize != want.Size || v.Verified == OfflineFailed {
		return "mismatch"
	}
	if v.Verified != OfflineConfirmed {
		return "readback_unconfirmed"
	}
	return "verified"
}
