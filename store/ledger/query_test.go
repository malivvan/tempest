package ledger

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

func ledgerFixture(t *testing.T) (*bolt.DB, *Recorder, ed25519.PublicKey, [3]time.Time) {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "ledger.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	rec := NewRecorder(bdb, priv, "test", "default")
	t0 := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	t2 := t1.Add(time.Hour)
	require.NoError(t, rec.Record(Entry{Store: StoreRecord, Op: "put", Entity: "a", At: t0}))
	require.NoError(t, rec.Record(Entry{Store: StoreRecord, Op: "put", Entity: "b", At: t1}))
	require.NoError(t, rec.Record(Entry{Store: StoreRecord, Op: "delete", Entity: "a", At: t2}))
	return bdb, rec, pub, [3]time.Time{t0, t1, t2}
}

func TestQueryEventsFilters(t *testing.T) {
	bdb, _, _, times := ledgerFixture(t)
	ctx := context.Background()

	all, err := QueryEvents(ctx, bdb, EventFilter{}, 0)
	require.NoError(t, err)
	require.Len(t, all, 3)

	entity, err := QueryEvents(ctx, bdb, EventFilter{Entity: "a"}, 0)
	require.NoError(t, err)
	require.Len(t, entity, 2)

	since, err := QueryEvents(ctx, bdb, EventFilter{Since: times[1]}, 0)
	require.NoError(t, err)
	require.Len(t, since, 2)

	limited, err := QueryEvents(ctx, bdb, EventFilter{}, 1)
	require.NoError(t, err)
	require.Len(t, limited, 1)
}

func TestExportEvents(t *testing.T) {
	_, rec, _, _ := ledgerFixture(t)
	var buf bytes.Buffer
	n, err := rec.Export(context.Background(), &buf, 1)
	require.NoError(t, err)
	require.Equal(t, 2, n)

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	require.Len(t, lines, 2)
	var ev Event
	require.NoError(t, json.Unmarshal(lines[0], &ev))
	require.Equal(t, uint64(1), ev.Seq)
	require.Equal(t, "b", ev.Entity)
}

func TestPruneKeepsVerifiableTail(t *testing.T) {
	bdb, rec, pub, times := ledgerFixture(t)
	ctx := context.Background()

	removed, err := rec.Prune(ctx, times[1])
	require.NoError(t, err)
	require.Equal(t, 1, removed)

	result, err := Verify(bdb, func(id ed25519.PublicKey, schema string) bool { return bytes.Equal(id, pub) })
	require.NoError(t, err)
	require.Equal(t, uint64(3), result.Count)

	remaining, err := QueryEvents(ctx, bdb, EventFilter{}, 0)
	require.NoError(t, err)
	require.Len(t, remaining, 2)
	require.Equal(t, uint64(1), remaining[0].Seq)

	// New events continue the chain from the retained tail.
	t3 := times[2].Add(time.Hour)
	require.NoError(t, rec.Record(Entry{Store: StoreRecord, Op: "put", Entity: "c", At: t3}))
	_, err = Verify(bdb, func(id ed25519.PublicKey, schema string) bool { return bytes.Equal(id, pub) })
	require.NoError(t, err)

	head, tip, err := rec.Head()
	require.NoError(t, err)
	require.Equal(t, uint64(4), head)
	require.NotEmpty(t, tip)
}

func TestPruneAllAndRetention(t *testing.T) {
	bdb, rec, pub, times := ledgerFixture(t)
	ctx := context.Background()

	removed, err := rec.Prune(ctx, times[2].Add(time.Second))
	require.NoError(t, err)
	require.Equal(t, 3, removed)
	result, err := Verify(bdb, func(id ed25519.PublicKey, schema string) bool { return bytes.Equal(id, pub) })
	require.NoError(t, err)
	require.Equal(t, uint64(3), result.Count)

	empty, err := QueryEvents(ctx, bdb, EventFilter{}, 0)
	require.NoError(t, err)
	require.Empty(t, empty)

	// Add events and cap by count.
	for i := 0; i < 3; i++ {
		require.NoError(t, rec.Record(Entry{Store: StoreRecord, Op: "put", Entity: "x", At: times[2].Add(time.Duration(i+2) * time.Hour)}))
	}
	n, err := rec.ApplyRetention(ctx, times[2].Add(10*time.Hour), Retention{MaxCount: 1})
	require.NoError(t, err)
	require.Positive(t, n)
	result, err = Verify(bdb, func(id ed25519.PublicKey, schema string) bool { return bytes.Equal(id, pub) })
	require.NoError(t, err)
	require.Equal(t, uint64(6), result.Count)

	remaining, err := QueryEvents(ctx, bdb, EventFilter{}, 0)
	require.NoError(t, err)
	require.Len(t, remaining, 1)
	require.Equal(t, uint64(5), remaining[0].Seq)
}
