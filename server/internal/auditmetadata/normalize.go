// Package auditmetadata normalizes a local batch of approved Kubernetes audit
// metadata. It neither authenticates a source nor reads or stores audit logs.
package auditmetadata

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Origin is the exact internal tenant, registered source and stable cluster.
// It must come from trusted server-side registration, not an audit event.
type Origin struct {
	Tenant, Source, Cluster string
}

// Binding is the caller-supplied, trusted import policy for one origin. Nil
// permission lists do not allow anything. Namespaces match exactly.
type Binding struct {
	Origin         Origin
	Stages         []Stage
	Namespaces     []string
	IncludeSubject bool
}

// Envelope is the claim checked against the trusted Binding before parsing the event.
type Envelope struct {
	Origin  Origin
	Version uint16
}

// Shape is the request classification provided by a trusted adapter, separate
// from event JSON. It must not be inferred solely from an absent objectRef.
type Shape uint8

const (
	Unknown Shape = iota
	NamespacedResource
	ListRequest
	NonResource
	ClusterResource
)

type Stage string

const (
	RequestReceived  Stage = "RequestReceived"
	ResponseStarted  Stage = "ResponseStarted"
	ResponseComplete Stage = "ResponseComplete"
	Panic            Stage = "Panic"
)

// Input contains an immutable, caller-owned event. Normalize does not return
// or retain these bytes. For a namespaced request, the trusted adapter must
// supply the canonical Namespace independently of the event's objectRef.
type Input struct {
	Envelope  Envelope
	Shape     Shape
	Namespace string
	Event     []byte
}

type RequestKey struct {
	Origin  Origin
	AuditID string
}

type RecordKey struct {
	Request RequestKey
	Stage   Stage
}

// Target retains only approved resource references, never object content.
type Target struct {
	Namespace   string `json:"namespace"`
	APIGroup    string `json:"api_group"`
	APIVersion  string `json:"api_version"`
	Resource    string `json:"resource"`
	Subresource string `json:"subresource,omitempty"`
	Name        string `json:"name,omitempty"`
}

// Record is internal intake data, not an authorized investigation projection.
// Keys are for deduplication and are excluded from incidental JSON encoding.
type Record struct {
	Key          RecordKey `json:"-"`
	Target       Target    `json:"target"`
	Verb         string    `json:"verb"`
	Subject      string    `json:"subject,omitempty"`
	RequestAt    time.Time `json:"request_at"`
	StageAt      time.Time `json:"stage_at"`
	ResponseCode int       `json:"response_code,omitempty"`
}

// Counts is a trusted import summary. Unsupported, Unbound, Malformed,
// Missing, UnknownScope and ExcludedNamespace count input rows. The two
// NotApplicable counters are annotations, not additional dispositions.
// ShapeConflictingKeys is the subset of conflicting keys for which an admitted
// row shares its key with a known, unsupported request shape.
type Counts struct {
	ShapeConflictingKeys                                                              int
	Inputs, Unbound, Malformed, Missing, Unsupported, UnknownScope, ExcludedNamespace int
	TargetNotApplicable, ResponseNotApplicable                                        int
	Records, Requests, Replays, ConflictingKeys                                       int
}

// Batch returns only unambiguous admitted records. No individual rejects or
// conflicting keys, bodies, digests, or parse diagnostics are returned.
type Batch struct {
	Records []Record
	Counts  Counts
}

var ErrInvalidBinding = errors.New("invalid audit metadata binding")

const maxEventBytes = 256 << 10

// InputDisposition identifies records that may participate in a trusted
// source's collision accounting without exposing rejected metadata.
type InputDisposition uint8

const (
	Unkeyed InputDisposition = iota
	Admitted
	ScopeBlocked
	ShapeBlocked
)

// Classify uses the same field allowlist and rules as Normalize. For blocked
// inputs it exposes only the key and request time to the trusted intake ledger.
func Classify(binding Binding, input Input) (Record, InputDisposition, Counts, error) {
	if !validBinding(binding) {
		return Record{}, Unkeyed, Counts{}, ErrInvalidBinding
	}
	counts := Counts{Inputs: 1}
	if input.Envelope.Origin != binding.Origin || input.Envelope.Version != 1 {
		counts.Unbound++
		return Record{}, Unkeyed, counts, nil
	}
	r, status := normalizeEvent(binding, input, &counts)
	return r, ledgerDisposition(status), counts, nil
}

func ledgerDisposition(status disposition) InputDisposition {
	switch status {
	case included:
		return Admitted
	case unusableScope:
		return ScopeBlocked
	case unsupportedShape:
		return ShapeBlocked
	default:
		return Unkeyed
	}
}

var (
	identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)
	namespace  = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	label      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	objectName = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
)

type candidate struct {
	record        Record
	copies        int
	conflict      bool
	blocked       bool
	shapeConflict bool
}

