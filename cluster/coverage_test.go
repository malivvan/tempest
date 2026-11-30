package cluster

import (
	"bytes"
	"context"
	"errors"
	"github.com/malivvan/tempest"
	binco2 "github.com/malivvan/tempest/internal/binco"
	"github.com/malivvan/tempest/internal/raft"
	"github.com/malivvan/tempest/metrics"
	"github.com/malivvan/tempest/store/record"
	"github.com/malivvan/tempest/store/series"
	"github.com/malivvan/tempest/store/vector"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestNodeFacades(t *testing.T) {
	ctx := context.Background()
	node, err := Open(ctx, testConfig("node-1", freeAddr(t), true, t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = node.Close() })

	leader := waitLeader(t, node)
	require.Equal(t, raft.Leader, leader.State())

	t.Run("node introspection", func(t *testing.T) {
		require.NotNil(t, node.Store())
		addr, id := node.Leader()
		require.NotEmpty(t, addr)
		require.Equal(t, node.cfg.NodeID, id)
		require.Equal(t, raft.Leader, node.State())
		require.NotEmpty(t, node.Stats()["state"])
		require.NoError(t, node.Barrier(5*time.Second))
		require.NoError(t, node.Snapshot())
		require.Greater(t, node.AppliedIndex(), uint64(0))
	})

	t.Run("join self is a no-op", func(t *testing.T) {
		addr, id := node.Leader()
		require.NoError(t, node.Join(id, addr))
	})

	t.Run("leave non-member keeps leader", func(t *testing.T) {
		_ = node.Leave("node-ghost")
		require.Equal(t, raft.Leader, node.State())
	})

	t.Run("record", func(t *testing.T) {
		Register(&testUser{})
		Register(nil)        // nil is ignored, not a panic
		Register(testUser{}) // value form also registers
		sub := node.Record().From("tenant", "acme")

		require.NoError(t, sub.Save(ctx, &testUser{ID: "u1", Name: "alice"}))
		require.NoError(t, sub.Update(ctx, &testUser{ID: "u1", Name: "alicia"}))
		require.NoError(t, sub.UpdateField(ctx, &testUser{ID: "u1"}, "Name", "alex"))
		require.NoError(t, sub.Set(ctx, "settings", "theme", "dark"))
		require.NoError(t, sub.Set(ctx, "settings", 7, "seven"))
		require.NoError(t, sub.SetBytes(ctx, "blobs", "raw", []byte{1, 2, 3}))
		require.NoError(t, sub.Delete(ctx, "settings", "theme"))

		// A non-pointer record write is rejected before touching raft.
		require.Error(t, sub.Save(ctx, testUser{ID: "bad"}))
		require.NoError(t, node.Barrier(5*time.Second))

		var got testUser
		require.NoError(t, node.Store().Record().From("tenant", "acme").One(ctx, "ID", "u1", &got))
		require.Equal(t, "alex", got.Name)

		require.NoError(t, sub.Drop(ctx, &testUser{}))
	})

	t.Run("series", func(t *testing.T) {
		s := node.Series()
		require.NoError(t, s.Insert(ctx, "cpu", series.Point{Timestamp: 1, Value: 1}))
		require.NoError(t, s.InsertMany(ctx, "cpu", []series.Point{{Timestamp: 2, Value: 2}, {Timestamp: 3, Value: 3}}))
		require.NoError(t, s.SetLabels(ctx, "cpu", map[string]string{"host": "a"}))
		require.NoError(t, s.SetRetention(ctx, "cpu", series.Retention{MaxPoints: 100}))
		removed, err := s.DeleteRange(ctx, "cpu", 2, 2)
		require.NoError(t, err)
		require.Equal(t, 1, removed)
		require.NoError(t, node.Barrier(5*time.Second))

		count, err := node.Store().Series().Series("cpu").Count(ctx)
		require.NoError(t, err)
		require.Equal(t, 2, count)

		require.NoError(t, s.Drop(ctx, "cpu"))
		require.NoError(t, s.Insert(ctx, "tmp", series.Point{Timestamp: 1, Value: 1}))
		require.NoError(t, s.DeleteSeries(ctx, "tmp"))
	})

	t.Run("vector", func(t *testing.T) {
		v := node.Vector()
		require.NoError(t, v.CreateCollection("colors", 2, vector.Dot, false))
		require.NoError(t, v.CreateCollectionWithOptions(ctx, vector.CollectionOptions{
			Name: "shapes", VectorLen: 2, Metric: vector.Dot,
		}))
		require.NoError(t, v.EnsureCollection(ctx, "docs"))
		require.NoError(t, v.Upsert("colors", []vector.PointStruct{
			{ID: "red", Vector: []float32{1, 0}},
			{ID: "blue", Vector: []float32{0, 1}},
		}))
		require.NoError(t, v.Flush(ctx))
		require.NoError(t, v.Delete("colors", []string{"blue"}))
		require.NoError(t, v.Flush(ctx))
		require.NoError(t, node.Barrier(5*time.Second))

		points, err := node.Store().Vector().LoadCollection("colors")
		require.NoError(t, err)
		require.Contains(t, points, "red")
		require.NotContains(t, points, "blue")

		require.NoError(t, v.DropCollection("shapes"))
	})

	t.Run("file", func(t *testing.T) {
		f := node.Fstree().Open("data")
		require.NoError(t, f.Mkdir(ctx, "/dir", 0o755))
		require.NoError(t, f.WriteFile(ctx, "/dir/a.txt", []byte("hello"), 0o644))

		// Remove an existing entry and verify it is gone.
		require.NoError(t, f.WriteFile(ctx, "/dir/b.txt", []byte("bye"), 0o644))
		require.NoError(t, f.Remove(ctx, "/dir/b.txt"))
		// Removing a missing entry reports an error through raft.
		require.Error(t, f.Remove(ctx, "/dir/missing.txt"))

		require.NoError(t, f.Rename(ctx, "/dir/a.txt", "/dir/c.txt"))
		require.NoError(t, node.Barrier(5*time.Second))

		fsys, err := node.Store().Fstree().Open("data")
		require.NoError(t, err)
		data, err := fsys.ReadFile("/dir/c.txt")
		require.NoError(t, err)
		require.Equal(t, "hello", string(data))
		_, err = fsys.Stat("/dir/b.txt")
		require.True(t, errors.Is(err, os.ErrNotExist), "removed file still present")

		// Buffered handle: Truncate regrows/shrinks and Close replicates.
		h, err := f.Create(ctx, "/dir/h.bin", 0o644)
		require.NoError(t, err)
		_, err = h.Write([]byte("abcdef"))
		require.NoError(t, err)
		require.NoError(t, h.Truncate(3))
		require.Equal(t, int64(3), h.Size())
		require.NoError(t, h.Truncate(5)) // grow with zero bytes
		require.Equal(t, int64(5), h.Size())
		require.Error(t, h.Truncate(-1))
		require.NoError(t, h.Close())
		require.NoError(t, h.Close()) // idempotent

		require.NoError(t, f.RemoveAll(ctx, "/dir"))
		require.NoError(t, node.DeleteFileSystem(ctx, "data"))
	})
}

// TestFacadeNilReceivers locks in that every replicated view returns ErrClosed
// (or nil for lookups) on a nil receiver instead of panicking.
func TestFacadeNilReceivers(t *testing.T) {
	ctx := context.Background()

	var f *Fstree
	require.Nil(t, f.Open("x"))
	for _, err := range []error{
		f.Mkdir(ctx, "/d", 0o755),
		f.Remove(ctx, "/x"),
		f.RemoveAll(ctx, "/x"),
		f.Rename(ctx, "/a", "/b"),
		f.WriteFile(ctx, "/x", nil, 0o644),
		f.MkdirAll(ctx, "/d", 0o755),
		f.Truncate(ctx, "/x", 0),
		f.Chmod(ctx, "/x", 0o600),
		f.Chtimes(ctx, "/x", time.Unix(0, 0), time.Unix(0, 0)),
		f.Chown(ctx, "/x", 0, 0),
		f.Symlink(ctx, "/a", "/b"),
	} {
		require.ErrorIs(t, err, ErrClosed)
	}
	_, err := f.Create(ctx, "/x", 0o644)
	require.ErrorIs(t, err, ErrClosed)
	_, err = f.OpenWriter(ctx, "/x", 0o644)
	require.ErrorIs(t, err, ErrClosed)

	var node *Node
	require.ErrorIs(t, node.DeleteFileSystem(ctx, "data"), ErrClosed)

	var r *Record
	require.Nil(t, r.From("a"))
	require.ErrorIs(t, r.Save(ctx, &testUser{}), ErrClosed)
	require.ErrorIs(t, r.Update(ctx, &testUser{}), ErrClosed)
	require.ErrorIs(t, r.UpdateField(ctx, &testUser{}, "Name", "x"), ErrClosed)
	require.ErrorIs(t, r.DeleteStruct(ctx, &testUser{}), ErrClosed)
	require.ErrorIs(t, r.Drop(ctx, &testUser{}), ErrClosed)
	require.ErrorIs(t, r.Set(ctx, "b", "k", "v"), ErrClosed)
	require.ErrorIs(t, r.SetBytes(ctx, "b", "k", nil), ErrClosed)
	require.ErrorIs(t, r.Delete(ctx, "b", "k"), ErrClosed)

	var v *Vector
	require.ErrorIs(t, v.CreateCollection("c", 2, vector.Dot, false), ErrClosed)
	require.ErrorIs(t, v.CreateCollectionWithOptions(ctx, vector.CollectionOptions{Name: "c", VectorLen: 2}), ErrClosed)
	require.ErrorIs(t, v.EnsureCollection(ctx, "c"), ErrClosed)
	require.ErrorIs(t, v.Flush(ctx), ErrClosed)
	require.ErrorIs(t, v.Upsert("c", nil), ErrClosed)
	require.ErrorIs(t, v.Delete("c", nil), ErrClosed)
	require.ErrorIs(t, v.DropCollection("c"), ErrClosed)
}

// TestFacadeCancelledContext locks in that a cancelled context short-circuits
// every facade before any raft round trip.
func TestFacadeCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	var f *Fstree
	for _, err := range []error{
		f.Mkdir(ctx, "/d", 0o755),
		f.Remove(ctx, "/x"),
		f.RemoveAll(ctx, "/x"),
		f.Rename(ctx, "/a", "/b"),
		f.WriteFile(ctx, "/x", nil, 0o644),
		f.MkdirAll(ctx, "/d", 0o755),
		f.Truncate(ctx, "/x", 0),
		f.Chmod(ctx, "/x", 0o600),
		f.Chtimes(ctx, "/x", time.Unix(0, 0), time.Unix(0, 0)),
		f.Chown(ctx, "/x", 0, 0),
		f.Symlink(ctx, "/a", "/b"),
	} {
		require.ErrorIs(t, err, context.Canceled)
	}

	var r *Record
	require.ErrorIs(t, r.Save(ctx, &testUser{}), context.Canceled)
	require.ErrorIs(t, r.Set(ctx, "b", "k", "v"), context.Canceled)
	require.ErrorIs(t, r.SetBytes(ctx, "b", "k", nil), context.Canceled)
	require.ErrorIs(t, r.Delete(ctx, "b", "k"), context.Canceled)

	var v *Vector
	require.ErrorIs(t, v.CreateCollectionWithOptions(ctx, vector.CollectionOptions{}), context.Canceled)
	require.ErrorIs(t, v.EnsureCollection(ctx, "c"), context.Canceled)
	require.ErrorIs(t, v.Flush(ctx), context.Canceled)

	var s *Series
	for _, err := range []error{
		s.Insert(ctx, "cpu", series.Point{}),
		s.InsertMany(ctx, "cpu", nil),
		s.SetLabels(ctx, "cpu", nil),
		s.SetRetention(ctx, "cpu", series.Retention{}),
		s.DeleteSeries(ctx, "cpu"),
	} {
		require.ErrorIs(t, err, context.Canceled)
	}
	if _, err := s.DeleteRange(ctx, "cpu", 0, 0); !errors.Is(err, context.Canceled) {
		t.Fatalf("DeleteRange: %v", err)
	}
}

