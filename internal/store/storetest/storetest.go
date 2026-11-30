// Package storetest is a conformance suite for store.Store. Every
// implementation runs the same tests, so the in-memory store used by the demos
// and the Postgres store used in production promise the same things: a claim
// is exclusive while its lease holds, an expired lease can be reclaimed, every
// committed step renews the lease, and a worker whose claim was taken over is
// fenced off from writing.
package storetest

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ethan-adams/loupe/internal/run"
	"github.com/ethan-adams/loupe/internal/store"
)

// Harness adapts one store implementation to the suite.
type Harness struct {
	// New returns an empty store, cleaned up by the test.
	New func(t *testing.T) store.Store
	// Lease is the lease the suite claims with. Short for a real database.
	Lease time.Duration
	// Advance moves time forward by d as the store sees it: a fake clock for
	// the memory store, a real sleep for Postgres.
	Advance func(t *testing.T, d time.Duration)
}

// Run runs the whole suite against h.
func Run(t *testing.T, h Harness) {
	t.Run("ClaimOnEmptyQueueReturnsNil", func(t *testing.T) { claimEmpty(t, h) })
	t.Run("ClaimIsExclusiveWhileLeaseHolds", func(t *testing.T) { claimExclusive(t, h) })
	t.Run("CommittedStepRenewsLease", func(t *testing.T) { stepRenewsLease(t, h) })
	t.Run("ExpiredLeaseIsReclaimedAndStaleWorkerIsFenced", func(t *testing.T) { reclaimAndFence(t, h) })
	t.Run("ConcurrentClaimsNeverShareARun", func(t *testing.T) { concurrentClaims(t, h) })
	t.Run("UnknownRunIsNotFound", func(t *testing.T) { notFound(t, h) })
}

func claimEmpty(t *testing.T, h Harness) {
	ctx := context.Background()
	st := h.New(t)
	r, err := st.Claim(ctx, "A", h.Lease)
	if err != nil || r != nil {
		t.Fatalf("claim on empty queue: got %v, %v; want nil, nil", r, err)
	}
}

func claimExclusive(t *testing.T, h Harness) {
	ctx := context.Background()
	st := h.New(t)
	id := enqueue(t, st)

	a := mustClaim(t, st, "A", h.Lease)
	if a.ID != id || a.Status != run.StatusRunning {
		t.Fatalf("claim A: got %s %s, want %s running", a.ID, a.Status, id)
	}
	if b, err := st.Claim(ctx, "B", h.Lease); err != nil || b != nil {
		t.Fatalf("claim B while A holds the lease: got %v, %v; want nil, nil", b, err)
	}
}

func stepRenewsLease(t *testing.T, h Harness) {
	ctx := context.Background()
	st := h.New(t)
	enqueue(t, st)
	a := mustClaim(t, st, "A", h.Lease)

	// Commit a step part way through the lease, then move past the original
	// expiry. The step pushed the lease forward, so the run is still A's.
	h.Advance(t, h.Lease*6/10)
	if err := st.AppendStep(ctx, a.ID, a.Fence, step(1, "A")); err != nil {
		t.Fatalf("append: %v", err)
	}
	h.Advance(t, h.Lease*6/10)
	if b, err := st.Claim(ctx, "B", h.Lease); err != nil || b != nil {
		t.Fatalf("claim B after A renewed: got %v, %v; want nil, nil", b, err)
	}
}