// Normalize resolves collisions before exposing any record. Its counters and
// deduplication apply to this batch only and are not permission-scoped.
func Normalize(binding Binding, inputs []Input) (Batch, error) {
	result := Batch{Records: []Record{}}
	if !validBinding(binding) {
		return result, ErrInvalidBinding
	}
	counts := &result.Counts
	counts.Inputs = len(inputs)
	keys := make(map[RecordKey]candidate)
	for _, input := range inputs {
		if input.Envelope.Origin != binding.Origin || input.Envelope.Version != 1 {
			counts.Unbound++
			continue
		}
		record, status := normalizeEvent(binding, input, counts)
		if status == skipped {
			continue
		}
		prior := keys[record.Key]
		switch status {
		case unsupportedShape:
			prior.shapeConflict = true
		case unusableScope:
			prior.blocked = true
		case included:
			if prior.copies == 0 {
				prior.record = record
			} else if prior.record != record {
				prior.conflict = true
			}
			prior.copies++
		}
		keys[record.Key] = prior
	}
	requests := make(map[RequestKey]struct{})
	for _, item := range keys {
		if item.copies == 0 {
			continue
		}
		if item.conflict || item.blocked || item.shapeConflict {
			counts.ConflictingKeys++
			if item.shapeConflict {
				counts.ShapeConflictingKeys++
			}
			continue
		}
		counts.Replays += item.copies - 1
		result.Records = append(result.Records, item.record)
		requests[item.record.Key.Request] = struct{}{}
	}
	slices.SortFunc(result.Records, func(a, b Record) int {
		if byID := cmp.Compare(a.Key.Request.AuditID, b.Key.Request.AuditID); byID != 0 {
			return byID
		}
		return cmp.Compare(stageRank(a.Key.Stage), stageRank(b.Key.Stage))
	})
	counts.Records = len(result.Records)
	counts.Requests = len(requests)
	return result, nil
}

func validBinding(binding Binding) bool {
	return identifier.MatchString(binding.Origin.Tenant) && identifier.MatchString(binding.Origin.Source) &&
		identifier.MatchString(binding.Origin.Cluster) && len(binding.Stages) > 0 && len(binding.Namespaces) > 0 &&
		!slices.ContainsFunc(binding.Stages, func(stage Stage) bool { return stageRank(stage) == 0 }) &&
		!slices.ContainsFunc(binding.Namespaces, func(ns string) bool { return !namespace.MatchString(ns) })
}

func stageRank(stage Stage) int {
	switch stage {
	case RequestReceived:
		return 1
	case ResponseStarted:
		return 2
	case ResponseComplete:
		return 3
	case Panic:
		return 4
	default:
		return 0
	}
}

type disposition uint8

const (
	skipped disposition = iota
	included
	unusableScope
	unsupportedShape
)

func normalizeEvent(binding Binding, input Input, counts *Counts) (Record, disposition) {
	var record Record
	var level, kind, apiVersion string
	var target, response, user bool
	if len(input.Event) > maxEventBytes || !utf8.Valid(input.Event) {
		counts.Malformed++
		return Record{}, skipped
	}
	decoder := json.NewDecoder(bytes.NewReader(input.Event))
	decoder.UseNumber()
	valid := readObject(decoder, map[string]func() bool{
		"apiVersion":               func() bool { return readValue(decoder, &apiVersion) },
		"kind":                     func() bool { return readValue(decoder, &kind) },
		"level":                    func() bool { return readValue(decoder, &level) },
		"auditID":                  func() bool { return readValue(decoder, &record.Key.Request.AuditID) },
		"stage":                    func() bool { return readValue(decoder, &record.Key.Stage) },
		"verb":                     func() bool { return readValue(decoder, &record.Verb) },
		"requestReceivedTimestamp": func() bool { return readValue(decoder, &record.RequestAt) },
		"stageTimestamp":           func() bool { return readValue(decoder, &record.StageAt) },
		"objectRef": func() bool {
			target = true
			return readObject(decoder, map[string]func() bool{
				"namespace":   func() bool { return readValue(decoder, &record.Target.Namespace) },
				"apiGroup":    func() bool { return readValue(decoder, &record.Target.APIGroup) },
				"apiVersion":  func() bool { return readValue(decoder, &record.Target.APIVersion) },
				"resource":    func() bool { return readValue(decoder, &record.Target.Resource) },
				"subresource": func() bool { return readValue(decoder, &record.Target.Subresource) },
				"name":        func() bool { return readValue(decoder, &record.Target.Name) },
			})
		},
		"responseStatus": func() bool {
			return readObject(decoder, map[string]func() bool{
				"code": func() bool { response = true; return readValue(decoder, &record.ResponseCode) },
			})
		},
		"user": func() bool {
			if !binding.IncludeSubject {
				return skipValue(decoder)
			}
			return readObject(decoder, map[string]func() bool{
				"username": func() bool { user = true; return readValue(decoder, &record.Subject) },
			})
		},
	})
	_, tail := decoder.Token()
	if !valid || tail != io.EOF || !validRecordSyntax(record, response) {
		counts.Malformed++
		return Record{}, skipped
	}
	if apiVersion == "" || kind == "" || level == "" {
		counts.Missing++
		return Record{}, skipped
	}
	knownEvent := apiVersion == "audit.k8s.io/v1" && kind == "Event" && (level == "Metadata" || level == "Request" || level == "RequestResponse")
	return classifyRecord(binding, input.Shape, input.Namespace, record, counts, knownEvent, target, response, user)
}