func newStoreNode(t *testing.T) *Node {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "tempest.db")
	opts := testStoreOpts()
	st, err := tempest.Open(ctx, path, 0o600, opts)
	require.NoError(t, err)
	n := &Node{
		cfg:   Config{Dir: dir, StorePath: path, StoreOpts: opts},
		store: st,
	}
	t.Cleanup(func() { _ = n.Close() })
	return n
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	raw, err := record.MarshalDynamic(v)
	require.NoError(t, err)
	return raw
}

func mustCommandBytes(t *testing.T, c Command) []byte {
	t.Helper()
	raw, err := binco2.Encode(CommandByteCodec, c)
	require.NoError(t, err)
	return raw
}

// applyLog encodes op/arg and feeds it to the FSM, returning the raw response.
func applyLog(t *testing.T, f *fsm, index uint64, op string, arg any) any {
	t.Helper()
	data, err := encodeCommand(op, 0, arg)
	require.NoError(t, err)
	return f.Apply(&raft.Log{Index: index, Data: data})
}

// TestFsmApplyAllCommands locks in that every command op dispatches to the
// right store and applies without error against a live store.
func TestFsmApplyAllCommands(t *testing.T) {
	n := newStoreNode(t)
	f := &fsm{node: n}
	name := registerType(reflect.TypeOf(testUser{}))
	user := &testUser{ID: "u1", Name: "alice"}

	// Raw key/value: pre-encode the key and value exactly as the facade would.
	rn := recordNode(n.store, nil)
	kb, err := record.EncodeKey("theme", rn.Serializers())
	require.NoError(t, err)
	vb, err := rn.Serializers().Marshal("dark")
	require.NoError(t, err)

	var idx uint64
	next := func() uint64 { idx++; return idx }
	ok := func(op string, arg any) {
		require.NoError(t, asError(applyLog(t, f, next(), op, arg)), op)
	}

	// record
	ok(opRecordSave, recordChange{Type: name, Data: mustJSON(t, user)})
	ok(opRecordUpdate, recordChange{Type: name, Data: mustJSON(t, &testUser{ID: "u1", Name: "alice2"})})
	ok(opRecordUpdateField, recordFieldChange{Type: name, Data: mustJSON(t, &testUser{ID: "u1"}), Field: "Name", Value: mustJSON(t, "alice3")})
	ok(opRecordSet, recordKVArg{Bucket: "settings", Key: kb, Value: vb})
	ok(opRecordDeleteKey, recordKVArg{Bucket: "settings", Key: kb})
	ok(opRecordDelete, recordChange{Type: name, Data: mustJSON(t, &testUser{ID: "u1"})})
	ok(opRecordDrop, recordChange{Type: name, Data: mustJSON(t, &testUser{})})

	// series
	now := time.Now().UnixNano()
	ok(opSeriesInsert, seriesInsertArg{Series: "s1", Point: series.Point{Timestamp: 1, Value: 1}, Now: now})
	ok(opSeriesInsertMany, seriesInsertManyArg{Series: "s1", Points: []series.Point{{Timestamp: 2, Value: 2}}, Now: now})
	ok(opSeriesSetLabels, seriesLabelsArg{Series: "s1", Labels: map[string]string{"a": "b"}})
	ok(opSeriesSetRetention, seriesRetentionArg{Series: "s1", Retention: series.Retention{MaxPoints: 5}})
	ok(opSeriesDeleteRange, seriesRangeArg{Series: "s1", Start: 1, End: 1})
	ok(opSeriesDrop, seriesNameArg{Series: "s1"})
	// DeleteSeries needs an existing series, so create one just for it.
	ok(opSeriesInsert, seriesInsertArg{Series: "sdel", Point: series.Point{Timestamp: 1, Value: 1}, Now: now})
	ok(opSeriesDeleteSeries, seriesNameArg{Series: "sdel"})

	// vector
	ok(opVectorCreateCollection, vectorCreateArg{Name: "vc", VectorLen: 2, Metric: vector.Dot})
	ok(opVectorCreateCollectionOptions, vectorCreateOptionsArg{Options: vector.CollectionOptions{Name: "vo", VectorLen: 2, Metric: vector.Dot}})
	ok(opVectorEnsureCollection, vectorNameArg{Name: "ve"})
	ok(opVectorUpsert, vectorUpsertArg{Collection: "vc", Points: []vector.PointStruct{{ID: "a", Vector: []float32{1, 0}}}})
	ok(opVectorFlush, nil)
	ok(opVectorDelete, vectorDeleteArg{Collection: "vc", IDs: []string{"a"}})
	ok(opVectorFlush, nil)
	ok(opVectorDropCollection, vectorDropArg{Name: "vc"})

	// fstree
	at := time.Unix(2000, 0)
	ok(opFstreeMkdir, fstreePathArg{Fstree: "data", Name: "/d", Perm: 0o755, Atime: at, Mtime: at})
	ok(opFstreeMkdirAll, fstreePathArg{Fstree: "data", Name: "/a/b/c", Perm: 0o755, Atime: at, Mtime: at})
	ok(opFstreeWrite, fstreePathArg{Fstree: "data", Name: "/d/f", Perm: 0o644, Atime: at, Mtime: at, Data: []byte("hello")})
	ok(opFstreeTruncate, fstreePathArg{Fstree: "data", Name: "/d/f", Size: 2})
	ok(opFstreeChmod, fstreePathArg{Fstree: "data", Name: "/d/f", Perm: 0o600})
	ok(opFstreeChtimes, fstreePathArg{Fstree: "data", Name: "/d/f", Atime: at, Mtime: at})
	ok(opFstreeChown, fstreePathArg{Fstree: "data", Name: "/d/f", Uid: 1, Gid: 1})
	ok(opFstreeSymlink, fstreePathArg{Fstree: "data", Name: "/d/f", New: "/link"})
	ok(opFstreeRemove, fstreePathArg{Fstree: "data", Name: "/link"})
	ok(opFstreeRename, fstreePathArg{Fstree: "data", Name: "/d/f", New: "/d/g"})
	ok(opFstreeRemoveAll, fstreePathArg{Fstree: "data", Name: "/a"})

	// Verify a representative effect before tearing the file system down.
	fsys, err := n.Store().Fstree().Open("data")
	require.NoError(t, err)
	info, err := fsys.Stat("/d/g")
	require.NoError(t, err)
	require.Equal(t, int64(2), info.Size())

	ok(opFstreeDeleteFileSystem, fstreePathArg{Fstree: "data"})
}

