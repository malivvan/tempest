package record

import (
	"context"
	"errors"
	"github.com/malivvan/tempest/internal/crypto"
	"github.com/malivvan/tempest/store/record/q"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"reflect"
	"testing"
	"time"
)

type uninitializedRecord struct {
	ID   int `tempest:"id"`
	Name string
}

func TestToBytesAndNumberVariants(t *testing.T) {
	require.Nil(t, mustBytes(t, nil))

	signed := []any{int(-3), int8(-3), int16(-3), int32(-3), int64(-3)}
	for _, v := range signed {
		b := mustBytes(t, v)
		require.Len(t, b, 8, "%T", v)
	}
	unsigned := []any{uint(3), uint8(3), uint16(3), uint32(3), uint64(3)}
	for _, v := range unsigned {
		b := mustBytes(t, v)
		require.Len(t, b, 8, "%T", v)
	}
	for _, v := range []any{float32(1.5), float64(1.5)} {
		require.Len(t, mustBytes(t, v), 8, "%T", v)
	}
	require.Equal(t, []byte("raw"), mustBytes(t, []byte("raw")))
	require.Equal(t, []byte("str"), mustBytes(t, "str"))

	encoded := mustBytes(t, struct{ A int }{1})
	require.Equal(t, []byte{0x02}, encoded)

	for _, v := range []any{int64(1), int(1), uint64(1), uint(1)} {
		raw, err := numbertob(v)
		require.NoError(t, err)
		back, err := numberfromb(raw)
		require.NoError(t, err)
		require.EqualValues(t, 1, back)
	}
	_, err := numbertob("unsupported")
	require.Error(t, err)
}

func mustBytes(t *testing.T, v any) []byte {
	t.Helper()
	b, err := toBytes(v, NewSerializerSet())
	require.NoError(t, err)
	return b
}

func TestDeleteStructVariants(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	user := &User{Name: "a", Slug: "a"}
	require.NoError(t, db.Save(ctx, user))
	require.NoError(t, db.DeleteStruct(ctx, &User{ID: user.ID}))
	require.ErrorIs(t, db.DeleteStruct(ctx, &User{ID: user.ID}), ErrNotFound)

	// A bucket that was never created.
	require.ErrorIs(t, db.DeleteStruct(ctx, &SimpleUser{ID: 1}), ErrNotFound)

	other := &User{Name: "b", Slug: "b"}
	require.NoError(t, db.Save(ctx, other))
	require.NoError(t, db.Drop(ctx, &User{}))
	require.ErrorIs(t, db.DeleteStruct(ctx, &User{ID: other.ID}), ErrNotFound)

	// DeleteStruct rejects non-pointers and zero IDs.
	require.ErrorIs(t, db.DeleteStruct(ctx, User{}), ErrStructPtrNeeded)
	require.NoError(t, db.Init(ctx, &SimpleUser{}))
	require.ErrorIs(t, db.DeleteStruct(ctx, &SimpleUser{}), ErrNotFound)
}

func TestInitAndReIndexVariants(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	require.NoError(t, db.Init(ctx, &User{}))
	require.NoError(t, db.Init(ctx, &User{}))
	require.Error(t, db.Init(ctx, struct{}{}))

	// ReIndex on an empty, initialized bucket is fine.
	require.NoError(t, db.ReIndex(ctx, &User{}))

	for i := 0; i < 3; i++ {
		u := &User{Name: "same", Slug: string(rune('a' + i))}
		require.NoError(t, db.Save(ctx, u))
	}
	require.NoError(t, db.ReIndex(ctx, &User{}))

	var found []User
	require.NoError(t, db.Find(ctx, "Name", "same", &found))
	require.Len(t, found, 3)

	require.ErrorIs(t, db.ReIndex(ctx, struct{}{}), ErrStructPtrNeeded)
	require.ErrorIs(t, db.ReIndex(ctx, &uninitializedRecord{}), ErrNotFound)

	// A valid but unreachable record type round-trips through ReIndex.
	require.NoError(t, db.Init(ctx, &SimpleUser{}))
	require.NoError(t, db.Save(ctx, &SimpleUser{ID: 1, Name: "x"}))
	require.NoError(t, db.ReIndex(ctx, &SimpleUser{}))
}

