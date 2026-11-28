package backup

import (
	"context"
	"log"
	"time"

	"github.com/malivvan/tempest/store/queues"
)

// Scheduler drives periodic snapshots + retention for one Snapshotter.
//
// Without a Queue it is a plain in-process ticker. With a Queue the schedule
// becomes durable: Start registers the job on the queue and drives RunDue, so
// several processes sharing the database run each interval exactly once (the
// lease decides which), and a restart resumes the schedule instead of
// forgetting it.
type Scheduler struct {
	snap     *Snapshotter
	interval time.Duration
	policy   Policy

	// Queue makes the schedule durable. Nil keeps the in-process ticker.
	Queue *queues.Store
	// JobName is the queue job name; empty means "backup.snapshot".
	JobName string

	// run is the work the job executes. It defaults to RunOnce and exists so a
	// test can drive Start without a snapshotter.
	run func(ctx context.Context) error

	// OnCreated, when set, is invoked (best-effort — its result is not
	// checked, and a panic-free caller is the caller's responsibility) after
	// each scheduled snapshot succeeds. Lets callers (e.g. cmd/server's
	// webhooks wiring) observe snapshot creation without this package
	// importing services/webhooks — same decoupling pattern as
	// auth.Store.sensitiveActionHook.
	OnCreated func(idx *Index)
}

// NewScheduler builds a scheduler that snapshots every interval and applies the
// retention policy after each run. interval <= 0 defaults to 24h; a zero policy
// defaults to DefaultPolicy.
func NewScheduler(snap *Snapshotter, interval time.Duration, policy Policy) *Scheduler {
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	if policy.KeepDaily == 0 && policy.KeepWeekly == 0 {
		policy = DefaultPolicy
	}
	return &Scheduler{snap: snap, interval: interval, policy: policy}
}

// RunOnce takes one scheduled snapshot and prunes. It is exported so it can be
// unit-tested and triggered manually.
func (sc *Scheduler) RunOnce(ctx context.Context) error {
	idx, err := sc.snap.Create(ctx, KindScheduled, "")
	if err != nil {
		return err
	}
	log.Printf("[snapshot] scheduled snapshot %s created (objects=%d added=%dB)", idx.ID, idx.ObjectCount, idx.BlobBytesAdded)
	if sc.OnCreated != nil {
		sc.OnCreated(idx)
	}
	pr, err := sc.snap.Prune(ctx, sc.policy)
	if err != nil {
		return err
	}
	log.Printf("[snapshot] retention: kept=%d pruned=%d blobs_deleted=%d reclaimed=%dB",
		len(pr.Kept), len(pr.Pruned), pr.BlobsDeleted, pr.BytesReclaimed)
	return nil
}

// Start runs the scheduler loop until ctx is cancelled. Without a Queue it does
// not snapshot immediately (the first run follows one interval); with a Queue the
// job is due at registration and the loop drives RunDue until cancellation.
func (sc *Scheduler) Start(ctx context.Context) {
	run := sc.run
	if run == nil {
		run = sc.RunOnce
	}
	if sc.Queue == nil {
		ticker := time.NewTicker(sc.interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := run(ctx); err != nil {
					log.Printf("[snapshot] scheduled run failed: %v", err)
				}
			}
		}
	}

	name := sc.JobName
	if name == "" {
		name = "backup.snapshot"
	}
	if err := sc.Queue.Register(ctx, queues.JobSpec{Name: name, Interval: sc.interval, Handler: run}); err != nil {
		log.Printf("[snapshot] register job %q: %v", name, err)
		return
	}
	// The queue owns the interval; the loop only decides how often it looks for
	// a due job.
	tick := sc.interval / 4
	if tick < 10*time.Millisecond {
		tick = 10 * time.Millisecond
	}
	ticker := time.NewTicker(tick)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, err := sc.Queue.RunDue(ctx, time.Now()); err != nil && ctx.Err() == nil {
				log.Printf("[snapshot] scheduled run failed: %v", err)
			}
		}
	}
}
