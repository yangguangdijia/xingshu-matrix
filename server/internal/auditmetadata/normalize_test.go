package auditmetadata

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

var origin = Origin{"tenant-fixture", "source-fixture", "cluster-fixture"}

func binding() Binding {
	return Binding{Origin: origin, Stages: []Stage{RequestReceived, ResponseComplete}, Namespaces: []string{"red", "blue"}}
}

func event(id string, stage Stage, namespace string, code int) map[string]any {
	m := map[string]any{
		"apiVersion": "audit.k8s.io/v1", "kind": "Event", "level": "Metadata", "auditID": id,
		"stage": stage, "verb": "get", "user": map[string]any{"username": "fixture-reader"},
		"requestURI": "/api/v1/namespaces/red/pods/sample", "requestReceivedTimestamp": "2026-01-02T10:00:00.000000Z",
		"stageTimestamp": "2026-01-02T10:00:00.000000Z",
		"objectRef":      map[string]any{"resource": "pods", "namespace": namespace, "name": "sample", "apiVersion": "v1"},
	}
	if stage != RequestReceived {
		m["stageTimestamp"] = "2026-01-02T10:00:01.000000Z"
	}
	if code != 0 {
		m["responseStatus"] = map[string]any{"code": code}
	}
	return m
}

func input(t *testing.T, shape Shape, m map[string]any) Input {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var trustedNamespace string
	if shape == NamespacedResource {
		if ref, ok := m["objectRef"].(map[string]any); ok {
			trustedNamespace, _ = ref["namespace"].(string)
		}
	}
	return Input{Envelope: Envelope{origin, 1}, Shape: shape, Namespace: trustedNamespace, Event: raw}
}

func normalize(t *testing.T, policy Binding, rows ...Input) Batch {
	t.Helper()
	got, err := Normalize(policy, rows)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestNormalizeCountsRecordsRequestsAndReplays(t *testing.T) {
	first := input(t, NamespacedResource, event("same-request", RequestReceived, "red", 0))
	late := input(t, NamespacedResource, event("same-request", ResponseComplete, "red", 200))
	other := input(t, NamespacedResource, event("other-request", ResponseComplete, "blue", 404))
	replay := event("same-request", ResponseComplete, "red", 200)
	replay["stageTimestamp"] = "2026-01-02T12:00:01.000000+02:00"
	rows := []Input{late, input(t, NamespacedResource, replay), other, first}
	got := normalize(t, binding(), rows...)
	want := Counts{Inputs: 4, Records: 3, Requests: 2, Replays: 1, ResponseNotApplicable: 1}
	if got.Counts != want || len(got.Records) != want.Records {
		t.Fatalf("deduplication or request counts: %+v", got.Counts)
	}
	a, b, c := got.Records[0], got.Records[1], got.Records[2]
	if a.Target.Namespace != "blue" || a.ResponseCode != 404 || b.Target.Namespace != "red" || b.Key.Stage != RequestReceived ||
		b.Key.Request != c.Key.Request || c.ResponseCode != 200 || c.Key.Request.Origin != origin {
		t.Fatalf("unexpected records: %+v", got.Records)
	}
	slices.Reverse(rows)
	if reordered := normalize(t, binding(), rows...); !reflect.DeepEqual(reordered, got) {
		t.Fatalf("reordering changed an offline batch: %+v vs %+v", got, reordered)
	}
}

func TestNormalizeQuarantinesConflictingKeys(t *testing.T) {
	a := input(t, NamespacedResource, event("sample-a", ResponseComplete, "red", 200))
	b := input(t, NamespacedResource, event("sample-a", ResponseComplete, "red", 202))
	first := input(t, NamespacedResource, event("sample-a", RequestReceived, "red", 0))
	outside := input(t, NamespacedResource, event("sample-a", ResponseComplete, "unapproved", 200))
	unknown := input(t, Unknown, event("sample-a", ResponseComplete, "red", 200))
	for _, rows := range [][]Input{{a, a, b, first, b}, {b, first, b, a, a}, {outside, first, a}, {a, first, outside}, {unknown, first, a}} {
		got := normalize(t, binding(), rows...)
		if got.Counts.ConflictingKeys != 1 || got.Counts.Records != 1 || got.Counts.Requests != 1 || got.Counts.Replays != 0 ||
			len(got.Records) != 1 || got.Records[0].Key.Stage != RequestReceived {
			t.Fatalf("conflicted key counted or returned: %+v", got)
		}
	}
	all := normalize(t, binding(), a, b)
	if all.Counts.Requests != 0 || all.Counts.Records != 0 || len(all.Records) != 0 {
		t.Fatalf("sole conflicting record leaked: %+v", all)
	}
}

func TestNormalizeUnsupportedShapeConflictsOnlyWithinTrustedRecordKey(t *testing.T) {
	admitted := input(t, NamespacedResource, event("same-request", ResponseComplete, "red", 200))
	earlier := input(t, NamespacedResource, event("same-request", RequestReceived, "red", 0))
	for _, tc := range []struct {
		name          string
		shape         Shape
		notApplicable int
	}{
		{"list", ListRequest, 1}, {"non-resource", NonResource, 1}, {"cluster-resource", ClusterResource, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := event("same-request", ResponseComplete, "", 200)
			switch tc.shape {
			case ListRequest:
				delete(payload, "objectRef")
				payload["verb"] = "list"
				payload["requestURI"] = "/api/v1/pods"
			case NonResource:
				delete(payload, "objectRef")
				payload["requestURI"] = "/version"
			case ClusterResource:
				payload["objectRef"] = map[string]any{"resource": "nodes", "name": "example-node", "apiVersion": "v1"}
				payload["requestURI"] = "/api/v1/nodes/example-node"
			}
			excluded := input(t, tc.shape, payload)
			want := Counts{Inputs: 3, Unsupported: 1, TargetNotApplicable: tc.notApplicable, ResponseNotApplicable: 1,
				ConflictingKeys: 1, ShapeConflictingKeys: 1, Records: 1, Requests: 1}
			for _, rows := range [][]Input{{admitted, earlier, excluded}, {excluded, earlier, admitted}} {
				got := normalize(t, binding(), rows...)
				if got.Counts != want || len(got.Records) != 1 || got.Records[0].Key.Stage != RequestReceived {
					t.Fatalf("in-scope stage collision was not isolated: %+v, want %+v", got.Counts, want)
				}
			}
			got := normalize(t, binding(), earlier, excluded)
			if got.Counts.ConflictingKeys != 0 || got.Counts.ShapeConflictingKeys != 0 || got.Counts.Unsupported != 1 || got.Counts.Records != 1 {
				t.Fatalf("different stage must only be classified: %+v", got.Counts)
			}
			unbound := excluded
			unbound.Envelope.Origin.Source = "unbound-source"
			payload["apiVersion"] = "audit.k8s.io/v2"
			future := input(t, tc.shape, payload)
			payload["apiVersion"] = "audit.k8s.io/v1"
			payload["stage"] = "ResponseStarted"
			unselectedStage := input(t, tc.shape, payload)
			got = normalize(t, binding(), admitted, future, unselectedStage, unbound)
			if got.Counts.ConflictingKeys != 0 || got.Counts.ShapeConflictingKeys != 0 || got.Counts.Unbound != 1 ||
				got.Counts.Unsupported != 2 || got.Counts.Records != 1 {
				t.Fatalf("untrusted or unselected input changed an admitted record: %+v", got.Counts)
			}
		})
	}
}