func TestSaveUpdateErrors(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	require.ErrorIs(t, db.Save(ctx, &SimpleUser{Name: "no-id"}), ErrZeroID)
	require.ErrorIs(t, db.Save(ctx, nil), ErrStructPtrNeeded)
	require.ErrorIs(t, db.Update(ctx, &SimpleUser{}), ErrNoID)
	require.ErrorIs(t, db.Update(ctx, &SimpleUser{ID: 99, Name: "missing"}), ErrNotFound)

	saved := &SimpleUser{ID: 1, Name: "one"}
	require.NoError(t, db.Save(ctx, saved))

	require.ErrorIs(t, db.UpdateField(ctx, &SimpleUser{ID: 1}, "ID", 2), ErrImmutableID)
	require.ErrorIs(t, db.UpdateField(ctx, &SimpleUser{ID: 1}, "Missing", "x"), ErrNotFound)
	require.ErrorIs(t, db.UpdateField(ctx, &SimpleUser{ID: 1}, "Name", 42), ErrIncompatibleValue)
	require.NoError(t, db.UpdateField(ctx, &SimpleUser{ID: 1}, "Name", "renamed"))

	var got SimpleUser
	require.NoError(t, db.One(ctx, "ID", 1, &got))
	require.Equal(t, "renamed", got.Name)

	// A unique-index collision is surfaced as ErrAlreadyExists.
	first := &User{Name: "first", Slug: "dup"}
	require.NoError(t, db.Save(ctx, first))
	second := &User{Name: "second", Slug: "dup"}
	require.ErrorIs(t, db.Save(ctx, second), ErrAlreadyExists)

	// Update applies only non-zero fields unless forced.
	require.NoError(t, db.Update(ctx, &User{ID: first.ID, Name: "changed"}))
	require.NoError(t, db.One(ctx, "ID", first.ID, first))
	require.Equal(t, "changed", first.Name)
	require.Equal(t, "dup", first.Slug)
}

func TestPrefixExtraBranches(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	for _, name := range []string{"al", "alp", "alpha", "beta"} {
		u := &User{Name: name, Slug: name}
		require.NoError(t, db.Save(ctx, u))
	}

	var users []User
	users = nil
	require.NoError(t, db.Prefix(ctx, "Name", "al", &users, Limit(1), Reverse()))
	require.Len(t, users, 1)

	users = nil
	require.ErrorIs(t, db.Prefix(ctx, "Name", "zz", &users), ErrNotFound)

	// Unique index prefix.
	users = nil
	require.NoError(t, db.Prefix(ctx, "Slug", "a", &users))
	require.Len(t, users, 3)

	// Prefix on a dropped bucket yields an empty result.
	require.NoError(t, db.Drop(ctx, &User{}))
	users = nil
	require.NoError(t, db.Prefix(ctx, "Name", "a", &users))
	require.Empty(t, users)
}

func TestKVExtraBranches(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	require.ErrorIs(t, db.SetBytes(ctx, "bucket", nil, []byte("v")), ErrNilParam)

	require.NoError(t, db.Set(ctx, "bucket", "k", "value"))
	var got string
	require.NoError(t, db.Get(ctx, "bucket", "k", &got))
	require.Equal(t, "value", got)

	require.NoError(t, db.Set(ctx, "bucket", "empty", nil))
	raw, err := db.GetBytes(ctx, "bucket", "empty")
	require.NoError(t, err)
	require.Empty(t, raw)

	require.NoError(t, db.Delete(ctx, "bucket", "k"))
	require.NoError(t, db.Delete(ctx, "bucket", "missing"))
	require.ErrorIs(t, db.Delete(ctx, "missing-bucket", "k"), ErrNotFound)

	_, err = db.GetBytes(ctx, "bucket", "missing")
	require.ErrorIs(t, err, ErrNotFound)
	require.ErrorIs(t, db.Get(ctx, "missing-bucket", "k", &got), ErrNotFound)

	exists, err := db.KeyExists(ctx, "bucket", "empty")
	require.NoError(t, err)
	require.True(t, exists)

	// An empty bucket name under an empty root has no name to create.
	require.Error(t, db.Set(ctx, "", "k", "v"))
}

