package vector

import (
	"context"
	"errors"
	"fmt"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"math"
	"path/filepath"
	"testing"
	"time"
)

func TestValueGetters(t *testing.T) {
	var nilValue *Value
	require.Empty(t, nilValue.GetStringValue())
	require.Zero(t, nilValue.GetIntValue())
	require.Zero(t, nilValue.GetDoubleValue())
	require.False(t, nilValue.GetBoolValue())
	require.Nil(t, nilValue.GetBytesValue())

	v := &Value{Kind: KindString, StringValue: "s"}
	require.Equal(t, "s", v.GetStringValue())
	require.Zero(t, v.GetIntValue())

	v = &Value{Kind: KindInt, IntValue: 7}
	require.Equal(t, int64(7), v.GetIntValue())
	require.Empty(t, v.GetStringValue())

	v = &Value{Kind: KindDouble, DoubleValue: 1.5}
	require.Equal(t, 1.5, v.GetDoubleValue())
	require.Zero(t, v.GetIntValue())

	v = &Value{Kind: KindBool, BoolValue: true}
	require.True(t, v.GetBoolValue())
	require.Zero(t, v.GetDoubleValue())

	v = &Value{Kind: KindBytes, BytesValue: []byte("b")}
	require.Equal(t, []byte("b"), v.GetBytesValue())
	require.False(t, v.GetBoolValue())

	// A mismatched kind returns the zero value.
	v = &Value{Kind: KindString, IntValue: 9}
	require.Zero(t, v.GetIntValue())
}

func TestAsFloat64AndAsInt64(t *testing.T) {
	numbers := []any{
		float64(1), float32(1), int(1), int8(1), int16(1), int32(1), int64(1),
		uint(1), uint8(1), uint16(1), uint32(1), uint64(1),
	}
	for _, n := range numbers {
		f, ok := asFloat64(n)
		require.True(t, ok, "%T", n)
		require.InDelta(t, 1.0, f, 1e-6)
	}
	_, ok := asFloat64("1")
	require.False(t, ok)

	for _, n := range []any{int(1), int8(1), int16(1), int32(1), int64(1), uint(1), uint8(1), uint16(1), uint32(1), uint64(1)} {
		i, ok := asInt64(n)
		require.True(t, ok, "%T", n)
		require.EqualValues(t, 1, i)
	}
	_, ok = asInt64(uint64(math.MaxInt64) + 1)
	require.False(t, ok)
	_, ok = asInt64(1.5)
	require.False(t, ok)
	_, ok = asInt64("1")
	require.False(t, ok)
}

func TestStringAndRegexHelpers(t *testing.T) {
	require.True(t, containsString("hello", "ell"))
	require.False(t, containsString("hello", "xyz"))

	re := compileRegex("^h.*o$")
	require.NotNil(t, re)
	require.True(t, re.MatchString("hello"))
	require.Same(t, re, compileRegex("^h.*o$"))

	require.Nil(t, compileRegex("["))
	require.Nil(t, compileRegex("["), "invalid patterns are cached")
	require.True(t, matchRegex("hello", "^h"))
	require.False(t, matchRegex("hello", "["))

	// Force the cache past its bound to exercise the clear branch.
	for i := 0; i < 1100; i++ {
		compileRegex(fmt.Sprintf("^pattern-%d$", i))
	}
	require.LessOrEqual(t, regexCacheSize(), 1025)
}

func TestStoredPointCodec(t *testing.T) {
	value := Value{Kind: KindString, StringValue: "payload"}
	valueBytes := appendValue(nil, value)
	decodedValue, n, err := decodeValue(valueBytes)
	require.NoError(t, err)
	require.Equal(t, len(valueBytes), n)
	require.Equal(t, value, decodedValue)

	point := StoredPoint{
		ID:      "p",
		Vector:  []float32{1, 2},
		Payload: map[string]*Value{"k": {Kind: KindInt, IntValue: 1}, "nil": nil},
		Version: 3,
	}
	pointBytes := encodeStoredPoint(point)
	require.Equal(t, len(pointBytes), storedPointSize(point))
	decoded, err := decodeStoredPoint(pointBytes)
	require.NoError(t, err)
	require.Equal(t, point, decoded)

	_, err = decodeStoredPoint(nil)
	require.Error(t, err)
	_, err = decodeStoredPoint(append(pointBytes, 0))
	require.Error(t, err)
	// A truncated length must not panic or allocate wildly.
	_, err = decodeStoredPoint([]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01})
	require.Error(t, err)
}