func TestNormalizeAdmissionAndApplicability(t *testing.T) {
	list := event("list", RequestReceived, "", 0)
	delete(list, "objectRef")
	list["verb"] = "list"
	non := event("non", ResponseComplete, "", 200)
	delete(non, "objectRef")
	non["requestURI"] = "/version"
	missing := event("missing", ResponseComplete, "red", 0)
	noTarget := event("no-target", RequestReceived, "red", 0)
	delete(noTarget, "objectRef")
	malformed := event("malformed", ResponseComplete, "red", 200)
	malformed["stageTimestamp"] = "bad timestamp"
	future := event("future", Stage("FutureStage"), "red", 200)
	badStage := event("bad-stage", "unknown stage name", "red", 200)
	rows := []Input{
		input(t, ListRequest, list), input(t, NonResource, non), input(t, ClusterResource, event("cluster", ResponseComplete, "", 200)),
		input(t, NamespacedResource, missing), input(t, NamespacedResource, noTarget), input(t, NamespacedResource, malformed),
		input(t, NamespacedResource, event("unclassified", RequestReceived, "", 0)),
		input(t, Unknown, event("unknown-shape", ResponseComplete, "red", 200)),
		input(t, NamespacedResource, event("outside", ResponseComplete, "yellow", 200)),
		input(t, NamespacedResource, event("early", ResponseStarted, "red", 200)), input(t, NamespacedResource, future),
		input(t, NamespacedResource, badStage),
	}
	want := Counts{Inputs: 12, Malformed: 2, Missing: 2, Unsupported: 5, UnknownScope: 2, ExcludedNamespace: 1, TargetNotApplicable: 2, ResponseNotApplicable: 3}
	if got := normalize(t, binding(), rows...); got.Counts != want || len(got.Records) != 0 {
		t.Fatalf("misclassified safely excluded events: %+v, want %+v", got, want)
	}
	policy := binding()
	policy.Stages = []Stage{ResponseStarted}
	if got := normalize(t, policy, rows[9]); got.Counts.Records != 1 || got.Records[0].Key.Stage != ResponseStarted {
		t.Fatalf("configured response stage not admitted: %+v", got)
	}
}

