package auditmetadata

// Indication records an attested positive or explicit unknown. There is no
// negative claim: an absent proxy or NAT indicator cannot prove a direct path.
type Indication string

const (
	Indicated    Indication = "indicated"
	Undetermined Indication = "unknown"
)

type ClockQuality string

const (
	ClockUnverified   ClockQuality = "unverified"
	ClockSkewReported ClockQuality = "skew_reported"
)

// ObservationAnnotation is a closed, optional provenance annotation supplied
// by the trusted offline adapter for this exact record. It is not a copy of
// Kubernetes audit sourceIPs, a transport peer, or a trusted proxy chain.
// An omitted value means the export did not supply that field.
type ObservationAnnotation struct {
	AuditSourceClaim Indication   `json:"audit_source_claim,omitempty"`
	Proxy            Indication   `json:"proxy,omitempty"`
	NAT              Indication   `json:"nat,omitempty"`
	Clock            ClockQuality `json:"clock,omitempty"`
}

func (a ObservationAnnotation) Valid() bool {
	return validIndication(a.AuditSourceClaim) && validIndication(a.Proxy) && validIndication(a.NAT) &&
		(a.Clock == "" || a.Clock == ClockUnverified || a.Clock == ClockSkewReported)
}

func validIndication(i Indication) bool { return i == "" || i == Indicated || i == Undetermined }

func (a ObservationAnnotation) Empty() bool { return a == ObservationAnnotation{} }