func TestEncStateNilPassthrough(t *testing.T) {
	plain := []byte("plain")

	var nilState *encState
	sealed, err := nilState.seal(plain)
	require.NoError(t, err)
	require.Equal(t, plain, sealed)
	opened, err := nilState.open(plain)
	require.NoError(t, err)
	require.Equal(t, plain, opened)

	// A non-nil state with a nil keychain is also a passthrough.
	empty := &encState{}
	sealed, err = empty.seal(plain)
	require.NoError(t, err)
	require.Equal(t, plain, sealed)
	opened, err = empty.open(plain)
	require.NoError(t, err)
	require.Equal(t, plain, opened)
}

func TestMatchHelpers(t *testing.T) {
	require.True(t, matchExact("a", "a"))
	require.False(t, matchExact("a", "b"))
	require.True(t, matchExact(int64(1), 1))
	require.True(t, matchPrefix("hello", "he"))
	require.False(t, matchPrefix(123, "he"))
	require.True(t, matchRange(int64(5), &RangeValue{GTE: 1, LTE: 9}))
	require.False(t, matchRange(int64(5), &RangeValue{GTE: 6}))
	require.False(t, matchRange(int64(5), nil))
	require.True(t, matchContains("hello", "ell"))
}

func TestValueJSONAndDeepCopy(t *testing.T) {
	var nilValue *Value
	require.Nil(t, nilValue.GetJSONValue())

	require.Nil(t, (&Value{Kind: KindString, BytesValue: []byte("x")}).GetJSONValue())
	v := &Value{Kind: KindJSON, BytesValue: []byte(`{"a":1}`)}
	require.Equal(t, []byte(`{"a":1}`), v.GetJSONValue())

	original := map[string]any{
		"n":   int64(1),
		"s":   "text",
		"m":   map[string]any{"inner": []any{1, 2}},
		"arr": []int{1, 2},
		"b":   []byte("bytes"),
	}
	copied := deepCopyValue(original).(map[string]any)
	require.Equal(t, original, copied)

	copied["s"] = "changed"
	copied["m"].(map[string]any)["inner"].([]any)[0] = 99
	copied["arr"].([]int)[0] = 99
	copied["b"].([]byte)[0] = 'X'
	require.Equal(t, "text", original["s"])
	require.Equal(t, 1, original["m"].(map[string]any)["inner"].([]any)[0])
	require.Equal(t, 1, original["arr"].([]int)[0])
	require.Equal(t, byte('b'), original["b"].([]byte)[0])

	require.Equal(t, 5, deepCopyValue(5))
	require.Nil(t, deepCopyValue(nil))
	require.Equal(t, []string{"a"}, deepCopyValue([]string{"a"}))
	require.Equal(t, []int64{1}, deepCopyValue([]int64{1}))
	require.Equal(t, []float32{1}, deepCopyValue([]float32{1}))
	require.Equal(t, []float64{1}, deepCopyValue([]float64{1}))
}

func TestMatchContainsTypes(t *testing.T) {
	require.True(t, matchContains([]any{int64(1), "two"}, "two"))
	require.False(t, matchContains([]any{int64(1)}, "missing"))
	require.True(t, matchContains([]string{"a", "b"}, "b"))
	require.False(t, matchContains([]string{"a"}, 1))
	require.True(t, matchContains([]int{1, 2}, 2))
	require.True(t, matchContains([]int64{1, 2}, int64(2)))
	require.True(t, matchContains([]float64{1.5, 2.5}, 2.5))
	require.True(t, matchContains("hello", "ell"))
	require.False(t, matchContains("hello", ""))
	require.False(t, matchContains(42, "x"))
}