func TestNormalizeSourceBindingAndBodyMinimization(t *testing.T) {
	body, otherBody := "fixture-private-body", "fixture-other-private-body"
	m := event("approved-id", ResponseComplete, "red", 200)
	m["level"] = "RequestResponse"
	m["requestObject"] = map[string]any{"data": body}
	m["responseObject"] = []string{body}
	m["tenant"] = body
	m["annotations"] = map[string]any{"ordinary": body}
	m["requestURI"] = "/version?unused=" + body
	m["sourceIPs"] = []string{"192.0.2.1"}
	m["user"] = map[string]any{"username": "fixture-reader", "groups": []string{body}, "extra": map[string][]string{"extra": {body}}}
	m["responseStatus"] = map[string]any{"code": 200, "message": body}
	good := input(t, NamespacedResource, m)
	m["requestObject"] = []string{otherBody}
	m["responseStatus"] = map[string]any{"code": 200, "message": otherBody}
	replay := input(t, NamespacedResource, m)
	bad := []Input{good, good, good, good}
	bad[0].Envelope.Origin.Tenant = "other-tenant"
	bad[1].Envelope.Origin.Source = "other-source"
	bad[2].Envelope.Origin.Cluster = "other-cluster"
	bad[3].Envelope.Version = 2
	for i := range bad {
		bad[i].Event = []byte("not JSON")
	}
	got := normalize(t, binding(), append(bad, good, replay)...)
	if got.Counts != (Counts{Inputs: 6, Unbound: 4, Records: 1, Requests: 1, Replays: 1}) || len(got.Records) != 1 {
		t.Fatalf("binding or normalized replay failed: %+v", got.Counts)
	}
	if got.Records[0].Subject != "" || got.Records[0].Key.Request.Origin != origin {
		t.Fatalf("subject or origin policy not enforced: %+v", got.Records[0])
	}
	policy := binding()
	policy.IncludeSubject = true
	allowed := normalize(t, policy, good)
	wire, err := json.Marshal(allowed)
	if err != nil || len(allowed.Records) != 1 || allowed.Records[0].Subject != "fixture-reader" {
		t.Fatalf("approved subject missing: %v, %v", allowed, err)
	}
	for _, forbidden := range []string{body, otherBody, origin.Tenant, origin.Source, origin.Cluster, "approved-id", "192.0.2.1"} {
		if strings.Contains(string(wire), forbidden) {
			t.Fatalf("unapproved output field %q", forbidden)
		}
	}
	invalid := binding()
	invalid.Namespaces = []string{"*"}
	if got, err := Normalize(invalid, []Input{good}); !errors.Is(err, ErrInvalidBinding) || len(got.Records) != 0 {
		t.Fatalf("invalid configuration did not fail closed: %+v, %v", got, err)
	}
}

func TestNormalizeTrustedScopeMustMatchAndPanicStatusOptional(t *testing.T) {
	payload := event("approved", ResponseComplete, "red", 200)
	approved := input(t, NamespacedResource, payload)
	absent := approved
	absent.Namespace = ""
	mismatch := approved
	mismatch.Namespace = "blue"
	for _, row := range []Input{absent, mismatch} {
		if got := normalize(t, binding(), row); got.Counts.UnknownScope != 1 || len(got.Records) != 0 {
			t.Fatalf("event text alone cannot establish scope: %+v", got)
		}
	}
	policy := binding()
	policy.Stages = []Stage{Panic}
	row := input(t, NamespacedResource, event("panic-observation", Panic, "red", 0))
	got := normalize(t, policy, row)
	if got.Counts.Records != 1 || got.Records[0].Key.Stage != Panic || got.Records[0].ResponseCode != 0 {
		t.Fatalf("panic without a response code was not eligible: %+v", got)
	}
}

func TestNormalizeRejectsAmbiguousApprovedFields(t *testing.T) {
	plain := input(t, NamespacedResource, event("key", RequestReceived, "red", 0))
	variants := []string{
		strings.Replace(string(plain.Event), `"namespace":"red"`, `"namespace":"blue","namespace":"red"`, 1),
		strings.Replace(string(plain.Event), `"auditID":"key"`, `"auditID":"other","auditID":"key"`, 1),
		string(plain.Event) + `{}`,
	}
	for _, raw := range variants {
		row := plain
		row.Event = []byte(raw)
		if got := normalize(t, binding(), row); got.Counts.Malformed != 1 || len(got.Records) != 0 {
			t.Fatalf("ambiguous approved fields were not rejected: %+v", got.Counts)
		}
	}
}