func TestSinkCanceledPaths(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	v := reflect.ValueOf(&User{})
	items := item{value: &v}

	var list []User
	ls, err := newListSink(nil, &list)
	require.NoError(t, err)
	require.ErrorIs(t, ls.add(ctx, items), context.Canceled)
	require.ErrorIs(t, ls.flush(ctx), context.Canceled)

	fs, err := newFirstSink(nil, &User{})
	require.NoError(t, err)
	require.ErrorIs(t, fs.add(ctx, items), context.Canceled)
	fs.found = true
	fs.pending = &v
	require.ErrorIs(t, fs.flush(ctx), context.Canceled)

	cs, err := newCountSink(nil, &User{})
	require.NoError(t, err)
	require.ErrorIs(t, cs.add(ctx, items), context.Canceled)
	require.ErrorIs(t, cs.flush(ctx), context.Canceled)

	ds, err := newDeleteSink(nil, &User{})
	require.NoError(t, err)
	require.ErrorIs(t, ds.add(ctx, items), context.Canceled)
	require.ErrorIs(t, ds.flush(ctx), context.Canceled)

	raw, _, err := newRawSink(nil)
	require.NoError(t, err)
	require.ErrorIs(t, raw.add(ctx, items), context.Canceled)
	require.ErrorIs(t, raw.flush(ctx), context.Canceled)

	es, err := newEachSink(&User{})
	require.NoError(t, err)
	es.execFn = func(any) error { return nil }
	require.ErrorIs(t, es.add(ctx, items), context.Canceled)
	require.ErrorIs(t, es.flush(ctx), context.Canceled)
}

func corruptRecordValue(t *testing.T, store *Store, bucket, idField string, idValue any) {
	t.Helper()
	n := withCodec(store, testFallbackCodec).(*node)
	id, err := n.keyBytes(idValue, keyDomainID)
	require.NoError(t, err)
	require.NoError(t, n.s.bolt.Update(func(tx *bolt.Tx) error {
		b := n.getBucket(tx, bucket)
		require.NotNil(t, b)
		return b.Put(id, []byte("not-json"))
	}))
	_ = idField
}

func deleteRecordValue(t *testing.T, store *Store, bucket string, idValue any) {
	t.Helper()
	n := withCodec(store, testFallbackCodec).(*node)
	id, err := n.keyBytes(idValue, keyDomainID)
	require.NoError(t, err)
	require.NoError(t, n.s.bolt.Update(func(tx *bolt.Tx) error {
		b := n.getBucket(tx, bucket)
		require.NotNil(t, b)
		return b.Delete(id)
	}))
}

func TestCorruptRecordErrors(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	user := &User{Name: "corrupt", Slug: "corrupt"}
	require.NoError(t, db.Save(ctx, user))

	// Every read path that decodes a matched record must surface the codec
	// error instead of silently returning zero values.
	corruptRecordValue(t, db, "User", "ID", user.ID)

	var one User
	require.Error(t, db.One(ctx, "ID", user.ID, &one))
	require.Error(t, db.One(ctx, "Name", "corrupt", &one))
	require.Error(t, db.Find(ctx, "Name", "corrupt", &[]User{}))
	require.Error(t, db.AllByIndex(ctx, "Name", &[]User{}))
	require.Error(t, db.Range(ctx, "Name", "a", "z", &[]User{}))
	require.Error(t, db.Prefix(ctx, "Name", "cor", &[]User{}))
	require.Error(t, db.Select(q.Eq("Name", "corrupt")).Find(ctx, &[]User{}))
	_, err := db.Select(q.Eq("Name", "corrupt")).Count(ctx, &User{})
	require.Error(t, err)
	require.Error(t, db.Select(q.Eq("Name", "corrupt")).Delete(ctx, &User{}))
}

