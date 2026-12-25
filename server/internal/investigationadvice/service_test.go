package investigationadvice

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	ai "github.com/yangguangdijia/xingshu-matrix/server/internal/auditinvestigation"
	am "github.com/yangguangdijia/xingshu-matrix/server/internal/auditmetadata"
	iv "github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
)

var (
	reader = iv.Reader{Tenant: "tenant-private", Subject: "private-reader"}
	a      = iv.Scope{Tenant: reader.Tenant, ID: "private-scope-a"}
	b      = iv.Scope{Tenant: reader.Tenant, ID: "private-scope-b"}
)

func synthetic(t *testing.T, who iv.Reader, includeOther bool, code int, observedAt ...string) Snapshot {
	t.Helper()
	first := "2026-02-03T10:01:19Z"
	if len(observedAt) != 0 {
		first = observedAt[0]
	}
	out := Snapshot{Reader: who, Versions: Versions{1, 1, 1, 1, 1}, ReadScopes: []iv.Scope{a, b}, AdviceScopes: []iv.Scope{a}}
	var mappings []ai.Mapping
	var batches []ai.SourceBatch
	var refs []ai.Ref
	for i, sc := range []iv.Scope{a, a, b} {
		if i == 2 && !includeOther {
			continue
		}
		domain := ai.Domain{Origin: am.Origin{Tenant: sc.Tenant, Source: sc.ID, Cluster: "private-cluster"}, Namespace: sc.ID}
		if i != 1 {
			mappings = append(mappings, ai.Mapping{Domain: domain, ScopeID: sc.ID, Stages: []am.Stage{am.ResponseComplete}})
		}
		id := []string{"private-id-one", "private-id-two", "private-id-three"}[i]
		c := 200
		if i == 0 {
			c = 404
		}
		if i == 2 {
			c = code
		}
		if i == 0 && len(observedAt) > 1 {
			c, _ = strconv.Atoi(observedAt[1])
		}
		body, err := json.Marshal(map[string]any{
			"apiVersion": "audit.k8s.io/v1", "kind": "Event", "level": "Metadata", "auditID": id, "stage": "ResponseComplete", "verb": "get",
			"requestReceivedTimestamp": "2026-02-03T10:00:00Z", "stageTimestamp": []string{first, "2026-02-03T10:02:18Z", "2026-02-03T10:33:29Z"}[i],
			"objectRef":      map[string]string{"namespace": sc.ID, "resource": "pods", "apiVersion": "v1", "name": "private-object"},
			"responseStatus": map[string]int{"code": c}, "requestObject": map[string]string{"body": "private-payload"},
		})
		if err != nil {
			t.Fatal(err)
		}
		batches = append(batches, ai.SourceBatch{Domain: domain, Rows: []am.Input{{Envelope: am.Envelope{Origin: domain.Origin, Version: 1}, Shape: am.NamespacedResource, Namespace: domain.Namespace, Event: body}}})
		refs = append(refs, ai.Ref{Domain: domain, AuditID: id, Stage: am.ResponseComplete})
	}
	data, _, err := ai.Prepare(mappings, batches)
	if err != nil {
		t.Fatal(err)
	}
	out.Dataset = data
	if len(refs) == 3 {
		out.Relations = []ai.Relation{{Owner: refs[0].Domain, Verified: true, From: refs[0], To: refs[1], Basis: []ai.Ref{refs[2]}, RuleVersion: 1, Reason: iv.ReasonSharedObservation}}
	}
	return out
}

func recorded(in Input) []Item {
	if len(in.Evidence) == 0 {
		return nil
	}
	items := []Item{{Kind: Fact, Code: Recorded, References: []Ref{in.Evidence[0].Ref}},
		{Kind: Suggestion, Code: ManualReview, References: []Ref{in.Evidence[0].Ref}},
		{Kind: Unknown, Code: CauseUnconfirmed, References: []Ref{in.Evidence[0].Ref}}}
	for _, evidence := range in.Evidence {
		if evidence.Signal == iv.SignalNeedsReview {
			items = append(items, Item{Kind: Inference, Code: PossibleFollowUp, References: []Ref{evidence.Ref}})
			break
		}
	}
	return items
}
func readFixed(s Snapshot) Source {
	return func(context.Context, iv.Reader) (Snapshot, error) { return s, nil }
}