// TestFsmApplyRejectsBadArgs locks in that malformed arguments and unknown
// record types are reported as ApplyError instead of panicking.
func TestFsmApplyRejectsBadArgs(t *testing.T) {
	n := newStoreNode(t)
	f := &fsm{node: n}

	// A record command naming an unregistered type.
	resp := applyLog(t, f, 1, opRecordSave, recordChange{Type: "consensus.ghost", Data: mustJSON(t, struct{}{})})
	require.Error(t, resp.(error))

	// UpdateField for a field that does not exist on the type.
	registerType(reflect.TypeOf(testUser{}))
	resp = applyLog(t, f, 2, opRecordUpdateField, recordFieldChange{
		Type:  reflect.TypeOf(testUser{}).String(),
		Data:  mustJSON(t, &testUser{ID: "u1"}),
		Field: "Nope",
		Value: mustJSON(t, "x"),
	})
	require.Error(t, resp.(error))

	// A malformed argument for a handful of op families.
	for i, tc := range []struct {
		op  string
		raw string
	}{
		{opRecordSave, `{"type":42}`},
		{opSeriesInsert, `{"series":42}`},
		{opVectorUpsert, `{"collection":42}`},
		{opFstreeMkdir, `{"fstree":42}`},
	} {
		data := mustCommandBytes(t, Command{Op: tc.op, Arg: []byte(tc.raw)})
		resp := f.Apply(&raft.Log{Index: uint64(10 + i), Data: data})
		require.Error(t, resp.(error), tc.op)
	}
}