func TestIndexPointsAtMissingRecord(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	user := &User{Name: "ghost", Slug: "ghost"}
	require.NoError(t, db.Save(ctx, user))
	deleteRecordValue(t, db, "User", user.ID)

	var got User
	require.ErrorIs(t, db.One(ctx, "ID", user.ID, &got), ErrNotFound)
	require.ErrorIs(t, db.One(ctx, "Name", "ghost", &got), ErrNotFound)
	require.ErrorIs(t, db.Find(ctx, "Name", "ghost", &[]User{}), ErrNotFound)
	require.ErrorIs(t, db.AllByIndex(ctx, "Name", &[]User{}), ErrNotFound)
	require.ErrorIs(t, db.Range(ctx, "Name", "a", "z", &[]User{}), ErrNotFound)
	require.ErrorIs(t, db.Prefix(ctx, "Name", "gh", &[]User{}), ErrNotFound)
	require.ErrorIs(t, db.DeleteStruct(ctx, &User{ID: user.ID}), ErrNotFound)
}

type errorCodec struct{}

func (errorCodec) Marshal(any) ([]byte, error) { return nil, errors.New("marshal failed") }
func (errorCodec) Unmarshal([]byte, any) error { return errors.New("unmarshal failed") }
func (errorCodec) Name() string                { return "error-codec" }

type marshalErrorRecord struct {
	ID   int `tempest:"id"`
	Name string
}

func TestSaveMarshalError(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	rec := &marshalErrorRecord{ID: 1, Name: "x"}
	require.Error(t, withCodec(db, errorCodec{}).Save(ctx, rec))
}

func TestInitCodecMismatch(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	user := &User{Name: "codec", Slug: "codec"}
	require.NoError(t, db.Save(ctx, user))
	require.NoError(t, db.bolt.Update(func(tx *bolt.Tx) error {
		meta := tx.Bucket([]byte(bucketName(user))).Bucket([]byte(metadataBucket))
		return meta.Put([]byte(metaSchema), []byte("another-layout"))
	}))

	require.ErrorIs(t, db.Init(ctx, &User{}), ErrSchemaMismatch)
}

func TestReIndexCorruptRecord(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	user := &User{Name: "broken", Slug: "broken"}
	require.NoError(t, db.Save(ctx, user))
	corruptRecordValue(t, db, "User", "ID", user.ID)

	require.Error(t, db.ReIndex(ctx, &User{}))
}

func TestQueryInsideTransactions(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	user := &User{Name: "tx", Slug: "tx"}
	require.NoError(t, db.Save(ctx, user))

	require.NoError(t, db.ReadTransaction(ctx, func(n Node) error {
		var got []User
		if err := n.Select(q.Eq("Name", "tx")).Find(ctx, &got); err != nil {
			return err
		}
		if len(got) != 1 {
			return errors.New("expected one record")
		}
		_, err := n.Select().Count(ctx, &User{})
		return err
	}))

	require.NoError(t, db.WriteTransaction(ctx, func(n Node) error {
		_, err := n.Select().Count(ctx, &User{})
		if err != nil {
			return err
		}
		// A delete sink runs inside the caller's write transaction.
		return n.Select(q.Eq("Name", "tx")).Delete(ctx, &User{})
	}))

	var remaining []User
	require.NoError(t, db.All(ctx, &remaining))
	require.Empty(t, remaining)
}

