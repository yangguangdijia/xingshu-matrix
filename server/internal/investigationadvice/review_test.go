package investigationadvice

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	ai "github.com/yangguangdijia/xingshu-matrix/server/internal/auditinvestigation"
	iv "github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
)

func TestAdviceCanceledAndTransientReadsPreserveHandle(t *testing.T) {
	ctx := context.Background()
	snap := synthetic(t, reader, false, 0)
	type key struct{}
	var healthyReads int
	entered := make(chan struct{})
	release := make(chan struct{})
	svc := New(func(request context.Context, _ iv.Reader) (Snapshot, error) {
		switch request.Value(key{}) {
		case "cancel":
			close(entered)
			<-release
			return snap, request.Err()
		case "fail":
			return Snapshot{}, errors.New("temporary source failure")
		}
		healthyReads++
		return snap, nil
	}, func(_ context.Context, in Input) ([]Item, error) { return recorded(in), nil })
	handle, _, err := svc.Generate(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	canceled, cancel := context.WithCancel(context.WithValue(ctx, key{}, "cancel"))
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := svc.Get(canceled, reader, handle); done <- err }()
	<-entered
	if _, err = svc.Get(ctx, reader, handle); err != nil {
		t.Fatal(err)
	}
	cancel()
	close(release)
	if err = <-done; !errors.Is(err, ErrUnavailable) {
		t.Fatalf("canceled read: %v", err)
	}
	if _, err = svc.Get(ctx, reader, handle); err != nil {
		t.Fatalf("cancellation deleted handle: %v", err)
	}
	if _, err = svc.Get(context.WithValue(ctx, key{}, "fail"), reader, handle); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("temporary failure: %v", err)
	}
	if _, err = svc.Get(ctx, reader, handle); err != nil || healthyReads != 5 {
		t.Fatalf("retry skipped source or handle was lost: %d %v", healthyReads, err)
	}
	snap.AdviceScopes = nil
	if _, err = svc.Get(ctx, reader, handle); !errors.Is(err, ErrUnavailable) {
		t.Fatal("revoked handle resolved")
	}
}

func TestAdviceReviewResolvesExactObservationsAndRelation(t *testing.T) {
	ctx := context.Background()
	snap := synthetic(t, reader, true, 500, "2026-02-03T10:02:18Z", "200")
	snap.AdviceScopes = []iv.Scope{a, b}
	var inputs []Input
	svc := New(func(context.Context, iv.Reader) (Snapshot, error) { return snap, nil }, func(_ context.Context, in Input) ([]Item, error) {
		inputs = append(inputs, in)
		out := []Item{{Kind: Fact, Code: Recorded, References: []Ref{in.Evidence[0].Ref, in.Evidence[1].Ref}}}
		if len(in.Relations) > 0 {
			out = append(out, Item{Kind: Fact, Code: SupportedRelation, References: []Ref{in.Relations[0].Ref}})
		}
		return out, nil
	})
	h, res, err := svc.Generate(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	one, two := res.Evidence.Evidence[0], res.Evidence.Evidence[1]
	if one.Minute != two.Minute || one.Signal != two.Signal {
		t.Fatal("fixture rows must be indistinguishable except alias")
	}
	e1, err := svc.Resolve(ctx, reader, h, one.Ref)
	if err != nil {
		t.Fatal(err)
	}
	e2, err := svc.Resolve(ctx, reader, h, two.Ref)
	if err != nil {
		t.Fatal(err)
	}
	original := snap.Relations[0]
	if e1.Record == nil || e2.Record == nil || *e1.Record != original.From || *e2.Record != original.To {
		t.Fatalf("wrong exact stages: %#v / %#v", e1, e2)
	}
	resolved, err := svc.Resolve(ctx, reader, h, res.Evidence.Relations[0].Ref)
	if err != nil || len(resolved.Relations) != 1 || !reflect.DeepEqual(resolved.Relations[0], original) {
		t.Fatalf("wrong relation or proof: %#v %v", resolved, err)
	}
	resolved.Relations[0].Basis[0] = ai.Ref{}
	again, err := svc.Resolve(ctx, reader, h, res.Evidence.Relations[0].Ref)
	if err != nil || !reflect.DeepEqual(again.Relations[0], original) {
		t.Fatalf("mutable proof leaked: %#v %v", again, err)
	}
	for _, value := range []any{res, inputs[0], resolved, e1} {
		encoded, _ := json.Marshal(value)
		if strings.Contains(string(encoded), "private") {
			t.Fatalf("internal provenance serialized: %s", encoded)
		}
	}
	if _, err = svc.Resolve(ctx, iv.Reader{Tenant: reader.Tenant, Subject: "different"}, h, one.Ref); !errors.Is(err, ErrUnavailable) {
		t.Fatal("another subject resolved alias")
	}
	saved := snap
	snap.AdviceScopes = []iv.Scope{a}
	if _, err = svc.Resolve(ctx, reader, h, one.Ref); !errors.Is(err, ErrUnavailable) {
		t.Fatal("revocation retained old proof")
	}
	snap = saved
	h, _, err = svc.Generate(ctx, reader)
	if err != nil {
		t.Fatal(err)
	}
	snap.Versions.Rules++
	if _, err = svc.Resolve(ctx, reader, h, one.Ref); !errors.Is(err, ErrUnavailable) {
		t.Fatal("old version resolved alias")
	}
}