// TestFsmApplyClosedStore locks in that every apply helper reports ErrClosed
// when the node has no store.
func TestFsmApplyClosedStore(t *testing.T) {
	n := &Node{} // no store
	f := &fsm{node: n}

	for _, tc := range []struct {
		op  string
		arg any
	}{
		{opRecordSave, recordChange{Type: "x", Data: mustJSON(t, struct{}{})}},
		{opSeriesInsert, seriesInsertArg{Series: "s"}},
		{opVectorCreateCollection, vectorCreateArg{Name: "v", VectorLen: 1}},
		{opFstreeMkdir, fstreePathArg{Fstree: "data", Name: "/d"}},
		{opFstreeDeleteFileSystem, fstreePathArg{Fstree: "data"}},
		{opVectorFlush, nil},
	} {
		resp := applyLog(t, f, 1, tc.op, tc.arg)
		require.ErrorIs(t, asError(resp), ErrClosed, tc.op)
	}
}

// countingObserver records consensus apply counters so the instrumented path of
// observeApply can be asserted.
type countingObserver struct {
	ok, fail int
}

func (o *countingObserver) Counter(name string, delta int64, l metrics.Labels) {
	if name != metrics.MetricClusterApplyTotal {
		return
	}
	if l[metrics.LabelResult] == metrics.ResultOK {
		o.ok++
	} else {
		o.fail++
	}
}
func (o *countingObserver) Histogram(string, float64, metrics.Labels) {}
func (o *countingObserver) Gauge(string, float64, metrics.Labels)     {}
func (o *countingObserver) StartSpan(ctx context.Context, _ string, _ metrics.Labels) (context.Context, func(error)) {
	return ctx, func(error) {}
}

