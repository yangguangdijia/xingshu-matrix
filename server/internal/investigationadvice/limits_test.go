package investigationadvice

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	iv "github.com/yangguangdijia/xingshu-matrix/server/internal/investigation"
)

func TestAdviceDeniesIncompleteAuthorityAndOversizeOutput(t *testing.T) {
	ctx := context.Background()
	base := synthetic(t, reader, true, 500)
	for _, change := range []func(*Snapshot){
		func(s *Snapshot) { s.ReadScopes = []iv.Scope{b} },
		func(s *Snapshot) { s.Reader.Subject = "someone-else" },
		func(s *Snapshot) { s.Versions.Policy = 0 },
		func(s *Snapshot) { s.AdviceScopes = make([]iv.Scope, maxScopes+1) },
	} {
		snap := base
		change(&snap)
		svc := New(readFixed(snap), func(context.Context, Input) ([]Item, error) {
			t.Error("adapter invoked without complete authority")
			return nil, nil
		})
		if h, got, err := svc.Generate(ctx, reader); !errors.Is(err, ErrUnavailable) || h != "" || len(got.Items) != 0 {
			t.Fatalf("invalid authority returned advice: %v", err)
		}
	}
	svc := New(readFixed(base), func(_ context.Context, in Input) ([]Item, error) {
		items := make([]Item, maxItems+1)
		for i := range items {
			items[i] = Item{Kind: Fact, Code: Recorded, References: []Ref{in.Evidence[0].Ref}}
		}
		return items, nil
	})
	if h, got, err := svc.Generate(ctx, reader); !errors.Is(err, ErrUnavailable) || h != "" || len(got.Items) != 0 {
		t.Fatalf("oversized output returned advice: %v", err)
	}
}

func TestAdviceGenerationLimitAndAdapterCancellation(t *testing.T) {
	snap := synthetic(t, reader, false, 0)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	entered := make(chan struct{}, maxGenerators+1)
	var calls atomic.Int32
	svc := New(readFixed(snap), func(adapterCtx context.Context, in Input) ([]Item, error) {
		calls.Add(1)
		entered <- struct{}{}
		<-adapterCtx.Done()
		return recorded(in), nil
	})
	for i := 0; i < maxGenerators; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			if h, got, err := svc.Generate(ctx, reader); !errors.Is(err, ErrUnavailable) || h != "" || len(got.Items) != 0 {
				t.Errorf("canceled generation returned advice: %v", err)
			}
		}()
	}
	for i := 0; i < maxGenerators; i++ {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("adapters did not enter before deadline")
		}
	}
	if h, got, err := svc.Generate(ctx, reader); !errors.Is(err, ErrUnavailable) || h != "" || len(got.Items) != 0 || calls.Load() != maxGenerators {
		t.Fatalf("generation was not bounded: %d calls, %v", calls.Load(), err)
	}
	cancel()
}