func TestAEADHelperFallbacks(t *testing.T) {
	var nilEnc *encState
	plain := []byte("plain")
	sealed, err := nilEnc.seal(plain)
	require.NoError(t, err)
	require.Equal(t, plain, sealed)
	opened, err := nilEnc.open(plain)
	require.NoError(t, err)
	require.Equal(t, plain, opened)
	sealed, err = nilEnc.sealValues(plain)
	require.NoError(t, err)
	require.Equal(t, plain, sealed)
	opened, err = nilEnc.openValues(plain)
	require.NoError(t, err)
	require.Equal(t, plain, opened)
	sealed, err = nilEnc.sealMetadata(plain)
	require.NoError(t, err)
	require.Equal(t, plain, sealed)
	opened, err = nilEnc.openMetadata(plain)
	require.NoError(t, err)
	require.Equal(t, plain, opened)
	sealed, err = nilEnc.sealKey(plain, keyDomainIndex)
	require.NoError(t, err)
	require.Equal(t, plain, sealed)
	opened, err = nilEnc.openKey(plain, keyDomainIndex)
	require.NoError(t, err)
	require.Equal(t, plain, opened)

	// Unknown key domains are rejected only when key encryption is on.
	enc := &encState{encKeys: true, sivs: map[string]*crypto.SIVNameCipher{}}
	_, err = enc.sealKey(plain, "bogus")
	require.ErrorIs(t, err, ErrInvalidConfig)
	_, err = enc.openKey(plain, "bogus")
	require.ErrorIs(t, err, ErrInvalidConfig)
	// Empty keys pass through even with key encryption enabled.
	sealed, err = enc.sealKey(nil, keyDomainIndex)
	require.NoError(t, err)
	require.Nil(t, sealed)

	require.Nil(t, encFromNode(nil))
	require.Nil(t, encFromNode(&node{}))
	var nilNode *node
	require.Nil(t, nilNode.nodeEnc())

	_, _, err = decodeMarker([]byte("garbage"))
	require.Error(t, err)

	// Plaintext nodes pass values and keys through unchanged.
	db, cleanup := createDB(t)
	defer cleanup()
	n := withCodec(db, testFallbackCodec).(*node)
	require.Nil(t, n.nodeEnc())
	sealed, err = n.seal([]byte("v"))
	require.NoError(t, err)
	require.Equal(t, []byte("v"), sealed)
	key, err := n.keyBytes("k", keyDomainIndex)
	require.NoError(t, err)
	require.Equal(t, []byte("k"), key)
	_, err = n.keyBytes(make(chan int), keyDomainIndex)
	require.Error(t, err)
	_, _, _, err = n.loadMarker(context.Background())
	require.NoError(t, err)
	_, err = n.hasUserData(context.Background())
	require.NoError(t, err)
}

func TestCoerceKeyValue(t *testing.T) {
	require.Nil(t, coerceKeyValue(nil, nil))
	require.Equal(t, "x", coerceKeyValue("x", nil))

	fieldValue := reflect.ValueOf(uint64(0))
	field := &fieldConfig{Value: &fieldValue}
	// Same numeric class converts.
	require.Equal(t, uint64(5), coerceKeyValue(int(5), field))
	// Different class does not.
	require.Equal(t, "5", coerceKeyValue("5", field))
	// Nil field value leaves the value untouched.
	require.Equal(t, int(5), coerceKeyValue(int(5), &fieldConfig{}))
}

func TestFinderMissingBuckets(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	require.NoError(t, db.Init(ctx, &User{}))
	require.NoError(t, db.Drop(ctx, &User{}))

	var got User
	require.ErrorIs(t, db.One(ctx, "Name", "x", &got), ErrNotFound)
	require.ErrorIs(t, db.Find(ctx, "Name", "x", &[]User{}), ErrNotFound)
	require.ErrorIs(t, db.AllByIndex(ctx, "Name", &[]User{}), ErrNotFound)
	require.ErrorIs(t, db.DeleteStruct(ctx, &User{ID: 1}), ErrNotFound)

	var users []User
	require.NoError(t, db.Range(ctx, "Name", "a", "z", &users))
	require.Empty(t, users)
	require.NoError(t, db.Prefix(ctx, "Name", "a", &users))
	require.Empty(t, users)
}

func TestResolveIndexesUnknownKind(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()
	require.NoError(t, db.Save(ctx, &User{Name: "x", Slug: "x"}))

	n := withCodec(db, testFallbackCodec).(*node)
	require.NoError(t, n.s.bolt.View(func(tx *bolt.Tx) error {
		b := n.getBucket(tx, "User")
		require.NotNil(t, b)
		_, err := resolveIndexes(b, &structConfig{Fields: map[string]*fieldConfig{
			"X": {Index: "unsupported"},
		}})
		require.ErrorIs(t, err, ErrIdxNotFound)
		return nil
	}))
}