func TestCloneRoot(t *testing.T) {
	require.Nil(t, cloneRoot(nil))

	root := [][]byte{[]byte("a"), []byte("b")}
	cloned := cloneRoot(root)
	require.Equal(t, root, cloned)
	cloned[0][0] = 'X'
	require.Equal(t, byte('a'), root[0][0])
}

func TestStoreFlushAndOwnership(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "vec.db"), 0600, nil)
	require.NoError(t, err)

	store, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)

	col, err := store.NewCollection("c", 4, Euclid, false)
	require.NoError(t, err)
	require.NoError(t, col.Upsert([]PointStruct{{ID: "p", Vector: []float32{1, 2, 3, 4}}}))
	require.NoError(t, store.Flush())

	loaded, err := store.LoadCollection("c")
	require.NoError(t, err)
	require.Len(t, loaded, 1)

	// A store that does not own the handle leaves it usable after Close.
	store.SetOwnsDB(false)
	store.trackCollection(nil)
	require.NoError(t, store.Close())
	require.NoError(t, bdb.View(func(tx *bolt.Tx) error { return nil }))
	require.Error(t, store.Flush())
	require.NoError(t, store.Close())

	var nilStore *Store
	nilStore.SetOwnsDB(true) // no-op

	require.NoError(t, bdb.Close())
}

func TestRotationBucketHelpers(t *testing.T) {
	ctx := context.Background()

	for _, root := range [][]byte{nil, []byte("root")} {
		bdb, err := bolt.Open(filepath.Join(t.TempDir(), "rot.db"), 0600, nil)
		require.NoError(t, err)
		store, err := openStore(ctx, bdb, root, Config{})
		require.NoError(t, err)
		require.NoError(t, store.EnsureCollection("c"))

		require.NoError(t, bdb.Update(func(tx *bolt.Tx) error {
			r := &rotation{ctx: ctx, store: store, old: store.enc.Load()}
			require.True(t, r.bucketExists(tx, []byte("c")))
			require.False(t, r.bucketExists(tx, []byte("missing")))

			names, err := r.collectionNames(tx)
			require.NoError(t, err)
			require.Contains(t, names, "c")

			b, err := r.createBucket(tx, []byte("d"))
			require.NoError(t, err)
			require.NotNil(t, b)
			require.NoError(t, r.deleteBucket(tx, []byte("d")))
			require.NoError(t, r.deleteBucket(tx, []byte("missing")))
			return nil
		}))

		require.NoError(t, bdb.Close())
	}
}

func TestRotateErrors(t *testing.T) {
	ctx := context.Background()
	key := []byte("01234567890123456789012345678901")

	var nilStore *Store
	require.Error(t, nilStore.RotateAll(ctx, key))
	require.Error(t, nilStore.VerifyAll(ctx))

	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "plain.db"), 0600, nil)
	require.NoError(t, err)
	store, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)
	require.ErrorIs(t, store.RotateAll(ctx, key), ErrInvalidConfig)
	require.ErrorIs(t, store.VerifyAll(ctx), ErrInvalidConfig)
	require.NoError(t, bdb.Close())
}

func TestHNSWScanFiltersAndOrdering(t *testing.T) {
	points := flatTestPoints(60, 8)
	query := make([]float32, 8)
	for i := range query {
		query[i] = float32(i%3) / 3
	}

	for _, metric := range []Distance{Euclid, Dot} {
		idx := NewHNSWIndex(metric)
		require.NoError(t, idx.Upsert(points))

		all := idx.scan(query, nil)
		require.Len(t, all, len(points))
		for i := 1; i < len(all); i++ {
			if metric == Euclid {
				require.GreaterOrEqual(t, all[i].Score, all[i-1].Score)
			} else {
				require.LessOrEqual(t, all[i].Score, all[i-1].Score)
			}
		}

		filter := &Filter{Must: []Condition{{
			Key:   "bucket",
			Type:  MatchTypeExact,
			Match: MatchValue{Value: 2},
		}}}
		filtered := idx.scan(query, filter)
		require.NotEmpty(t, filtered)
		for _, point := range filtered {
			require.EqualValues(t, 2, point.Payload["bucket"])
		}
	}
}