// TestFsmApplyReportsMetrics locks in that an instrumented node records both the
// success and the error result of an applied entry.
func TestFsmApplyReportsMetrics(t *testing.T) {
	n := newStoreNode(t)
	obs := &countingObserver{}
	n.obs = obs
	f := &fsm{node: n}

	registerType(reflect.TypeOf(testUser{}))
	applyLog(t, f, 1, opRecordSave, recordChange{
		Type: reflect.TypeOf(testUser{}).String(),
		Data: mustJSON(t, &testUser{ID: "u1", Name: "a"}),
	})
	applyLog(t, f, 2, opRecordSave, recordChange{Type: "consensus.ghost", Data: mustJSON(t, struct{}{})})

	require.Equal(t, 1, obs.ok)
	require.Equal(t, 1, obs.fail)
}

// TestFsmSnapshotRestoreRoundTrip locks in that Snapshot serializes the store and
// Restore replaces it, dropping writes made after the snapshot was taken.
func TestFsmSnapshotRestoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	n := newStoreNode(t)
	f := &fsm{node: n}
	name := registerType(reflect.TypeOf(testUser{}))

	require.NoError(t, asError(applyLog(t, f, 1, opRecordSave, recordChange{Type: name, Data: mustJSON(t, &testUser{ID: "keep", Name: "kept"})})))

	snap, err := f.Snapshot()
	require.NoError(t, err)
	data := snap.(*fsmSnapshot).data
	require.NotEmpty(t, data)

	// A second write after the snapshot must be gone after restore.
	require.NoError(t, asError(applyLog(t, f, 2, opRecordSave, recordChange{Type: name, Data: mustJSON(t, &testUser{ID: "drop", Name: "gone"})})))

	require.NoError(t, f.Restore(io.NopCloser(bytes.NewReader(data))))

	var got testUser
	require.NoError(t, n.Store().Record().One(ctx, "ID", "keep", &got), "restored record missing")
	require.Equal(t, "kept", got.Name)
	require.Error(t, n.Store().Record().One(ctx, "ID", "drop", &got), "post-snapshot write survived restore")
}