func TestAdviceFiltersAuditProjectionAndHiddenRelations(t *testing.T) {
	quiet := synthetic(t, reader, false, 0)
	hidden := synthetic(t, reader, true, 500)
	var modelInputs []Input
	adapter := func(_ context.Context, in Input) ([]Item, error) {
		modelInputs = append(modelInputs, in)
		return recorded(in), nil
	}
	for _, snapshot := range []Snapshot{quiet, hidden} {
		svc := New(readFixed(snapshot), adapter)
		handle, res, err := svc.Generate(context.Background(), reader)
		if err != nil || handle == "" || len(res.Items) != 4 || len(res.Evidence.Evidence) != 2 || len(res.Evidence.Relations) != 0 {
			t.Fatalf("wrong local result: %#v / %v", res, err)
		}
		encoded, _ := json.Marshal(res)
		if strings.Contains(string(encoded), "private") || strings.Contains(string(encoded), "scope_index") || strings.Contains(string(encoded), "500") {
			t.Fatalf("nonminimal result: %s", encoded)
		}
	}
	if !reflect.DeepEqual(modelInputs[0], modelInputs[1]) {
		t.Fatal("hidden input changed local advice payload")
	}
	hidden.AdviceScopes = []iv.Scope{a, b}
	svc := New(readFixed(hidden), func(_ context.Context, in Input) ([]Item, error) {
		if len(in.Relations) != 1 || len(in.Relations[0].Basis) != 1 || len(in.Evidence) != 3 {
			t.Fatalf("missing visible relation proof: %#v", in)
		}
		return []Item{{Kind: Fact, Code: SupportedRelation, References: []Ref{in.Relations[0].Ref}}}, nil
	})
	if _, _, err := svc.Generate(context.Background(), reader); err != nil {
		t.Fatal(err)
	}
}

func TestAdviceChecksFactGroundingAndDoesNotChangeManualView(t *testing.T) {
	snap := synthetic(t, reader, true, 500)
	ctx := context.Background()
	grants := func(context.Context, iv.Reader, iv.Scope) (bool, error) { return true, nil }
	prior, err := snap.Dataset.Project(ctx, reader, grants, snap.Relations, iv.PageRequest{})
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Adapter{
		func(context.Context, Input) ([]Item, error) { return nil, errors.New("private adapter detail") },
		func(context.Context, Input) ([]Item, error) {
			return []Item{{Kind: Fact, Code: Recorded, References: []Ref{"nonexistent"}}}, nil
		},
		func(_ context.Context, in Input) ([]Item, error) {
			return []Item{{Kind: Fact, Code: ReviewSignal, References: []Ref{in.Evidence[0].Ref}}}, nil
		},
		func(_ context.Context, in Input) ([]Item, error) {
			return []Item{{Kind: Fact, Code: "unverified free text", References: []Ref{in.Evidence[0].Ref}}}, nil
		},
		func(_ context.Context, in Input) ([]Item, error) {
			return []Item{{Kind: Suggestion, Code: ManualReview, References: []Ref{in.Evidence[0].Ref, in.Evidence[0].Ref}}}, nil
		},
	} {
		svc := New(readFixed(snap), bad)
		h, result, err := svc.Generate(ctx, reader)
		if !errors.Is(err, ErrUnavailable) || h != "" || !reflect.DeepEqual(result, Result{}) {
			t.Fatalf("invalid advice escaped: %q %#v %v", h, result, err)
		}
	}
	after, err := snap.Dataset.Project(ctx, reader, grants, snap.Relations, iv.PageRequest{})
	if err != nil || !reflect.DeepEqual(prior, after) {
		t.Fatalf("manual view changed: %v", err)
	}
}