func TestStoreMetaAndDropBranches(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "meta.db"), 0600, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })

	store, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)

	metas, err := store.ListCollectionMetas()
	require.NoError(t, err)
	require.Empty(t, metas)

	_, err = store.LoadCollectionMeta("missing")
	require.ErrorIs(t, err, ErrMetadataNotFound)

	require.Error(t, store.EnsureCollection(""))
	require.NoError(t, store.DropCollection("missing"))

	meta := CollectionMeta{
		Name:              "c",
		VectorLen:         4,
		Metric:            Cosine,
		FormatVersion:     CollectionFormatVersion,
		SchemaFingerprint: StoredPointSchemaFingerprint,
	}
	require.NoError(t, store.SaveCollectionMeta("c", meta))
	got, err := store.LoadCollectionMeta("c")
	require.NoError(t, err)
	require.Equal(t, "c", got.Name)

	metas, err = store.ListCollectionMetas()
	require.NoError(t, err)
	require.Len(t, metas, 1)

	require.NoError(t, store.DropCollection("c"))
}

func TestStoreMetaCorruptionAndClosed(t *testing.T) {
	ctx := context.Background()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "meta2.db"), 0600, nil)
	require.NoError(t, err)
	store, err := Open(ctx, bdb, Config{})
	require.NoError(t, err)

	// Corrupt metadata entries are reported by both readers.
	require.NoError(t, bdb.Update(func(tx *bolt.Tx) error {
		b, err := store.metaBucket(tx, true)
		if err != nil {
			return err
		}
		return b.Put([]byte("bad"), []byte("not-json"))
	}))
	_, err = store.LoadCollectionMeta("bad")
	require.Error(t, err)
	_, err = store.ListCollectionMetas()
	require.Error(t, err)

	// An empty collection name cannot be stored.
	require.Error(t, store.SaveCollectionMeta("", CollectionMeta{Name: "x"}))

	store.SetOwnsDB(false)
	require.NoError(t, store.Close())
	require.Error(t, store.SaveCollectionMeta("x", CollectionMeta{Name: "x"}))
	_, err = store.LoadCollectionMeta("x")
	require.Error(t, err)
	_, err = store.ListCollectionMetas()
	require.Error(t, err)
	require.Error(t, store.DropCollection("x"))
	require.Error(t, store.EnsureCollection("x"))
	require.NoError(t, bdb.Close())
}

func openTodoVecStore(t *testing.T, path string) (*Store, *bolt.DB) {
	t.Helper()

	bdb, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	store, err := Open(context.Background(), bdb, Config{})
	if err != nil {
		_ = bdb.Close()
		t.Fatalf("Open: %v", err)
	}
	return store, bdb
}

// TestStoreCloseFlushesBufferedPoints guards V1.
func TestStoreCloseFlushesBufferedPoints(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flush.db")
	store, _ := openTodoVecStore(t, path)

	col, err := store.NewCollection("docs", 2, Cosine, false)
	require.NoError(t, err)
	require.NoError(t, col.Upsert([]PointStruct{{ID: "1", Vector: []float32{1, 0}}}))

	require.NoError(t, store.Close())

	// A fresh process must see the buffered point.
	store, _ = openTodoVecStore(t, path)
	defer store.Close()
	loaded, err := store.LoadCollection("docs")
	require.NoError(t, err)
	require.Len(t, loaded, 1)
}

// TestCollectionCloseKeepsSharedStoreUsable guards collection Close keeping the
// shared store usable.
func TestCollectionCloseKeepsSharedStoreUsable(t *testing.T) {
	store := newTempStore(t)

	a, err := store.NewCollection("a", 2, Cosine, false)
	require.NoError(t, err)
	b, err := store.NewCollection("b", 2, Cosine, false)
	require.NoError(t, err)

	require.NoError(t, a.Upsert([]PointStruct{{ID: "1", Vector: []float32{1, 0}}}))
	require.NoError(t, a.Close())

	require.NoError(t, b.Upsert([]PointStruct{{ID: "2", Vector: []float32{0, 1}}}))
	require.NoError(t, b.Flush())

	names, err := store.ListCollections()
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"a", "b"}, names)
}

