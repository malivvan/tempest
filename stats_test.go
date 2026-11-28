package tempest

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

type statsDoc struct {
	ID   string `db:"id"`
	Body string
}

func openStatsStore(t *testing.T, quota Quota) *Store {
	t.Helper()
	store, err := Open(context.Background(), filepath.Join(t.TempDir(), "stats.db"), 0o600, &Options{
		Password:   "stats-password",
		Plaintext:  true,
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
