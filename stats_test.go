package tempest

import (
	"context"
	"errors"
	"github.com/malivvan/tempest/internal"
	"path/filepath"
	"testing"

	"github.com/malivvan/tempest/internal/testify/require"
	bolt "go.etcd.io/bbolt"
)

type statsDoc struct {
	ID   string `tempest:"id"`
	Body string
}

func openStatsStore(t *testing.T, quota Quota) *Store {
	t.Helper()
	store, err := Open(context.Background(), filepath.Join(t.TempDir(), "stats.db"), 0o600, &Options{
		Password:   "stats-password",
		Ledger:     LedgerNone,
		Encrypt:    EncryptNone,
		KDFTime:    FastKDFTime,
		KDFMemory:  FastKDFMemory,
		KDFThreads: FastKDFThreads,
		Quota:      quota,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func TestStatsReportsPerStoreUsage(t *testing.T) {
	store := openStatsStore(t, Quota{})
	ctx := context.Background()
	require.NoError(t, store.Record().Save(ctx, &statsDoc{ID: "a", Body: "hello"}))

	stats, err := store.Stats(ctx)
	require.NoError(t, err)
	require.NotEmpty(t, stats.Path)
	require.Positive(t, stats.Bytes)
	usage, ok := stats.Stores["record"]
	require.True(t, ok)
	require.Positive(t, usage.Keys)
	require.Positive(t, usage.Bytes)
}

func TestQuotaCheck(t *testing.T) {
	store := openStatsStore(t, Quota{MaxBytes: map[string]int64{"record": 1}})
	ctx := context.Background()
	require.NoError(t, store.Record().Save(ctx, &statsDoc{ID: "a", Body: "hello"}))
	require.ErrorIs(t, store.CheckQuota(ctx), ErrQuotaExceeded)

	store.SetQuota(Quota{MaxBytes: map[string]int64{"record": 1 << 30}})
	require.NoError(t, store.CheckQuota(ctx))

	store.SetQuota(Quota{})
	require.NoError(t, store.CheckQuota(ctx))
}

func TestStatsClosedAndCanceled(t *testing.T) {
	store := openStatsStore(t, Quota{})
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := store.Stats(canceled)
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, store.Close())
	_, err = store.Stats(context.Background())
	require.ErrorIs(t, err, ErrClosed)
	require.ErrorIs(t, store.CheckQuota(context.Background()), ErrClosed)
}

func TestStatsNoQuotaIsNil(t *testing.T) {
	store := openStatsStore(t, Quota{})
	require.NoError(t, store.CheckQuota(context.Background()))
}

func TestQuotaEnforcedBeforeCommit(t *testing.T) {
	store := openStatsStore(t, Quota{MaxBytes: map[string]int64{"record": 1}, Enforce: true})
	ctx := context.Background()

	// The write that would cross the limit rolls back instead of publishing.
	err := store.WriteTransaction(ctx, func(tx *Tx) error {
		return tx.Record().Save(ctx, &statsDoc{ID: "a", Body: "hello"})
	})
	require.ErrorIs(t, err, ErrQuotaExceeded)

	// Nothing from the rolled-back transaction is visible.
	var docs []statsDoc
	require.NoError(t, store.Record().All(ctx, &docs))
	require.Empty(t, docs)

	// A generous quota lets the same write through.
	store.SetQuota(Quota{MaxBytes: map[string]int64{"record": 1 << 30}, Enforce: true})
	require.NoError(t, store.WriteTransaction(ctx, func(tx *Tx) error {
		return tx.Record().Save(ctx, &statsDoc{ID: "a", Body: "hello"})
	}))
	require.NoError(t, store.Record().All(ctx, &docs))
	require.Len(t, docs, 1)
}

func TestQuotaNotEnforcedByDefault(t *testing.T) {
	// A quota without Enforce keeps reporting only, so today's writes are
	// unaffected.
	store := openStatsStore(t, Quota{MaxBytes: map[string]int64{"record": 1}})
	ctx := context.Background()
	require.NoError(t, store.WriteTransaction(ctx, func(tx *Tx) error {
		return tx.Record().Save(ctx, &statsDoc{ID: "a", Body: "hello"})
	}))
	require.ErrorIs(t, store.CheckQuota(ctx), ErrQuotaExceeded)
}

func TestQuotaEnforcedConcurrently(t *testing.T) {
	store := openStatsStore(t, Quota{MaxBytes: map[string]int64{"record": 4096}, Enforce: true})
	ctx := context.Background()

	const writers = 4
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		go func(i int) {
			for j := 0; j < 20; j++ {
				err := store.WriteTransaction(ctx, func(tx *Tx) error {
					return tx.Record().Save(ctx, &statsDoc{ID: string(rune('a'+i)) + string(rune('a'+j)), Body: "body"})
				})
				if errors.Is(err, ErrQuotaExceeded) {
					// The limit is reached; the store must stay readable and
					// every later write must fail the same way.
					if cerr := store.CheckQuota(ctx); !errors.Is(cerr, ErrQuotaExceeded) && cerr != nil {
						errs <- cerr
						return
					}
					continue
				}
				if err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}(i)
	}
	for i := 0; i < writers; i++ {
		require.NoError(t, <-errs)
	}
}

func TestQuotaErrorNamesFirstStore(t *testing.T) {
	store := openStatsStore(t, Quota{
		MaxBytes: map[string]int64{"record": 1, "vector": 1},
		Enforce:  true,
	})
	err := store.WriteTransaction(context.Background(), func(tx *Tx) error {
		return tx.Record().Save(context.Background(), &statsDoc{ID: "a", Body: "hello"})
	})
	require.ErrorIs(t, err, ErrQuotaExceeded)
	// The limit list is sorted, so the error is deterministic.
	require.Contains(t, err.Error(), "record uses")
}

// countBucketKeys walks a bucket tree and counts every stored key, so the test
// does not trust the same bbolt statistic the implementation reads.
func countBucketKeys(b *bolt.Bucket) int64 {
	var n int64
	c := b.Cursor()
	for k, v := c.First(); k != nil; k, v = c.Next() {
		// Every key counts, including the name of a nested bucket.
		n++
		if v == nil {
			n += countBucketKeys(b.Bucket(k))
		}
	}
	return n
}

func TestStatsMatchesFullWalk(t *testing.T) {
	store := openStatsStore(t, Quota{})
	ctx := context.Background()
	for i := 0; i < 25; i++ {
		require.NoError(t, store.Record().Save(ctx, &statsDoc{ID: string(rune('a' + i)), Body: "body"}))
	}

	stats, err := store.Stats(ctx)
	require.NoError(t, err)

	var walked int64
	require.NoError(t, store.bs.View(func(tx *bolt.Tx) error {
		walked = countBucketKeys(tx.Bucket([]byte(internal.RECORD)))
		return nil
	}))
	require.Equal(t, walked, stats.Stores[internal.RECORD].Keys)
	require.Positive(t, stats.Stores[internal.RECORD].Bytes)
	require.Positive(t, stats.Bytes)
}

func TestStatsConcurrentSafe(t *testing.T) {
	store := openStatsStore(t, Quota{})
	ctx := context.Background()

	done := make(chan error, 2)
	go func() {
		for i := 0; i < 20; i++ {
			if err := store.Record().Save(ctx, &statsDoc{ID: string(rune('a' + i)), Body: "body"}); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	go func() {
		for i := 0; i < 20; i++ {
			stats, err := store.Stats(ctx)
			if err != nil {
				done <- err
				return
			}
			if stats == nil || stats.Path == "" {
				done <- errors.New("empty stats")
				return
			}
			if err := store.CheckQuota(ctx); err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	require.NoError(t, <-done)
	require.NoError(t, <-done)
}

func TestStatsIncludesLogAndLedger(t *testing.T) {
	store, err := Open(context.Background(), filepath.Join(t.TempDir(), "ledger.db"), 0o600, &Options{
		Password:   "ledger-password",
		Encrypt:    EncryptNone,
		KDFTime:    FastKDFTime,
		KDFMemory:  FastKDFMemory,
		KDFThreads: FastKDFThreads,
		Ledger:     LedgerAll,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	ctx := context.Background()
	require.NoError(t, store.Record().Save(ctx, &statsDoc{ID: "a", Body: "hello"}))

	stats, err := store.Stats(ctx)
	require.NoError(t, err)
	ledgerUsage, ok := stats.Stores[internal.LEDGER]
	require.True(t, ok, "stats must include the ledger log")
	require.Positive(t, ledgerUsage.Keys)

	// The ledger store is a quota target like any other.
	store.SetQuota(Quota{MaxBytes: map[string]int64{internal.LEDGER: 1}})
	require.ErrorIs(t, store.CheckQuota(ctx), ErrQuotaExceeded)
}