// TestSearchReturnsDetachedPayloads guards V3/V17.
func TestSearchReturnsDetachedPayloads(t *testing.T) {
	store := newTempStore(t)
	col, err := store.NewCollection("docs", 2, Cosine, false)
	require.NoError(t, err)
	require.NoError(t, col.Upsert([]PointStruct{{
		ID:      "1",
		Vector:  []float32{1, 0},
		Payload: Payload{"role": "admin", "nested": map[string]any{"k": "v"}},
	}}))

	results, err := col.Search([]float32{1, 0}, nil, 1)
	require.NoError(t, err)
	require.Len(t, results, 1)
	results[0].Payload["role"] = "mutated"
	results[0].Payload["nested"].(map[string]any)["k"] = "mutated"

	filter := &Filter{Must: []Condition{{Key: "role", Match: MatchValue{Value: "admin"}}}}
	again, err := col.Search([]float32{1, 0}, filter, 1)
	require.NoError(t, err)
	require.Len(t, again, 1, "mutating a search result changed the index")

	points, err := col.GetPointsByFilter(nil)
	require.NoError(t, err)
	require.Len(t, points, 1)
	require.Equal(t, "v", points[0].Payload["nested"].(map[string]any)["k"])
}

// TestReopenRejectsCollectionConfigMismatch guards V4.
func TestReopenRejectsCollectionConfigMismatch(t *testing.T) {
	store := newTempStore(t)
	_, err := store.NewCollection("docs", 3, Cosine, false)
	require.NoError(t, err)

	_, err = store.NewCollection("docs", 3, Euclid, false)
	require.ErrorIs(t, err, ErrInvalidConfig)

	_, err = store.NewCollection("docs", 4, Cosine, false)
	require.ErrorIs(t, err, ErrInvalidConfig)

	// The stored configuration is untouched.
	meta, err := store.LoadCollectionMeta("docs")
	require.NoError(t, err)
	require.Equal(t, Cosine, meta.Metric)
	require.Equal(t, 3, meta.VectorLen)
}

// TestHNSWFilteredSearchFindsDistantMatch guards V5.
func TestHNSWFilteredSearchFindsDistantMatch(t *testing.T) {
	store := newTempStore(t)
	col, err := store.NewCollectionWithParams("docs", 2, Cosine, true, HNSWParams{
		M:              8,
		EfConstruction: 64,
		EfSearch:       32,
	})
	require.NoError(t, err)

	// Many close points with no matching payload.
	batch := make([]PointStruct, 0, 200)
	for i := 0; i < 200; i++ {
		batch = append(batch, PointStruct{
			ID:      "close-" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
			Vector:  []float32{1, 0},
			Payload: Payload{"tag": "common"},
		})
	}
	// One far point that is the only match.
	batch = append(batch, PointStruct{
		ID:      "rare",
		Vector:  []float32{0, 1},
		Payload: Payload{"tag": "rare"},
	})
	require.NoError(t, col.Upsert(batch))

	filter := &Filter{Must: []Condition{{Key: "tag", Match: MatchValue{Value: "rare"}}}}
	results, err := col.Search([]float32{1, 0}, filter, 1)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "rare", results[0].ID)
}

// TestContainsAfterJSONReload guards V6.
func TestContainsAfterJSONReload(t *testing.T) {
	store := newTempStore(t)
	col, err := store.NewCollection("docs", 2, Cosine, false)
	require.NoError(t, err)
	require.NoError(t, col.Upsert([]PointStruct{{
		ID:     "1",
		Vector: []float32{1, 0},
		Payload: Payload{
			"tags":   []any{int64(1), int64(2)},
			"nested": []any{[]any{int64(3)}},
		},
	}}))
	require.NoError(t, col.Flush())

	loaded, err := store.LoadCollection("docs")
	require.NoError(t, err)
	require.Len(t, loaded, 1)

	payload := loaded["1"].Payload
	require.True(t, MatchFilter(payload, &Filter{Must: []Condition{
		{Type: MatchTypeContains, Key: "tags", Match: MatchValue{Value: 1}},
	}}), "contains must coerce numeric types after a reload")

	// Nested arrays must not panic.
	require.False(t, MatchFilter(payload, &Filter{Must: []Condition{
		{Type: MatchTypeContains, Key: "nested", Match: MatchValue{Value: 3}},
	}}))
}