// TestFsmRecordDecodeErrors locks in that a registered type with a bad payload,
// and an UpdateField value that does not fit the field, are reported as errors.
func TestFsmRecordDecodeErrors(t *testing.T) {
	n := newStoreNode(t)
	f := &fsm{node: n}
	name := registerType(reflect.TypeOf(testUser{}))

	// Type is registered but the payload is not an object.
	resp := applyLog(t, f, 1, opRecordSave, recordChange{Type: name, Data: mustJSON(t, "notanobject")})
	require.Error(t, resp.(error))

	// UpdateField value cannot unmarshal into a string field.
	resp = applyLog(t, f, 2, opRecordUpdateField, recordFieldChange{
		Type:  name,
		Data:  mustJSON(t, &testUser{ID: "u1"}),
		Field: "Name",
		Value: mustJSON(t, 123),
	})
	require.Error(t, resp.(error))
}

// TestFsmFileErrorPaths locks in the fstree error branches: creating a directory
// tree below an existing file (ENOTDIR) and writing below a file fail cleanly.
func TestFsmFileErrorPaths(t *testing.T) {
	n := newStoreNode(t)
	f := &fsm{node: n}
	at := time.Unix(1000, 0)

	require.NoError(t, asError(applyLog(t, f, 1, opFstreeWrite, fstreePathArg{
		Fstree: "data", Name: "/f", Perm: 0o644, Atime: at, Mtime: at, Data: []byte("x"),
	})))

	// A path component that is a file cannot be traversed to make a directory.
	resp := applyLog(t, f, 2, opFstreeMkdirAll, fstreePathArg{
		Fstree: "data", Name: "/f/sub", Perm: 0o755, Atime: at, Mtime: at,
	})
	require.Error(t, resp.(error))

	// Opening a file below a plain file fails inside the store.
	resp = applyLog(t, f, 3, opFstreeWrite, fstreePathArg{
		Fstree: "data", Name: "/f/sub/x", Perm: 0o644, Atime: at, Mtime: at, Data: []byte("y"),
	})
	require.Error(t, resp.(error))
}

func TestApplyErrorMessageAndUnwrap(t *testing.T) {
	cause := errors.New("boom")

	noOp := &ApplyError{Index: 5, Err: cause}
	require.Contains(t, noOp.Error(), "apply log index 5")
	require.NotContains(t, noOp.Error(), "op ")
	require.ErrorIs(t, noOp, cause)

	withOp := &ApplyError{Index: 6, Op: "x.y", Err: cause}
	require.Contains(t, withOp.Error(), `op "x.y"`)
	require.Same(t, cause, withOp.Unwrap())
}