func classifyRecord(binding Binding, shape Shape, namespaceAttribution string, record Record, counts *Counts, knownEvent, target, response, user bool) (Record, disposition) {
	if record.Key.Request.AuditID == "" || record.Key.Stage == "" ||
		record.Verb == "" || record.RequestAt.IsZero() || record.StageAt.IsZero() || (binding.IncludeSubject && (!user || record.Subject == "")) {
		counts.Missing++
		return Record{}, skipped
	}
	if shape == ListRequest || shape == NonResource {
		counts.TargetNotApplicable++
	}
	if record.Key.Stage == RequestReceived {
		counts.ResponseNotApplicable++
		record.ResponseCode = 0
	}
	if !knownEvent || !slices.Contains(binding.Stages, record.Key.Stage) {
		counts.Unsupported++
		return Record{}, skipped
	}
	record.Key.Request.Origin = binding.Origin
	if shape == ListRequest || shape == NonResource || shape == ClusterResource {
		counts.Unsupported++
		return Record{Key: record.Key, RequestAt: record.RequestAt.UTC(), StageAt: record.StageAt.UTC()}, unsupportedShape
	}
	if shape != NamespacedResource {
		counts.UnknownScope++
		return Record{Key: record.Key, RequestAt: record.RequestAt.UTC(), StageAt: record.StageAt.UTC()}, unusableScope
	}
	if !target || record.Target.Resource == "" || record.Target.APIVersion == "" ||
		((record.Key.Stage == ResponseStarted || record.Key.Stage == ResponseComplete) && !response) {
		counts.Missing++
		return Record{Key: record.Key, RequestAt: record.RequestAt.UTC(), StageAt: record.StageAt.UTC()}, unusableScope
	}
	if !namespace.MatchString(namespaceAttribution) || namespaceAttribution != record.Target.Namespace {
		counts.UnknownScope++
		return Record{Key: record.Key, RequestAt: record.RequestAt.UTC(), StageAt: record.StageAt.UTC()}, unusableScope
	}
	if !slices.Contains(binding.Namespaces, record.Target.Namespace) {
		counts.ExcludedNamespace++
		return Record{Key: record.Key, RequestAt: record.RequestAt.UTC(), StageAt: record.StageAt.UTC()}, unusableScope
	}
	record.RequestAt = record.RequestAt.UTC()
	record.StageAt = record.StageAt.UTC()
	return record, included
}

func validRecordSyntax(record Record, response bool) bool {
	return optionalMatch(identifier, record.Key.Request.AuditID) && optionalMatch(identifier, string(record.Key.Stage)) &&
		optionalMatch(label, record.Verb) && optionalMatch(namespace, record.Target.Namespace) &&
		optionalMatch(objectName, record.Target.APIGroup) && optionalMatch(label, record.Target.APIVersion) &&
		optionalMatch(label, record.Target.Resource) && optionalMatch(label, record.Target.Subresource) && optionalMatch(objectName, record.Target.Name) &&
		len(record.Subject) <= 256 && strings.TrimSpace(record.Subject) == record.Subject && strings.IndexFunc(record.Subject, unicode.IsControl) == -1 &&
		(!response || (record.ResponseCode >= 100 && record.ResponseCode <= 599)) &&
		validTime(record.RequestAt) && validTime(record.StageAt)
}

func validTime(t time.Time) bool {
	year := t.UTC().Year()
	return year >= 1 && year <= 9999
}

func optionalMatch(pattern *regexp.Regexp, value string) bool {
	return value == "" || pattern.MatchString(value)
}

func readValue[T any](decoder *json.Decoder, value *T) bool {
	// Decode rejects type mismatches. Reject null rather than treating it as
	// an empty Go string, numeric zero, or a time that was simply omitted.
	var parsed *T
	if err := decoder.Decode(&parsed); err != nil || parsed == nil {
		return false
	}
	*value = *parsed
	return true
}

func readObject(decoder *json.Decoder, allowed map[string]func() bool) bool {
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return false
	}
	seen := make(map[string]bool, len(allowed))
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return false
		}
		if parse, ok := allowed[key.(string)]; ok {
			if seen[key.(string)] || !parse() {
				return false
			}
			seen[key.(string)] = true
		} else if !skipValue(decoder) {
			return false
		}
	}
	end, err := decoder.Token()
	return err == nil && end == json.Delim('}')
}

func skipValue(decoder *json.Decoder) bool {
	depth := 0
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		switch token {
		case json.Delim('{'), json.Delim('['):
			depth++
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
		if depth == 0 {
			return true
		}
	}
}