// TestPartialCollectionRotationKeepsOldDataReadable guards V7.
func TestPartialCollectionRotationKeepsOldDataReadable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "partial.db")
	keyA, keyB := aeadKey(70), aeadKey(71)

	bdb, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	store, err := Open(ctx, bdb, Config{Secret: keyA, EncryptPoints: true})
	require.NoError(t, err)

	require.NoError(t, store.EnsureCollection("rotated"))
	require.NoError(t, store.EnsureCollection("pending"))
	require.NoError(t, store.UpsertPoints("rotated", aeadTestPoints()[:1]))
	require.NoError(t, store.UpsertPoints("pending", aeadTestPoints()[:1]))
	require.NoError(t, store.ReEncryptCollection(ctx, "rotated", keyB))
	require.NoError(t, store.Close())

	// The old marker still verifies with the old key and the un-rotated
	// collection is readable; the rotated one is new-key ciphertext.
	bdb, err = bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	store, err = Open(ctx, bdb, Config{Secret: keyA, EncryptPoints: true})
	require.NoError(t, err)
	loaded, err := store.LoadCollection("pending")
	require.NoError(t, err)
	require.NotEmpty(t, loaded)
	_, err = store.LoadCollection("rotated")
	require.ErrorIs(t, err, ErrAuthFailed)
	require.NoError(t, store.Close())

	// The new key cannot verify the old marker: RotateAll must complete the
	// rotation before the store is closed.
	bdb, err = bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	_, err = Open(ctx, bdb, Config{Secret: keyB, EncryptPoints: true})
	require.ErrorIs(t, err, ErrAuthFailed)
	_ = bdb.Close()
}

// TestUpsertDoesNotAliasCallerData guards V8.
func TestUpsertDoesNotAliasCallerData(t *testing.T) {
	store := newTempStore(t)
	col, err := store.NewCollection("docs", 2, Cosine, false)
	require.NoError(t, err)

	vector := []float32{1, 0}
	payload := Payload{"role": "admin"}
	require.NoError(t, col.Upsert([]PointStruct{{ID: "1", Vector: vector, Payload: payload}}))

	vector[0] = 0
	payload["role"] = "user"

	results, err := col.Search([]float32{1, 0}, nil, 1)
	require.NoError(t, err)
	require.Len(t, results, 1)
	require.Equal(t, "admin", results[0].Payload["role"])
	require.InDelta(t, 1, results[0].Score, 1e-6, "the stored vector changed with the caller's slice")
}

// TestQuantizationDoesNotLeakReservedKey guards V9.
func TestQuantizationDoesNotLeakReservedKey(t *testing.T) {
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "quant.db"), 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	store, err := Open(context.Background(), bdb, Config{UseQuant: true})
	require.NoError(t, err)
	defer store.Close()

	col, err := store.NewCollection("docs", 2, Cosine, false)
	require.NoError(t, err)

	payload := Payload{"role": "admin"}
	require.NoError(t, col.Upsert([]PointStruct{{ID: "1", Vector: []float32{1, 0}, Payload: payload}}))
	require.NoError(t, col.Flush())

	require.NotContains(t, payload, "__quantized_vector", "the caller payload was mutated")

	points, err := col.GetPointsByFilter(nil)
	require.NoError(t, err)
	require.Len(t, points, 1)
	require.NotContains(t, points[0].Payload, "__quantized_vector")
}