// TestEncodeCommandError locks in that an unencodable argument surfaces a
// wrapped error instead of a panic.
func TestEncodeCommandError(t *testing.T) {
	_, err := encodeCommand("op", 0, make(chan int))
	require.Error(t, err)
	require.Contains(t, err.Error(), "encode op argument")
}

// TestDecodeCommandErrors locks in that missing and malformed payloads are
// rejected with a descriptive error.
func TestDecodeCommandErrors(t *testing.T) {
	_, err := decodeCommand(mustCommandBytes(t, Command{}))
	require.Error(t, err)
	require.Contains(t, err.Error(), "missing op")

	_, err = decodeCommand([]byte("not a command"))
	require.Error(t, err)
}

// TestConfigValidateErrors locks in that every required Config field is
// enforced with ErrInvalidConfig.
func TestConfigValidateErrors(t *testing.T) {
	good := Config{
		NodeID:    "node-1",
		BindAddr:  "127.0.0.1:1",
		Dir:       "dir",
		StorePath: "store.db",
		StoreOpts: &tempest.Options{},
	}
	require.NoError(t, good.validate())

	mutations := map[string]func(*Config){
		"missing NodeID":    func(c *Config) { c.NodeID = "" },
		"missing BindAddr":  func(c *Config) { c.BindAddr = "" },
		"missing Dir":       func(c *Config) { c.Dir = "" },
		"missing StorePath": func(c *Config) { c.StorePath = "" },
		"missing StoreOpts": func(c *Config) { c.StoreOpts = nil },
	}
	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			c := good
			mutate(&c)
			require.ErrorIs(t, c.validate(), ErrInvalidConfig)
		})
	}
}

// TestConfigDefaultsAndOverrides locks in the zero-value defaults and the
// explicit overrides for ApplyTimeout and StoreMode.
func TestConfigDefaultsAndOverrides(t *testing.T) {
	var c Config
	require.Equal(t, DefaultApplyTimeout, c.applyTimeout())
	require.Equal(t, os.FileMode(0o600), c.storeMode())

	c.ApplyTimeout = 3 * time.Second
	c.StoreMode = 0o644
	require.Equal(t, 3*time.Second, c.applyTimeout())
	require.Equal(t, os.FileMode(0o644), c.storeMode())
}

// fakeSink is a raft.SnapshotSink that can be told to fail on Write.
type fakeSink struct {
	writeErr error
	canceled bool
	closed   bool
	data     []byte
}

func (s *fakeSink) Write(p []byte) (int, error) {
	if s.writeErr != nil {
		return 0, s.writeErr
	}
	s.data = append(s.data, p...)
	return len(p), nil
}
func (s *fakeSink) Close() error  { s.closed = true; return nil }
func (s *fakeSink) ID() string    { return "snap" }
func (s *fakeSink) Cancel() error { s.canceled = true; return nil }

// TestFsmSnapshotPersistAndRelease locks in that Persist writes then closes a
// healthy sink, cancels a failing one, and that Release is a safe no-op.
func TestFsmSnapshotPersistAndRelease(t *testing.T) {
	snap := &fsmSnapshot{data: []byte("abc")}

	ok := &fakeSink{}
	require.NoError(t, snap.Persist(ok))
	require.True(t, ok.closed)
	require.Equal(t, []byte("abc"), ok.data)

	bad := &fakeSink{writeErr: errors.New("disk full")}
	require.Error(t, snap.Persist(bad))
	require.True(t, bad.canceled)
	require.False(t, bad.closed)

	snap.Release()
}

// TestBoltStoreNilSafetyAndSync locks in the nil-receiver guards on Close/Sync
// and that Sync fsyncs a live store.
func TestBoltStoreNilSafetyAndSync(t *testing.T) {
	var nilStore *boltStore
	require.NoError(t, nilStore.Close())
	require.NoError(t, nilStore.Sync())

	empty := &boltStore{}
	require.NoError(t, empty.Close())
	require.NoError(t, empty.Sync())

	s := openTestStore(t)
	require.NoError(t, s.Sync())
}

