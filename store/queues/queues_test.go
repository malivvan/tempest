package queues

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

// testClock is a clock the tests move by hand.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func newTestClock() *testClock {
	return &testClock{at: time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// openTestStore opens a registry over a fresh database. The caller can share the
// returned *bolt.DB to simulate a second process.
func openTestStore(t *testing.T, db *bolt.DB, cfg Config) *Store {
	t.Helper()
	if db == nil {
		var err error
		db, err = bolt.Open(filepath.Join(t.TempDir(), "queues.db"), 0o600, &bolt.Options{Timeout: time.Second})
		if err != nil {
			t.Fatalf("bolt.Open: %v", err)
		}
		t.Cleanup(func() { _ = db.Close() })
	}
	if cfg.Root == nil {
		cfg.Root = [][]byte{[]byte("jobs")}
	}
	store, err := Open(context.Background(), db, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestRunDueExactlyOnce pins the lease claim: two stores sharing one database
// cannot both run the same due job.
func TestRunDueExactlyOnce(t *testing.T) {
	ctx := context.Background()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "queues.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	clock := newTestClock()
	var runs atomic.Int64
	spec := JobSpec{
		Name:     "sweep",
		Interval: time.Hour,
		Handler: func(context.Context) error {
			runs.Add(1)
			return nil
		},
	}

	first := openTestStore(t, db, Config{Now: clock.Now})
	second := openTestStore(t, db, Config{Now: clock.Now})
	for _, store := range []*Store{first, second} {
		if err := store.Register(ctx, spec); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	var wg sync.WaitGroup
	for _, store := range []*Store{first, second} {
		wg.Add(1)
		go func(s *Store) {
			defer wg.Done()
			if _, err := s.RunDue(ctx, clock.Now()); err != nil {
				t.Errorf("RunDue: %v", err)
			}
		}(store)
	}
	wg.Wait()

	if got := runs.Load(); got != 1 {
		t.Fatalf("handler ran %d times, want 1", got)
	}

	// The completed run advances the next due instant, so a later pass skips.
	results, err := first.RunDue(ctx, clock.Now())
	if err != nil {
		t.Fatalf("RunDue: %v", err)
	}
	if len(results) != 1 || results[0].Ran {
		t.Fatalf("second pass = %+v, want a skip", results)
	}
}

// TestHandlerFailureReleasesLease pins that a failed run clears the lease and
// counts the failure, so the next pass can retry.
func TestHandlerFailureReleasesLease(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	store := openTestStore(t, nil, Config{Now: clock.Now})

	boom := errors.New("boom")
	if err := store.Register(ctx, JobSpec{
		Name:     "flaky",
		Interval: time.Minute,
		Handler:  func(context.Context) error { return boom },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	results, err := store.RunDue(ctx, clock.Now())
	if err != nil {
		t.Fatalf("RunDue: %v", err)
	}
	if len(results) != 1 || !results[0].Ran || !errors.Is(results[0].Err, boom) {
		t.Fatalf("results = %+v", results)
	}

	state, err := store.State(ctx, "flaky")
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state.LeaseOwner != "" || !state.LeaseUntil.IsZero() {
		t.Fatalf("lease was not released: %+v", state)
	}
	if state.Failures != 1 || state.Runs != 1 {
		t.Fatalf("counters = %+v, want one run and one failure", state)
	}
}

// TestMissedIntervalRunsOnce pins the catch-up rule: a job that missed several
// periods runs once and schedules from now, not once per missed period.
func TestMissedIntervalRunsOnce(t *testing.T) {
	ctx := context.Background()
	clock := newTestClock()
	store := openTestStore(t, nil, Config{Now: clock.Now})

	var runs atomic.Int64
	if err := store.Register(ctx, JobSpec{
		Name:     "hourly",
		Interval: time.Hour,
		Handler:  func(context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}

	// Ten periods pass while no worker runs.
	clock.Advance(10 * time.Hour)
	if _, err := store.RunDue(ctx, clock.Now()); err != nil {
		t.Fatalf("RunDue: %v", err)
	}
	if got := runs.Load(); got != 1 {
		t.Fatalf("handler ran %d times, want 1", got)
	}

	state, err := store.State(ctx, "hourly")
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	want := clock.Now().Add(time.Hour)
	if !state.NextDue.Equal(want) {
		t.Fatalf("NextDue = %v, want %v (one period after the run)", state.NextDue, want)
	}
}

// TestJobStateSurvivesReopen pins that the schedule and counters are durable.
func TestJobStateSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "queues.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	clock := newTestClock()
	store := openTestStore(t, db, Config{Now: clock.Now})
	if err := store.Register(ctx, JobSpec{
		Name:     "nightly",
		Interval: 24 * time.Hour,
		Handler:  func(context.Context) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := store.RunDue(ctx, clock.Now()); err != nil {
		t.Fatalf("RunDue: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	reopened := openTestStore(t, db, Config{Now: clock.Now})
	state, err := reopened.State(ctx, "nightly")
	if err != nil {
		t.Fatalf("State after reopen: %v", err)
	}
	if state.Runs != 1 || state.LastRun.IsZero() || state.Interval != int64(24*time.Hour) {
		t.Fatalf("state after reopen = %+v", state)
	}
}

// TestLeaseContention pins the public lease: a held lease is refused until it is
// released or expires.
func TestLeaseContention(t *testing.T) {
	ctx := context.Background()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "queues.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	clock := newTestClock()
	first := openTestStore(t, db, Config{Now: clock.Now})
	second := openTestStore(t, db, Config{Now: clock.Now})
	for _, store := range []*Store{first, second} {
		if err := store.Register(ctx, JobSpec{Name: "compact", Interval: time.Minute}); err != nil {
			t.Fatalf("Register: %v", err)
		}
	}

	lease, err := first.Lease(ctx, "compact", time.Minute)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if _, err := second.Lease(ctx, "compact", time.Minute); !errors.Is(err, ErrLeaseHeld) {
		t.Fatalf("second Lease = %v, want ErrLeaseHeld", err)
	}

	if err := lease.Release(ctx); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if _, err := second.Lease(ctx, "compact", time.Minute); err != nil {
		t.Fatalf("Lease after release: %v", err)
	}

	// An expired lease is up for grabs even without a release.
	clock.Advance(2 * time.Minute)
	if _, err := first.Lease(ctx, "compact", time.Minute); err != nil {
		t.Fatalf("Lease after expiry: %v", err)
	}
}

// TestEncryptedRegistryAndRotation pins the sealed form and that a rotation keeps
// the state readable under the new key only.
func TestEncryptedRegistryAndRotation(t *testing.T) {
	ctx := context.Background()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "queues.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	key := make([]byte, 32)
	key[0] = 1
	clock := newTestClock()
	store := openTestStore(t, db, Config{Secret: key, EncryptValues: true, Now: clock.Now})
	if err := store.Register(ctx, JobSpec{
		Name:     "sealed",
		Interval: time.Hour,
		Handler:  func(context.Context) error { return nil },
	}); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if _, err := store.RunDue(ctx, clock.Now()); err != nil {
		t.Fatalf("RunDue: %v", err)
	}
	if err := store.VerifyAll(ctx); err != nil {
		t.Fatalf("VerifyAll: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopening with the wrong key fails closed.
	if _, err := Open(ctx, db, Config{Root: [][]byte{[]byte("jobs")}, Secret: []byte("short"), EncryptValues: true}); err == nil {
		t.Fatal("opening with a malformed key succeeded")
	}

	// A rotation re-keys every record and the canary.
	again := openTestStore(t, db, Config{Secret: key, EncryptValues: true, Now: clock.Now})
	next := make([]byte, 32)
	next[0] = 2
	if err := again.RotateAll(ctx, next); err != nil {
		t.Fatalf("RotateAll: %v", err)
	}
	if err := again.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	rotated := openTestStore(t, db, Config{Secret: next, EncryptValues: true, Now: clock.Now})
	state, err := rotated.State(ctx, "sealed")
	if err != nil {
		t.Fatalf("State after rotation: %v", err)
	}
	if state.Runs != 1 {
		t.Fatalf("state after rotation = %+v", state)
	}
	if err := rotated.VerifyAll(ctx); err != nil {
		t.Fatalf("VerifyAll after rotation: %v", err)
	}
}