func TestAdviceRechecksDeliveryDownloadAndAllVersions(t *testing.T) {
	ctx := context.Background()
	snap := synthetic(t, reader, false, 0)
	original := snap
	revoke := New(func(context.Context, iv.Reader) (Snapshot, error) { return snap, nil }, func(_ context.Context, in Input) ([]Item, error) { snap.AdviceScopes = nil; return recorded(in), nil })
	if h, res, err := revoke.Generate(ctx, reader); !errors.Is(err, ErrUnavailable) || h != "" || len(res.Items) > 0 {
		t.Fatalf("revoked during generation: %q %#v %v", h, res, err)
	}
	snap = original
	svc := New(func(_ context.Context, who iv.Reader) (Snapshot, error) {
		current := snap
		current.Reader = who
		return current, nil
	}, func(_ context.Context, in Input) ([]Item, error) { return recorded(in), nil })
	h, res, err := svc.Generate(ctx, reader)
	if err != nil || len(res.Items) == 0 {
		t.Fatalf("generation failed: %v", err)
	}
	for _, other := range []iv.Reader{{Tenant: reader.Tenant, Subject: "other"}, {Tenant: "another-tenant", Subject: reader.Subject}} {
		if got, err := svc.Get(ctx, other, h); !errors.Is(err, ErrUnavailable) || len(got.Items) > 0 {
			t.Fatalf("foreign handle resolved: %#v %v", got, err)
		}
	}
	for _, change := range []func(*Snapshot){
		func(s *Snapshot) { s.Versions.Permission++ }, func(s *Snapshot) { s.Versions.Policy++ }, func(s *Snapshot) { s.Versions.Projection++ },
		func(s *Snapshot) { s.Versions.Model++ }, func(s *Snapshot) { s.Versions.Rules++ }, func(s *Snapshot) { s.AdviceScopes = nil },
	} {
		snap = original
		fresh, _, err := svc.Generate(ctx, reader)
		if err != nil {
			t.Fatal(err)
		}
		change(&snap)
		if got, err := svc.Get(ctx, reader, fresh); !errors.Is(err, ErrUnavailable) || len(got.Items) > 0 {
			t.Fatalf("stale handle resolved: %#v %v", got, err)
		}
	}
	snap = original
	h, _, err = svc.Generate(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	expanded := synthetic(t, reader, true, 500)
	expanded.AdviceScopes = []iv.Scope{a, b}
	snap = expanded
	if _, err := svc.Get(ctx, reader, h); !errors.Is(err, ErrUnavailable) {
		t.Fatal("changed visible facts not caught despite unchanged versions")
	}
	snap = original
	h, prior, err := svc.Generate(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	snap = synthetic(t, reader, false, 0, "2026-02-03T10:01:58Z")
	_, refreshed, err := svc.Generate(ctx, reader)
	if err != nil || !reflect.DeepEqual(prior, refreshed) {
		t.Fatalf("fixture must produce the same minimized payload: %v", err)
	}
	if _, err := svc.Get(ctx, reader, h); !errors.Is(err, ErrUnavailable) {
		t.Fatal("exact visible projection changed within a minute but the old handle resolved")
	}
}

func TestAdviceConcurrentIsolationAndCopying(t *testing.T) {
	type ctxKey string
	ctx := context.WithValue(context.Background(), ctxKey("private"), "must not reach adapter")
	snap := synthetic(t, reader, false, 0)
	var output []Item
	svc := New(readFixed(snap), func(modelCtx context.Context, in Input) ([]Item, error) {
		if modelCtx.Value(ctxKey("private")) != nil {
			t.Fatal("incoming context leaked")
		}
		output = recorded(in)
		in.Evidence[0].Signal = "tampered"
		return output, nil
	})
	h, res, err := svc.Generate(ctx, reader)
	if err != nil || len(output) == 0 || len(res.Items) == 0 || len(res.Evidence.Evidence) == 0 {
		t.Fatalf("missing advice: %v", err)
	}
	output[0].References[0] = "tampered"
	res.Items[0].References[0] = "tampered"
	res.Evidence.Evidence[0].Signal = "tampered"
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := svc.Get(ctx, reader, h)
			if err != nil || got.Evidence.Evidence[0].Signal != iv.SignalObserved || got.Items[0].References[0] != got.Evidence.Evidence[0].Ref {
				t.Errorf("caller mutation escaped: %#v %v", got, err)
				return
			}
			got.Items[0].References[0] = "edited"
		}()
	}
	wg.Wait()
}