// TestBoltStoreDecodeError locks in that a corrupt log entry stored on disk
// surfaces as a decode error rather than being silently dropped.
func TestBoltStoreDecodeError(t *testing.T) {
	s := openTestStore(t)

	// 0xc1 is never produced by msgpack, so decoding is guaranteed to fail.
	require.NoError(t, s.conn.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(raftLogsBucket).Put(raftIndexKey(10), []byte{0xc1})
	}))

	var got raft.Log
	err := s.GetLog(10, &got)
	require.Error(t, err)
	require.NotErrorIs(t, err, raft.ErrLogNotFound)
	require.Contains(t, err.Error(), "decode raft log")
}

// TestBoltStoreOpenError locks in that opening a directory as the raft store
// fails instead of silently succeeding.
func TestBoltStoreOpenError(t *testing.T) {
	_, err := openBoltStore(t.TempDir())
	require.Error(t, err)
}

// TestNodeNilSafety locks in that every nil-receiver method degrades safely
// instead of panicking.
func TestNodeNilSafety(t *testing.T) {
	var n *Node

	require.Nil(t, n.Store())
	addr, id := n.Leader()
	require.Empty(t, addr)
	require.Empty(t, id)
	require.Equal(t, raft.Shutdown, n.State())
	require.Nil(t, n.Stats())
	require.Equal(t, uint64(0), n.AppliedIndex())
	require.ErrorIs(t, n.Barrier(0), ErrClosed)
	require.ErrorIs(t, n.Snapshot(), ErrClosed)
	require.ErrorIs(t, n.Join("x", "y"), ErrClosed)
	require.ErrorIs(t, n.Leave("x"), ErrClosed)
	require.NoError(t, n.Close())

	require.Nil(t, n.Fstree())
	require.Nil(t, n.Record())
	require.Nil(t, n.Series())
	require.Nil(t, n.Vector())

	// logf and SetNow must tolerate a nil receiver.
	n.logf("ignored %d", 1)
	n.SetNow(nil)
}

// TestNodeLogfOutput locks in that logf writes to the configured sink and
// discards when none is set.
func TestNodeLogfOutput(t *testing.T) {
	var buf bytes.Buffer
	n := &Node{cfg: Config{LogOutput: &buf}}
	n.logf("value %d", 7)
	require.Contains(t, buf.String(), "value 7")

	// A node without a LogOutput must not panic.
	(&Node{}).logf("dropped")
}

// TestNodeSetNowAndClock locks in the clock override behaviour used for
// deterministic replicated timestamps.
func TestNodeSetNowAndClock(t *testing.T) {
	n := &Node{}
	n.SetNow(func() int64 { return 12345 })
	require.Equal(t, int64(12345), n.nowNanos())

	n.SetNow(nil)
	require.NotZero(t, n.nowNanos())

	// A nil node falls back to the wall clock without panicking.
	var nilNode *Node
	require.NotZero(t, nilNode.nowNanos())
}

// TestOpenConfigAndSetupErrors locks in every early failure path of Open so a
// misconfigured node never starts raft.
func TestOpenConfigAndSetupErrors(t *testing.T) {
	t.Run("invalid config", func(t *testing.T) {
		_, err := Open(context.Background(), Config{})
		require.ErrorIs(t, err, ErrInvalidConfig)
	})

	t.Run("cancelled context", func(t *testing.T) {
		cfg := testConfig("node-1", freeAddr(t), true, t)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		_, err := Open(ctx, cfg)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("nil context and bad dir", func(t *testing.T) {
		// A file used as the data directory makes MkdirAll fail after the nil
		// context is normalised to Background.
		base := t.TempDir()
		blocker := filepath.Join(base, "blocker")
		require.NoError(t, os.WriteFile(blocker, []byte("x"), 0o600))
		cfg := testConfig("node-1", freeAddr(t), true, t)
		cfg.Dir = filepath.Join(blocker, "sub")
		//lint:ignore SA1012 nil ctx is the path under test
		_, err := Open(nil, cfg)
		require.Error(t, err)
	})

	t.Run("store open fails", func(t *testing.T) {
		cfg := testConfig("node-1", freeAddr(t), true, t)
		cfg.StorePath = cfg.Dir // a directory cannot be opened as the store file
		_, err := Open(context.Background(), cfg)
		require.Error(t, err)
	})

	t.Run("bad bind address", func(t *testing.T) {
		cfg := testConfig("node-1", "127.0.0.1:notaport", true, t)
		_, err := Open(context.Background(), cfg)
		require.Error(t, err)
	})

	t.Run("bind address in use", func(t *testing.T) {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		defer l.Close()

		cfg := testConfig("node-1", l.Addr().String(), true, t)
		_, err = Open(context.Background(), cfg)
		require.Error(t, err)
	})
}