func TestHasUserDataBranches(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()
	n := withCodec(db, testFallbackCodec).(*node)

	_, err := n.hasUserData(ctx)
	require.NoError(t, err)

	require.NoError(t, db.Save(ctx, &User{Name: "x", Slug: "x"}))
	has, err := n.hasUserData(ctx)
	require.NoError(t, err)
	require.True(t, has)

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = n.hasUserData(canceled)
	require.ErrorIs(t, err, context.Canceled)
}

func TestIncrementCorruptCounter(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()
	require.NoError(t, db.Save(ctx, &User{Name: "first", Slug: "first"}))

	n := withCodec(db, testFallbackCodec).(*node)
	require.NoError(t, n.s.bolt.Update(func(tx *bolt.Tx) error {
		b := n.getBucket(tx, "User")
		meta := b.Bucket([]byte(metadataBucket))
		require.NotNil(t, meta)
		return meta.Put([]byte("IDcounter"), []byte{1, 2, 3})
	}))

	require.Error(t, db.Save(ctx, &User{Name: "second", Slug: "second"}))
}

func TestCompareValueKinds(t *testing.T) {
	s := &sorter{node: &node{ser: serializerSetWithHook(testFallbackCodec)}}
	less := func(a, b any) int { return s.compareValue(reflect.ValueOf(a), reflect.ValueOf(b)) }

	// Signed, unsigned and float.
	require.Equal(t, -1, less(int64(1), int64(2)))
	require.Equal(t, 0, less(int64(2), int64(2)))
	require.Equal(t, 1, less(int64(3), int64(2)))
	require.Equal(t, -1, less(uint64(1), uint64(2)))
	require.Equal(t, 1, less(uint64(3), uint64(2)))
	require.Equal(t, -1, less(1.5, 2.5))
	require.Equal(t, 1, less(3.5, 2.5))

	// Strings and booleans.
	require.Equal(t, -1, less("a", "b"))
	require.Equal(t, 1, less("c", "b"))
	require.Equal(t, 0, less("a", "a"))
	require.Equal(t, -1, less(false, true))
	require.Equal(t, 1, less(true, false))
	require.Equal(t, 0, less(true, true))

	// time.Time uses Equal/Before instead of the JSON fallback.
	now := time.Now()
	require.Equal(t, 0, less(now, now))
	require.Equal(t, -1, less(now.Add(-time.Second), now))
	require.Equal(t, 1, less(now.Add(time.Second), now))

	// Invalid values sort first (or last when compared against a valid one).
	var invalid reflect.Value
	require.Equal(t, 1, s.compareValue(reflect.ValueOf(1), invalid))
	require.Equal(t, -1, s.compareValue(invalid, reflect.ValueOf(1)))
	require.Equal(t, -1, s.compareValue(invalid, invalid))

	// The default branch encodes through the codec's key encoder.
	require.Equal(t, 0, less(map[string]int{"a": 1}, map[string]int{"a": 1}))
	require.NotZero(t, less(map[string]int{"a": 2}, map[string]int{"a": 1}))
	require.NoError(t, s.compareErr)
}

