package tempest

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/malivvan/tempest/store/search"
	"github.com/malivvan/tempest/store/series"
	"github.com/malivvan/tempest/store/system"
	"github.com/malivvan/tempest/store/vector"
)

// seedRotateStore writes one value into every encrypted sub-store, so a
// rotation has to re-key all of them.
func seedRotateStore(t *testing.T, store *Store) {
	t.Helper()
	ctx := context.Background()

	require.NoError(t, store.Record().Save(ctx, &statsDoc{ID: "a", Body: "hello"}))

	vfs, err := store.Fstree().Open("docs")
	require.NoError(t, err)
	require.NoError(t, vfs.MkdirAll("/dir", 0o750))
	file, err := vfs.OpenFile("/dir/a.txt", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o640)
	require.NoError(t, err)
	_, err = file.Write([]byte("rotated"))
	require.NoError(t, err)
	require.NoError(t, file.Close())

	require.NoError(t, store.Series().Series("ts").InsertMany(ctx, []series.Point{{Timestamp: 1, Value: 2}}))

	col, err := store.Vector().NewCollection("vec", 2, vector.Dot, false)
	require.NoError(t, err)
	require.NoError(t, col.Upsert([]vector.PointStruct{{ID: "p", Vector: []float32{1, 0}}}))
	require.NoError(t, col.Flush())

	idx, err := store.Search().Open("fts", search.Config{})
	require.NoError(t, err)
	require.NoError(t, idx.Upsert(ctx, "d", "plain text"))

	_, err = store.Objects().Put(ctx, "bucket", "key", bytes.NewReader([]byte("obj")), 3, "")
	require.NoError(t, err)
}

// verifyRotateStore reads the seeded values back.
func verifyRotateStore(t *testing.T, store *Store) {
	t.Helper()
	ctx := context.Background()

	var doc statsDoc
	require.NoError(t, store.Record().Select().First(ctx, &doc))
	require.Equal(t, "hello", doc.Body)

	vfs, err := store.Fstree().Open("docs")
	require.NoError(t, err)
	data, err := vfs.ReadFile("/dir/a.txt")
	require.NoError(t, err)
	require.Equal(t, "rotated", string(data))

	points, err := store.Series().Series("ts").Range(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, points, 1)
	require.Equal(t, 2.0, points[0].Value)

	col, err := store.Vector().Collection("vec")
	require.NoError(t, err)
	point, err := col.Get("p")
	require.NoError(t, err)
	require.Equal(t, "p", point.ID)

	idx, err := store.Search().Open("fts", search.Config{})
	require.NoError(t, err)
	hits, err := idx.Search(ctx, "plain", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)

	obj, err := store.Objects().ReadAll(ctx, "bucket", "key")
	require.NoError(t, err)
	require.Equal(t, "obj", string(obj))
}

func TestRotatePasswordChange(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "rotate.db")

	store := mustOpen(t, path, "old-password")
	seedRotateStore(t, store)
	require.NoError(t, store.Rotate(ctx, RotateOptions{CurrentPassword: "old-password", NewPassword: "new-password"}))
	verifyRotateStore(t, store)
	require.NoError(t, store.Close())

	// The old password no longer opens the store; the new one reads every value
	// the rotation re-keyed.
	_, err := Open(ctx, path, 0o600, testOptions("old-password"))
	require.ErrorIs(t, err, ErrInvalidPassword)

	reopened := mustOpen(t, path, "new-password")
	defer func() { require.NoError(t, reopened.Close()) }()
	verifyRotateStore(t, reopened)
}

func TestRotateVerifyAllPasses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rotate-verify.db")
	store := mustOpen(t, path, "pw")
	defer func() { require.NoError(t, store.Close()) }()
	seedRotateStore(t, store)

	require.NoError(t, store.Rotate(context.Background(), RotateOptions{
		CurrentPassword: "pw",
		NewPassword:     "pw2",
		Verify:          true,
	}))
	verifyRotateStore(t, store)
}

func TestRotateRefusesInTransaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rotate-tx.db")
	store := mustOpen(t, path, "pw")
	defer func() { require.NoError(t, store.Close()) }()
	ctx := context.Background()

	err := store.WriteTransaction(ctx, func(tx *Tx) error {
		return store.Rotate(ctx, RotateOptions{CurrentPassword: "pw", NewPassword: "next"})
	})
	require.ErrorIs(t, err, ErrRotateInTransaction)
}

func TestRotateCancelLeavesOldUsable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rotate-cancel.db")
	store := mustOpen(t, path, "pw")
	seedRotateStore(t, store)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	err := store.Rotate(cancelled, RotateOptions{CurrentPassword: "pw", NewPassword: "next"})
	require.ErrorIs(t, err, context.Canceled)
	require.NoError(t, store.Close())

	// Nothing was re-keyed: the original password still opens every store.
	reopened := mustOpen(t, path, "pw")
	defer func() { require.NoError(t, reopened.Close()) }()
	verifyRotateStore(t, reopened)
}

func TestRotateTraceVerifies(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "rotate-trace.db")
	store, err := Open(ctx, path, 0o600, &Options{
		Password:   "pw",
		KDFTime:    FastKDFTime,
		KDFMemory:  FastKDFMemory,
		KDFThreads: FastKDFThreads,
		Trace:      TraceAll,
	})
	require.NoError(t, err)
	seedRotateStore(t, store)

	before, err := store.VerifyTrace()
	require.NoError(t, err)
	require.Positive(t, before.Count)

	require.NoError(t, store.Rotate(ctx, RotateOptions{CurrentPassword: "pw", NewPassword: "next"}))

	// The retained events keep their signed bytes, so the chain and the tip are
	// unchanged and verify under the new keys.
	after, err := store.VerifyTrace()
	require.NoError(t, err)
	require.Equal(t, before.Count, after.Count)
	require.Equal(t, before.Tip, after.Tip)

	// Writes after the rotation sign with the new keys and still verify.
	require.NoError(t, store.Record().Save(ctx, &statsDoc{ID: "b", Body: "after"}))
	afterWrite, err := store.VerifyTrace()
	require.NoError(t, err)
	require.Greater(t, afterWrite.Count, after.Count)
}

// TestRotationRecoveryCompletes simulates a crash between the pending rotation
// record and the header commit: reopening with the old password finishes the
// rotation instead of leaving the store unreadable.
func TestRotationRecoveryCompletes(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "rotate-crash.db")
	store := mustOpen(t, path, "old-password")
	seedRotateStore(t, store)

	md, creating, err := system.ReadMetadata(store.bs)
	require.NoError(t, err)
	require.False(t, creating)
	current, err := system.Derive("old-password", md.Salt, md.Time, md.Memory, md.Threads)
	require.NoError(t, err)
	salt, err := system.NewSalt()
	require.NoError(t, err)
	next, err := system.Derive("new-password", salt, md.Time, md.Memory, md.Threads)
	require.NoError(t, err)
	canary, err := system.SealCanary(next.Canary, md.Flags)
	require.NoError(t, err)
	nextMD := md
	nextMD.Salt = salt
	nextMD.Canary = canary

	raw, err := system.EncodeRotation(system.Rotation{Metadata: nextMD, Keys: next, Previous: current}, next.Canary, current.Canary)
	require.NoError(t, err)
	require.NoError(t, system.WriteRotation(store.bs, raw))
	require.NoError(t, store.Close())

	// Reopening with the old password completes the rotation.
	recovered := mustOpen(t, path, "old-password")
	verifyRotateStore(t, recovered)
	require.NoError(t, recovered.Close())

	// The switch is committed: the old password is gone and the new one works.
	_, err = Open(ctx, path, 0o600, testOptions("old-password"))
	require.ErrorIs(t, err, ErrInvalidPassword)
	reopened := mustOpen(t, path, "new-password")
	defer func() { require.NoError(t, reopened.Close()) }()
	verifyRotateStore(t, reopened)
}
