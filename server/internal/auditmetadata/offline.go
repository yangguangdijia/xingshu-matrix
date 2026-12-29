package auditmetadata

import (
	"time"
	"unicode/utf8"
)

// OfflineMetadata is the approved wire subset for an attributed offline row.
// Shape and Namespace remain separate from objectRef and must be attested by
// the adapter. There is no field for request/response bodies, URI or extras.
type OfflineMetadata struct {
	Shape        Shape
	AuditID      string
	Stage        Stage
	RequestAt    time.Time
	StageAt      time.Time
	Verb         string
	Subject      *string
	Target       *Target
	ResponseCode *int
	Observation  ObservationAnnotation
}

// ClassifyOffline uses the same admission rules, without serializing typed
// metadata through the raw Kubernetes JSON decoder.
func ClassifyOffline(binding Binding, namespace string, data OfflineMetadata) (Record, InputDisposition, Counts, error) {
	if !validBinding(binding) {
		return Record{}, Unkeyed, Counts{}, ErrInvalidBinding
	}
	counts := Counts{Inputs: 1}
	r := Record{Key: RecordKey{Request: RequestKey{AuditID: data.AuditID}, Stage: data.Stage}, Verb: data.Verb,
		RequestAt: data.RequestAt, StageAt: data.StageAt}
	if data.Target != nil {
		r.Target = *data.Target
	}
	if data.ResponseCode != nil {
		r.ResponseCode = *data.ResponseCode
	}
	if binding.IncludeSubject && data.Subject != nil {
		r.Subject = *data.Subject
	}
	if !utf8.ValidString(r.Subject) || !validRecordSyntax(r, data.ResponseCode != nil) {
		counts.Malformed++
		return Record{}, Unkeyed, counts, nil
	}
	record, status := classifyRecord(binding, data.Shape, namespace, r, &counts, true,
		data.Target != nil, data.ResponseCode != nil, data.Subject != nil)
	return record, ledgerDisposition(status), counts, nil
}