func TestSinkHelpers(t *testing.T) {
	ctx := context.Background()

	// listSink bucket name, reset, add and flush.
	var list []User
	ls, err := newListSink(nil, &list)
	require.NoError(t, err)
	require.Equal(t, "User", ls.bucketName())
	require.True(t, ls.needsValue())
	ls.reset()
	require.True(t, ls.slice().IsValid())
	require.Zero(t, ls.slice().Len())

	v := reflect.ValueOf(&User{ID: 1, Name: "n"})
	ls.add(ctx, item{value: &v})
	require.NoError(t, ls.flush(ctx))
	require.Len(t, list, 1)

	// firstSink.
	dest := User{}
	fs, err := newFirstSink(nil, &dest)
	require.NoError(t, err)
	require.Equal(t, "User", fs.bucketName())
	require.True(t, fs.needsValue())
	require.ErrorIs(t, fs.flush(ctx), ErrNotFound)
	require.NoError(t, fs.add(ctx, item{value: &v}))
	require.NoError(t, fs.flush(ctx))
	require.Equal(t, 1, dest.ID)

	// countSink.
	cs, err := newCountSink(nil, &User{})
	require.NoError(t, err)
	require.Equal(t, "User", cs.bucketName())
	require.False(t, cs.needsValue())
	require.NoError(t, cs.add(ctx, item{}))
	require.Equal(t, 1, cs.counter)
	require.NoError(t, cs.flush(ctx))

	// deleteSink.
	ds, err := newDeleteSink(nil, &User{})
	require.NoError(t, err)
	require.Equal(t, "User", ds.bucketName())
	require.False(t, ds.needsValue())
	// A bulk delete that matched nothing is a no-op, not an error: a cleanup
	// sweep whose predicate finds nothing is a normal outcome.
	require.NoError(t, ds.flush(ctx))
	require.NoError(t, ds.add(ctx, item{k: []byte("k")}))
	require.Len(t, ds.pending, 1)

	// rawSink and matchedRawSink.
	raw, sink, err := newRawSink(nil)
	require.NoError(t, err)
	require.Empty(t, raw.bucketName())
	require.False(t, raw.needsValue())
	require.NoError(t, raw.add(ctx, item{k: []byte("k"), v: []byte("v")}))
	require.Equal(t, [][]byte{[]byte("v")}, raw.results)
	require.NoError(t, raw.flush(ctx))
	require.False(t, sink.needsValue())

	var collected []byte
	raw.execFn = func(k, v []byte) error {
		collected = append(collected, v...)
		return nil
	}
	require.NoError(t, raw.add(ctx, item{k: []byte("k"), v: []byte("w")}))
	require.Equal(t, []byte("w"), collected)

	_, matched, err := newRawSink(&User{})
	require.NoError(t, err)
	require.Equal(t, "User", matched.bucketName())
	require.True(t, matched.needsValue())
	mrs := matched.(*matchedRawSink)
	require.True(t, mrs.elem().IsValid())

	// eachSink.
	es, err := newEachSink(&User{})
	require.NoError(t, err)
	require.Equal(t, "User", es.bucketName())
	require.True(t, es.needsValue())
	var seen any
	es.execFn = func(v any) error { seen = v; return nil }
	require.NoError(t, es.add(ctx, item{value: &v}))
	require.IsType(t, &User{}, seen)
	require.NoError(t, es.flush(ctx))
}

func TestIsZeroBranches(t *testing.T) {
	require.True(t, isZero(nil))
	var invalid reflect.Value
	require.True(t, isZero(&invalid))

	zero := reflect.ValueOf(0)
	require.True(t, isZero(&zero))
	nonZero := reflect.ValueOf(1)
	require.False(t, isZero(&nonZero))
}

func TestPrefixQueryVariants(t *testing.T) {
	ctx := context.Background()
	db, cleanup := createDB(t)
	defer cleanup()

	for _, name := range []string{"alpha", "alpine", "beta", "alps"} {
		u := User{Name: name, Group: "Staff"}
		require.NoError(t, db.Save(ctx, &u))
	}

	// Indexed prefix.
	var users []User
	require.NoError(t, db.Prefix(ctx, "Name", "alp", &users))
	require.Len(t, users, 3)

	users = nil
	require.NoError(t, db.Prefix(ctx, "Name", "alp", &users, Limit(1)))
	require.Len(t, users, 1)

	users = nil
	require.NoError(t, db.Prefix(ctx, "Name", "alp", &users, Reverse()))
	require.Len(t, users, 3)

	// No match on an indexed prefix.
	users = nil
	require.ErrorIs(t, db.Prefix(ctx, "Name", "zzz", &users), ErrNotFound)

	// Unindexed prefix falls back to a scan.
	users = nil
	require.NoError(t, db.Prefix(ctx, "Group", "Sta", &users))
	require.Len(t, users, 4)
}
