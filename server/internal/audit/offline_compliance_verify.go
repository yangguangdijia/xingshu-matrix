package audit

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// OfflineComplianceDestination contains policy for an opaque synthetic target,
// not an address, transport or credential. No private key can be provided.
type OfflineComplianceDestination struct {
	ID, TenantID, PolicyVersion, ProjectionVersion uuid.UUID
	SubjectID, ClusterID                           int64
	Environment, Namespace                         string
	Synthetic, Enabled                             bool
	AllowReadAudit, AllowArchiveReadback           bool
	ValidUntil                                     time.Time
	PublicKey                                      [ed25519.PublicKeySize]byte
}

// OfflineComplianceDestinationResolver must attest current eligibility for this
// exact simulated target and verification key. No I/O reaches the target.
// Unknown, revoked or changed privileges must not produce a usable policy.
type OfflineComplianceDestinationResolver func(context.Context, OfflineComplianceAccess, OfflineComplianceGrant) (OfflineComplianceDestination, error)

type OfflineComplianceProof struct {
	SHA256    string
	Signature [ed25519.SignatureSize]byte
}

// OfflineComplianceEligibility is only a synthetic assessment; it is neither
// an execution token nor authorization to send or release a package.
type OfflineComplianceEligibility struct {
	SyntheticEligible bool
}

type complianceSignatureEnvelope struct {
	Domain            string    `json:"domain"`
	Digest            string    `json:"sha256"`
	TenantID          uuid.UUID `json:"tenant_id"`
	SubjectID         int64     `json:"subject_id"`
	ClusterID         int64     `json:"cluster_id"`
	Environment       string    `json:"environment"`
	Namespace         string    `json:"namespace"`
	DestinationID     uuid.UUID `json:"destination_id"`
	PolicyVersion     uuid.UUID `json:"policy_version"`
	ProjectionVersion uuid.UUID `json:"projection_version"`
	ValidUntil        time.Time `json:"valid_until"`
}

const complianceSignatureDomain = "matrix.synthetic-compliance.destination/v1"

func resolvedComplianceDestination(ctx context.Context, resolve OfflineComplianceDestinationResolver, a OfflineComplianceAccess, g OfflineComplianceGrant) (OfflineComplianceDestination, error) {
	q := a
	q.Request.Clauses = append([]string(nil), a.Request.Clauses...)
	d, err := resolve(ctx, q, g)
	d.ValidUntil = d.ValidUntil.UTC()
	if err != nil || ctx.Err() != nil || !d.Synthetic || !d.Enabled || d.ID != a.DestinationID || d.TenantID != g.TenantID ||
		d.SubjectID != g.SubjectID || d.ProjectionVersion != g.Version || d.PolicyVersion == uuid.Nil || d.ClusterID != a.Request.ClusterID ||
		d.Environment != g.Environment || d.Namespace != a.Request.Namespace || !complianceTime(d.ValidUntil) || !d.ValidUntil.After(time.Now()) ||
		d.PublicKey == ([ed25519.PublicKeySize]byte{}) {
		return OfflineComplianceDestination{}, ErrOfflineComplianceDenied
	}
	for _, c := range a.Request.Clauses {
		if (c == ComplianceReadAudit && !d.AllowReadAudit) || (c == ComplianceArchiveReadback && !d.AllowArchiveReadback) {
			return OfflineComplianceDestination{}, ErrOfflineComplianceDenied
		}
	}
	return d, nil
}

// OfflineComplianceVerificationBytes defines the v1 signed message for an
// offline fixture provider. It does not sign or confer authority.
func OfflineComplianceVerificationBytes(d OfflineComplianceDestination, digest string) ([]byte, error) {
	return json.Marshal(complianceSignatureEnvelope{Domain: complianceSignatureDomain, Digest: digest, TenantID: d.TenantID, SubjectID: d.SubjectID,
		ClusterID: d.ClusterID, Environment: d.Environment, Namespace: d.Namespace, DestinationID: d.ID, PolicyVersion: d.PolicyVersion,
		ProjectionVersion: d.ProjectionVersion, ValidUntil: d.ValidUntil.UTC()})
}

// AssessDestination rebuilds the currently permitted manifest and verifies a
// supplied synthetic proof for the exact policy and destination. Missing
// evidence never becomes an eligible empty manifest. No package is emitted.
func (s *OfflineCompliance) AssessDestination(ctx context.Context, r OfflineComplianceRequest, destination uuid.UUID, proof OfflineComplianceProof, resolve OfflineComplianceDestinationResolver) (OfflineComplianceEligibility, error) {
	if resolve == nil || destination == uuid.Nil {
		return OfflineComplianceEligibility{}, ErrOfflineComplianceDenied
	}
	r, err := normalizeComplianceRequest(r)
	if err != nil {
		return OfflineComplianceEligibility{}, err
	}
	a := OfflineComplianceAccess{Request: r, DestinationID: destination}
	local := OfflineComplianceAccess{Request: r}
	g, err := s.grant(ctx, a)
	if err != nil {
		return OfflineComplianceEligibility{}, err
	}
	if err := s.recheck(ctx, local, g); err != nil {
		return OfflineComplianceEligibility{}, err
	}
	d, err := resolvedComplianceDestination(ctx, resolve, a, g)
	if err != nil {
		return OfflineComplianceEligibility{}, err
	}
	p, err := s.build(ctx, r, g)
	if err != nil {
		return OfflineComplianceEligibility{}, err
	}
	present := map[string]bool{}
	for _, item := range p.Manifest.Items {
		present[item.Clause] = true
	}
	for _, clause := range r.Clauses {
		if !present[clause] {
			return OfflineComplianceEligibility{}, ErrOfflineComplianceDenied
		}
	}
	message, err := OfflineComplianceVerificationBytes(d, p.SHA256)
	if err != nil || p.SHA256 != proof.SHA256 || !ed25519.Verify(ed25519.PublicKey(d.PublicKey[:]), message, proof.Signature[:]) {
		return OfflineComplianceEligibility{}, ErrOfflineComplianceInvalid
	}
	if current, err := resolvedComplianceDestination(ctx, resolve, a, g); err != nil || current != d {
		return OfflineComplianceEligibility{}, ErrOfflineComplianceDenied
	}
	if err := s.recheck(ctx, local, g); err != nil {
		return OfflineComplianceEligibility{}, err
	}
	if err := s.recheck(ctx, a, g); err != nil {
		return OfflineComplianceEligibility{}, err
	}
	if !d.ValidUntil.After(time.Now()) {
		return OfflineComplianceEligibility{}, ErrOfflineComplianceDenied
	}
	return OfflineComplianceEligibility{SyntheticEligible: true}, nil
}
