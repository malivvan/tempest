package backup

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/malivvan/tempest/store/queues"
)

// openSchedulerQueue opens a job queue over a fresh database for the scheduler
// tests.
func openSchedulerQueue(t *testing.T) *queues.Store {
	t.Helper()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "sched.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store, err := queues.Open(context.Background(), db, queues.Config{Root: [][]byte{[]byte("queues")}})
	if err != nil {
		t.Fatalf("queues.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestSchedulerStopsOnCancel pins the queue-backed lifecycle: Start registers the
// job, the job runs, and cancelling the context returns from Start.
func TestSchedulerStopsOnCancel(t *testing.T) {
	queue := openSchedulerQueue(t)
	sc := NewScheduler(nil, 20*time.Millisecond, DefaultPolicy)
	sc.Queue = queue

	ran := make(chan struct{}, 1)
	sc.run = func(context.Context) error {
		select {
		case ran <- struct{}{}:
		default:
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc.Start(ctx)
	}()

	select {
	case <-ran:
	case <-time.After(3 * time.Second):
		t.Fatal("the scheduled job never ran")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after the context was cancelled")
	}
}

// TestSchedulerTickerWithoutQueue pins the in-process path: without a queue the
// scheduler still runs the job on its own ticker and stops on cancel.
func TestSchedulerTickerWithoutQueue(t *testing.T) {
	sc := NewScheduler(nil, 10*time.Millisecond, DefaultPolicy)
	if sc.Queue != nil {
		t.Fatal("a fresh scheduler must not be queue-backed")
	}

	ran := make(chan struct{}, 1)
	sc.run = func(context.Context) error {
		select {
		case ran <- struct{}{}:
		default:
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc.Start(ctx)
	}()

	select {
	case <-ran:
	case <-time.After(3 * time.Second):
		t.Fatal("the ticker never fired")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after the context was cancelled")
	}
}

// TestSchedulerQueueSurvivesRestart pins the durable part: the schedule a
// scheduler registers is still there for the next one.
func TestSchedulerQueueSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	queue := openSchedulerQueue(t)

	first := NewScheduler(nil, time.Hour, DefaultPolicy)
	first.Queue = queue
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		first.Start(runCtx)
	}()

	// Start registers the job before it enters its loop; wait for the record.
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := queue.State(ctx, "backup.snapshot"); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the schedule was not persisted")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done

	state, err := queue.State(ctx, "backup.snapshot")
	if err != nil {
		t.Fatalf("State: %v", err)
	}
	if state.Interval != int64(time.Hour) {
		t.Fatalf("interval = %d, want %d", state.Interval, int64(time.Hour))
	}
	if state.NextDue.IsZero() {
		t.Fatal("the schedule was not persisted with a next due instant")
	}
}