func reclaimAndFence(t *testing.T, h Harness) {
	ctx := context.Background()
	st := h.New(t)
	id := enqueue(t, st)

	a := mustClaim(t, st, "A", h.Lease)
	if err := st.AppendStep(ctx, id, a.Fence, step(1, "A")); err != nil {
		t.Fatalf("A append step 1: %v", err)
	}

	// A stalls past its lease. B reclaims the same run with its steps loaded.
	h.Advance(t, h.Lease+h.Lease/2)
	b := mustClaim(t, st, "B", h.Lease)
	if b.ID != id {
		t.Fatalf("B reclaimed %s, want %s", b.ID, id)
	}
	if b.Fence <= a.Fence {
		t.Fatalf("B fence %d is not newer than A fence %d", b.Fence, a.Fence)
	}
	if len(b.Steps) != 1 || b.Steps[0].Thought != "A" {
		t.Fatalf("B should load A's committed step, got %+v", b.Steps)
	}

	// A wakes up and tries to keep going. Both writes are rejected.
	if err := st.AppendStep(ctx, id, a.Fence, step(2, "A")); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("stale A append: got %v, want ErrLeaseLost", err)
	}
	if err := st.Complete(ctx, id, a.Fence, run.StatusFailed, "zombie"); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("stale A complete: got %v, want ErrLeaseLost", err)
	}

	// B finishes the run, and B's work is what is stored.
	if err := st.AppendStep(ctx, id, b.Fence, step(2, "B")); err != nil {
		t.Fatalf("B append step 2: %v", err)
	}
	if err := st.Complete(ctx, id, b.Fence, run.StatusSucceeded, ""); err != nil {
		t.Fatalf("B complete: %v", err)
	}
	got, err := st.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != run.StatusSucceeded || got.Error != "" {
		t.Fatalf("final run: status %s error %q, want succeeded with no error", got.Status, got.Error)
	}
	if len(got.Steps) != 2 || got.Steps[1].Thought != "B" {
		t.Fatalf("final steps: %+v, want A's step 1 then B's step 2", got.Steps)
	}

	// A completed run cannot be completed again, even by its last owner, and
	// is never claimed again.
	if err := st.Complete(ctx, id, b.Fence, run.StatusFailed, "again"); !errors.Is(err, store.ErrLeaseLost) {
		t.Fatalf("second complete: got %v, want ErrLeaseLost", err)
	}
	h.Advance(t, h.Lease+h.Lease/2)
	if c, err := st.Claim(ctx, "C", h.Lease); err != nil || c != nil {
		t.Fatalf("claim after completion: got %v, %v; want nil, nil", c, err)
	}
}

func concurrentClaims(t *testing.T, h Harness) {
	ctx := context.Background()
	st := h.New(t)
	const runs, workers = 20, 8
	for i := 0; i < runs; i++ {
		enqueue(t, st)
	}

	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				r, err := st.Claim(ctx, "w", time.Minute)
				if err != nil {
					t.Errorf("claim: %v", err)
					return
				}
				if r == nil {
					return
				}
				mu.Lock()
				seen[r.ID]++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()

	if len(seen) != runs {
		t.Fatalf("claimed %d distinct runs, want %d", len(seen), runs)
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("run %s was claimed %d times, want 1", id, n)
		}
	}
}

func notFound(t *testing.T, h Harness) {
	ctx := context.Background()
	st := h.New(t)
	if _, err := st.Get(ctx, "nope"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("get: got %v, want ErrNotFound", err)
	}
	if err := st.AppendStep(ctx, "nope", 1, step(1, "x")); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("append: got %v, want ErrNotFound", err)
	}
	if err := st.Complete(ctx, "nope", 1, run.StatusFailed, ""); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("complete: got %v, want ErrNotFound", err)
	}
}

func enqueue(t *testing.T, st store.Store) string {
	t.Helper()
	id, err := st.Enqueue(context.Background(), "task")
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	return id
}

func mustClaim(t *testing.T, st store.Store, worker string, lease time.Duration) *run.Run {
	t.Helper()
	r, err := st.Claim(context.Background(), worker, lease)
	if err != nil || r == nil {
		t.Fatalf("claim %s: got %v, %v", worker, r, err)
	}
	return r
}

func step(id int, thought string) run.Step {
	now := time.Now()
	return run.Step{ID: id, Kind: run.StepThink, Thought: thought, StartedAt: now, EndedAt: now}
}