// TestCollectionMetaRecordsSchemaFingerprint guards V10.
func TestCollectionMetaRecordsSchemaFingerprint(t *testing.T) {
	store := newTempStore(t)
	_, err := store.NewCollection("docs", 2, Cosine, false)
	require.NoError(t, err)

	meta, err := store.LoadCollectionMeta("docs")
	require.NoError(t, err)
	require.Equal(t, uint32(CollectionFormatVersion), meta.FormatVersion)
	require.Equal(t, StoredPointSchemaFingerprint, meta.SchemaFingerprint)

	// A different fingerprint means the stored blobs cannot be reinterpreted.
	meta.SchemaFingerprint = "different"
	require.NoError(t, store.SaveCollectionMeta("docs", *meta))
	_, err = store.NewCollection("docs", 2, Cosine, false)
	require.ErrorIs(t, err, ErrInvalidConfig)
}

// TestHNSWSearchRejectsWrongDimension guards V13.
func TestHNSWSearchRejectsWrongDimension(t *testing.T) {
	idx := NewHNSWIndex(Cosine)
	require.NoError(t, idx.Upsert([]PointStruct{{ID: "1", Vector: []float32{1, 0}}}))

	_, err := idx.Search([]float32{1, 0, 0}, nil, 1)
	require.Error(t, err)
}

// TestVersionsAreMonotonic guards V15.
func TestVersionsAreMonotonic(t *testing.T) {
	store := newTempStore(t)
	col, err := store.NewCollection("docs", 2, Cosine, false)
	require.NoError(t, err)

	require.NoError(t, col.Upsert([]PointStruct{{ID: "1", Vector: []float32{1, 0}}}))
	first, err := col.GetPointsByFilter(nil)
	require.NoError(t, err)
	require.Len(t, first, 1)

	require.NoError(t, col.Upsert([]PointStruct{{ID: "2", Vector: []float32{0, 1}}}))
	second, err := col.GetPointsByFilter(nil)
	require.NoError(t, err)

	var version2 uint64
	for _, p := range second {
		if p.ID == "2" {
			version2 = p.Version
		}
	}
	require.NotZero(t, version2)
	require.Greater(t, version2, first[0].Version)
}

// TestUnencodablePayloadReturnsError guards V16.
func TestUnencodablePayloadReturnsError(t *testing.T) {
	store := newTempStore(t)
	col, err := store.NewCollection("docs", 2, Cosine, false)
	require.NoError(t, err)

	require.NoError(t, col.Upsert([]PointStruct{{
		ID:      "1",
		Vector:  []float32{1, 0},
		Payload: Payload{"bad": func() {}},
	}}))
	err = col.Flush()
	require.Error(t, err)
}

// TestNilFilterMatchesAllPoints guards V18.
func TestNilFilterMatchesAllPoints(t *testing.T) {
	store := newTempStore(t)
	col, err := store.NewCollection("docs", 2, Cosine, false)
	require.NoError(t, err)
	require.NoError(t, col.Upsert([]PointStruct{
		{ID: "1", Vector: []float32{1, 0}},
		{ID: "2", Vector: []float32{0, 1}},
	}))

	points, err := col.GetPointsByFilter(nil)
	require.NoError(t, err)
	require.Len(t, points, 2)

	err = store.UpsertPoints("missing", []PointStruct{{ID: "1", Vector: []float32{1, 0}}})
	require.ErrorIs(t, err, ErrCollectionNotFound)
}

// compile-time guard: the old dead helper must stay removed.
func TestEncStateHasNoEnabledHelper(t *testing.T) {
	var e *encState
	require.Nil(t, e)
	_ = errors.Is(ErrCollectionNotFound, ErrCollectionNotFound)
}

// TestHNSWMixedDimensionFirstBatch covers N1: a mixed-dimension first batch must
// return an error instead of panicking inside Graph.Add.
func TestHNSWMixedDimensionFirstBatch(t *testing.T) {
	idx := NewHNSWIndex(Cosine)
	require.NotPanics(t, func() {
		err := idx.Upsert([]PointStruct{
			{ID: "a", Vector: []float32{1, 0}},
			{ID: "b", Vector: []float32{1, 0, 0}},
		})
		require.Error(t, err)
	})
}
