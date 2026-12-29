package auditsource

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
)

type ObservationProvenance string

const (
	AnnotationNotApproved   ObservationProvenance = "not_approved"
	AnnotationNotReported   ObservationProvenance = "not_reported"
	OfflineExportAnnotation ObservationProvenance = "attested_offline_export"
)

type ObservationStatus string

const (
	ObservationMissing      ObservationStatus = "missing"
	ObservationUnknown      ObservationStatus = "unknown"
	ObservationReported     ObservationStatus = "reported"
	ObservationNotCollected ObservationStatus = "not_collected"
)

type AttributionLimit string

const (
	AddressIsNotIdentity          AttributionLimit = "address_not_identity"
	TimeProximityIsNotCausality   AttributionLimit = "time_proximity_not_causality"
	NoVerifiedNetworkPath         AttributionLimit = "no_verified_network_path"
	ReportedProxyMayObscureOrigin AttributionLimit = "reported_proxy_may_obscure_origin"
	ReportedNATMayShareAddress    AttributionLimit = "reported_nat_may_share_address"
	ReportedClockSkew             AttributionLimit = "reported_clock_skew"
	ClockNotVerified              AttributionLimit = "clock_not_verified"
)

// ObservationView is a fixed-size explanation of one admitted record. Its
// timestamps are the export's Kubernetes audit request/stage times in UTC;
// neither is network capture time or proof of cross-source ordering.
// It contains no address, subject, target, raw header or collection identifier.
type ObservationView struct {
	Provenance        ObservationProvenance `json:"provenance"`
	AuditSourceClaim  ObservationStatus     `json:"audit_source_claim"`
	Proxy             ObservationStatus     `json:"proxy"`
	NAT               ObservationStatus     `json:"nat"`
	Clock             ObservationStatus     `json:"clock"`
	TransportPeer     ObservationStatus     `json:"transport_peer"`
	TrustedProxyChain ObservationStatus     `json:"trusted_proxy_chain"`
	TimeBasis         string                `json:"time_basis"`
	RequestAt         time.Time             `json:"request_at"`
	StageAt           time.Time             `json:"stage_at"`
	Stage             auditmetadata.Stage   `json:"stage"`
	Limits            []AttributionLimit    `json:"limits"`
}

// ObservationAuthority supplements the source grant with a current decision
// for the exact record. It must fence revocation until tx commits and must
// not commit the transaction. A source-only authority cannot disclose a view.
type ObservationAuthority interface {
	LockObservation(context.Context, pgx.Tx, Actor, auditmetadata.RecordKey) error
}

// Observation returns an explanation under current record, source and metadata
// grants, with the same admission, conflict and retention checks as Metadata.
// This internal entry point is not a scoped investigation projection. An
// investigation caller must additionally enforce its own evidence grants.
func (l *Ledger) Observation(ctx context.Context, a Actor, key auditmetadata.RecordKey) (ObservationView, error) {
	view, err := transact(ctx, l, a, key.Request.Origin, ReadObservation, func(tx pgx.Tx) (*ObservationView, error) {
		if l.auth.LockSource(ctx, tx, a, key.Request.Origin, ReadMetadata) != nil {
			return nil, ErrUnavailable
		}
		auth, ok := l.auth.(ObservationAuthority)
		if !ok || !identifier.MatchString(key.Request.AuditID) || auth.LockObservation(ctx, tx, a, key) != nil {
			return nil, ErrUnavailable
		}
		r, err := readRetained(ctx, tx, key, true)
		if err != nil || r == nil {
			return nil, err
		}
		v := describeObservation(*r)
		return &v, nil
	})
	if err != nil {
		return ObservationView{}, err
	}
	if view == nil {
		return ObservationView{}, ErrUnavailable
	}
	return *view, nil
}

func describeObservation(r retainedRecord) ObservationView {
	v := ObservationView{
		Provenance: AnnotationNotApproved, AuditSourceClaim: ObservationNotCollected,
		Proxy: ObservationNotCollected, NAT: ObservationNotCollected, Clock: ObservationNotCollected,
		TransportPeer: ObservationNotCollected, TrustedProxyChain: ObservationNotCollected,
		TimeBasis: "kubernetes_audit_request_and_stage", RequestAt: r.Record.RequestAt.UTC(), StageAt: r.Record.StageAt.UTC(), Stage: r.Record.Key.Stage,
		Limits: []AttributionLimit{AddressIsNotIdentity, TimeProximityIsNotCausality, NoVerifiedNetworkPath},
	}
	if r.annotationPolicy {
		v.Provenance = AnnotationNotReported
		var note auditmetadata.ObservationAnnotation
		if r.annotation != nil && !r.annotation.Empty() {
			note = *r.annotation
			v.Provenance = OfflineExportAnnotation
		}
		v.AuditSourceClaim = observationStatus(note.AuditSourceClaim)
		v.Proxy = observationStatus(note.Proxy)
		v.NAT = observationStatus(note.NAT)
		v.Clock = ObservationMissing
		if note.Proxy == auditmetadata.Indicated {
			v.Limits = append(v.Limits, ReportedProxyMayObscureOrigin)
		}
		if note.NAT == auditmetadata.Indicated {
			v.Limits = append(v.Limits, ReportedNATMayShareAddress)
		}
		if note.Clock == auditmetadata.ClockSkewReported {
			v.Clock = ObservationReported
			v.Limits = append(v.Limits, ReportedClockSkew)
		} else if note.Clock == auditmetadata.ClockUnverified {
			v.Clock = ObservationUnknown
		}
	}
	if v.Clock != ObservationReported {
		v.Limits = append(v.Limits, ClockNotVerified)
	}
	return v
}

func observationStatus(i auditmetadata.Indication) ObservationStatus {
	switch i {
	case auditmetadata.Indicated:
		return ObservationReported
	case auditmetadata.Undetermined:
		return ObservationUnknown
	default:
		return ObservationMissing
	}
}
