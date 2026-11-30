package series

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/malivvan/tempest/internal"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func openBlockStoreForCoverage(t *testing.T, root []byte, seed byte, block time.Duration) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ts-block.db")
	store, _ := openStoreAtPath(t, path, root, Config{
		Secret:        testKey(seed),
		BlockDuration: int64(block),
	})
	return store
}

func TestBlockPointAndInsertBlockPoint(t *testing.T) {
	ctx := context.Background()
	store := openBlockStoreForCoverage(t, []byte(internal.SERIES), 71, 10*time.Second)
	series := store.Series("s")

	for _, ts := range []int64{0, 5 * int64(time.Second), 15 * int64(time.Second)} {
		require.NoError(t, series.Insert(ctx, Point{Timestamp: ts, Value: float64(ts)}))
	}

	require.NoError(t, store.b.View(func(tx *bolt.Tx) error {
		bucket, err := store.seriesBucket(tx, "s")
		require.NoError(t, err)
		first, ok, err := store.blockPoint(bucket, false)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, int64(0), first.Timestamp)

		last, ok, err := store.blockPoint(bucket, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, 15*int64(time.Second), last.Timestamp)
		return nil
	}))

	// Empty series bucket returns no point.
	require.NoError(t, store.b.Update(func(tx *bolt.Tx) error {
		bucket, err := store.createSeriesBucket(tx, "empty")
		require.NoError(t, err)
		_, ok, err := store.blockPoint(bucket, false)
		require.NoError(t, err)
		require.False(t, ok)
		_, ok, err = store.blockPoint(bucket, true)
		require.NoError(t, err)
		require.False(t, ok)
		return nil
	}))

	// Direct single-point block insertion and replacement.
	require.NoError(t, store.b.Update(func(tx *bolt.Tx) error {
		bucket, err := store.createSeriesBucket(tx, "direct")
		require.NoError(t, err)

		added, err := store.insertBlockPoint(ctx, bucket, Point{Timestamp: 1, Value: 1})
		require.NoError(t, err)
		require.Equal(t, 1, added)

		added, err = store.insertBlockPoint(ctx, bucket, Point{Timestamp: 1, Value: 2})
		require.NoError(t, err)
		require.Equal(t, 0, added)
		return nil
	}))

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	require.NoError(t, store.b.Update(func(tx *bolt.Tx) error {
		bucket, err := store.createSeriesBucket(tx, "cancel")
		require.NoError(t, err)
		_, err = store.insertBlockPoint(canceled, bucket, Point{Timestamp: 1})
		require.ErrorIs(t, err, context.Canceled)
		return nil
	}))
}

func TestHasDataBranches(t *testing.T) {
	ctx := context.Background()

	// Rootless store: only non-marker metadata entries indicate data.
	store, db := openTestStore(t, nil)
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		meta, err := store.metaBucket(tx, true)
		if err != nil {
			return err
		}
		return meta.Put([]byte(markerKey), []byte{1})
	}))
	has, err := store.hasData(db)
	require.NoError(t, err)
	require.False(t, has)

	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		meta, err := store.metaBucket(tx, true)
		if err != nil {
			return err
		}
		return meta.Put([]byte("series"), []byte("meta"))
	}))
	has, err = store.hasData(db)
	require.NoError(t, err)
	require.True(t, has)

	// Rooted store: an empty root and a root with only the metadata bucket
	// hold no series.
	rooted, rootDB := openTestStore(t, []byte(internal.SERIES))
	require.NoError(t, rootDB.Update(func(tx *bolt.Tx) error {
		_, err := rooted.createRootBucket(tx)
		return err
	}))
	has, err = rooted.hasData(rootDB)
	require.NoError(t, err)
	require.False(t, has)

	require.NoError(t, rootDB.Update(func(tx *bolt.Tx) error {
		meta, err := rooted.metaBucket(tx, true)
		if err != nil {
			return err
		}
		if err := meta.Put([]byte(markerKey), []byte{1}); err != nil {
			return err
		}
		root := rooted.rootBucket(tx)
		_, err = root.CreateBucket([]byte("series"))
		return err
	}))
	has, err = rooted.hasData(rootDB)
	require.NoError(t, err)
	require.True(t, has)

	_ = ctx
}

func TestRetentionMetadataAndDuplicates(t *testing.T) {
	ctx := context.Background()
	store, _ := openTestStore(t, []byte(internal.SERIES))
	series := store.Series("s")

	for i := int64(1); i <= 3; i++ {
		require.NoError(t, series.Insert(ctx, Point{Timestamp: int64(time.Second) * i, Value: float64(i)}))
	}

	require.ErrorIs(t, series.SetRetention(ctx, Retention{MaxAge: -1}), ErrInvalidRetention)
	require.NoError(t, series.SetRetention(ctx, Retention{MaxPoints: 2}))
	ret, err := series.Retention(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, ret.MaxPoints)

	// The next insert prunes the oldest point.
	require.NoError(t, series.Insert(ctx, Point{Timestamp: 4 * int64(time.Second), Value: 4}))
	count, err := series.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)

	// Duplicate timestamps replace the value without growing the series.
	require.NoError(t, series.Insert(ctx, Point{Timestamp: 4 * int64(time.Second), Value: 40}))
	count, err = series.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	point, err := series.Get(ctx, 4*int64(time.Second))
	require.NoError(t, err)
	require.Equal(t, 40.0, point.Value)

	// MaxAge retention is enforced on demand.
	require.NoError(t, series.SetRetention(ctx, Retention{MaxAge: 2 * time.Second}))
	removed, err := series.EnforceRetention(ctx, 10*int64(time.Second))
	require.NoError(t, err)
	require.Equal(t, 2, removed)

	// Metadata survives SetLabels, and an empty series is a no-op.
	require.NoError(t, series.SetLabels(ctx, map[string]string{"host": "a"}))
	labels, err := series.Labels(ctx)
	require.NoError(t, err)
	require.Equal(t, "a", labels["host"])
	removed, err = store.Series("missing").EnforceRetention(ctx, 0)
	require.NoError(t, err)
	require.Zero(t, removed)
}

func TestLogicalNameEncrypted(t *testing.T) {
	ctx := context.Background()
	store, _ := openStoreAtPath(t, filepath.Join(t.TempDir(), "names.db"), []byte(internal.SERIES), Config{
		Secret:             testKey(72),
		EncryptSeriesNames: true,
	})
	require.NoError(t, store.Series("plain").Insert(ctx, Point{Timestamp: 1, Value: 1}))

	physical, err := store.bucketKey("plain")
	require.NoError(t, err)
	name, err := store.logicalName(physical)
	require.NoError(t, err)
	require.Equal(t, "plain", name)

	_, err = store.logicalName([]byte("not-a-sealed-name"))
	require.Error(t, err)

	// A plaintext store maps names one-to-one.
	plain, _ := openTestStore(t, []byte(internal.SERIES))
	key, err := plain.bucketKey("name")
	require.NoError(t, err)
	require.Equal(t, []byte("name"), key)
	name, err = plain.logicalName(key)
	require.NoError(t, err)
	require.Equal(t, "name", name)
	name, err = (*Store)(nil).logicalName([]byte("x"))
	require.NoError(t, err)
	require.Equal(t, "x", name)
}

func TestCreateSeriesBucketErrors(t *testing.T) {
	store, db := openTestStore(t, []byte(internal.SERIES))
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		_, err := store.createSeriesBucket(tx, "")
		require.Error(t, err)
		return nil
	}))

	// A rooted store creates the root on demand.
	rooted, rootDB := openTestStore(t, []byte("root"))
	require.NoError(t, rootDB.Update(func(tx *bolt.Tx) error {
		b, err := rooted.createSeriesBucket(tx, "s")
		require.NoError(t, err)
		require.NotNil(t, b)
		return nil
	}))
}

func TestEncryptedVerifyRotateAndMetadataWrites(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "enc-meta.db")
	store, db := openStoreAtPath(t, path, []byte(internal.SERIES), Config{
		Secret:        testKey(90),
		EncryptValues: true,
	})
	series := store.Series("s")
	require.NoError(t, series.Insert(ctx, Point{Timestamp: 1, Value: 1}))
	require.NoError(t, series.SetLabels(ctx, map[string]string{"host": "a"}))
	labels, err := series.Labels(ctx)
	require.NoError(t, err)
	require.Equal(t, "a", labels["host"])
	require.NoError(t, store.VerifyAll(ctx))

	// Duplicate inserts change nothing; the next new point updates the count.
	require.NoError(t, series.Insert(ctx, Point{Timestamp: 1, Value: 2}))
	count, err := series.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	require.NoError(t, series.Insert(ctx, Point{Timestamp: 2, Value: 2}))
	count, err = series.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)

	// Rotating the value key keeps the series readable.
	require.NoError(t, store.RotateAll(ctx, testKey(91)))
	require.NoError(t, store.VerifyAll(ctx))
	count, err = series.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)

	// A corrupted point value fails verification.
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		b, err := store.seriesBucket(tx, "s")
		if err != nil {
			return err
		}
		c := b.Cursor()
		key, value := c.First()
		require.NotNil(t, key)
		corrupt := append([]byte(nil), value...)
		corrupt[len(corrupt)-1] ^= 0xff
		return b.Put(key, corrupt)
	}))
	require.Error(t, store.VerifyAll(ctx))
}

func TestEncStatePassthrough(t *testing.T) {
	plain := []byte("plain")

	var nilState *encState
	sealed, err := nilState.seal(plain)
	require.NoError(t, err)
	require.Equal(t, plain, sealed)
	opened, err := nilState.open(plain)
	require.NoError(t, err)
	require.Equal(t, plain, opened)

	// A state without a keychain is also a passthrough.
	empty := &encState{}
	sealed, err = empty.seal(plain)
	require.NoError(t, err)
	require.Equal(t, plain, sealed)
	opened, err = empty.open(plain)
	require.NoError(t, err)
	require.Equal(t, plain, opened)
}

func TestStoreBytesAndEncStateHelpers(t *testing.T) {
	var nilStore *Store
	_, err := nilStore.sealBytes([]byte("x"))
	require.ErrorIs(t, err, ErrAuthFailed)
	_, err = nilStore.openBytes([]byte("x"))
	require.ErrorIs(t, err, ErrAuthFailed)
	require.Nil(t, nilStore.encState())

	store, _ := openTestStore(t, nil)
	require.Nil(t, store.encState())

	sealed, err := store.sealBytes([]byte("x"))
	require.NoError(t, err)
	require.Equal(t, []byte("x"), sealed)
	opened, err := store.openBytes(sealed)
	require.NoError(t, err)
	require.Equal(t, []byte("x"), opened)
}

func TestDeleteBucketVariants(t *testing.T) {
	ctx := context.Background()

	// Rootless store.
	store, db := openTestStore(t, nil)
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		require.NoError(t, store.deleteBucket(tx, []byte("missing")))
		if _, err := tx.CreateBucket([]byte("present")); err != nil {
			return err
		}
		require.NoError(t, store.deleteBucket(tx, []byte("present")))
		require.Nil(t, tx.Bucket([]byte("present")))
		return nil
	}))

	// Store with a root bucket.
	rootStore, rootDB := openTestStore(t, []byte(internal.SERIES))
	require.NoError(t, rootDB.Update(func(tx *bolt.Tx) error {
		require.NoError(t, rootStore.deleteBucket(tx, []byte("missing")))
		root, err := tx.CreateBucketIfNotExists([]byte(internal.SERIES))
		require.NoError(t, err)
		if _, err := root.CreateBucket([]byte("present")); err != nil {
			return err
		}
		require.NoError(t, rootStore.deleteBucket(tx, []byte("present")))
		require.Nil(t, root.Bucket([]byte("present")))
		return nil
	}))

	// Deleting a real series bucket works end to end.
	require.NoError(t, rootStore.Series("series").Insert(ctx, Point{Timestamp: 1, Value: 1}))
	require.NoError(t, rootDB.Update(func(tx *bolt.Tx) error {
		key, err := rootStore.bucketKey("series")
		if err != nil {
			return err
		}
		return rootStore.deleteBucket(tx, key)
	}))
}

func TestHasData(t *testing.T) {
	store, db := openTestStore(t, []byte(internal.SERIES))
	has, err := store.hasData(db)
	require.NoError(t, err)
	require.False(t, has)

	require.NoError(t, store.Series("s").Insert(context.Background(), Point{Timestamp: 1, Value: 1}))
	has, err = store.hasData(db)
	require.NoError(t, err)
	require.True(t, has)

	// Rootless stores only inspect the metadata bucket.
	rootless, rootlessDB := openTestStore(t, nil)
	has, err = rootless.hasData(rootlessDB)
	require.NoError(t, err)
	require.False(t, has)
}

func openTodoStore(t *testing.T, cfg Config) (*Store, *bolt.DB) {
	t.Helper()

	db, err := bolt.Open(filepath.Join(t.TempDir(), "todo.db"), 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	store, err := Open(context.Background(), db, cfg)
	require.NoError(t, err)
	return store, db
}

// TestConcurrentRotationAndAccess guards T1: rotation must not race with reads
// and writes. Run this test with -race.
func TestConcurrentRotationAndAccess(t *testing.T) {
	ctx := context.Background()
	store, _ := openTodoStore(t, Config{Secret: testKey(50), EncryptValues: true, Root: [][]byte{[]byte(internal.SERIES)}})
	se := store.Series("cpu")
	require.NoError(t, se.Insert(ctx, Point{Timestamp: 1, Value: 1}))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(3)

	go func() {
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
			}
			_, _ = se.Range(ctx, 0, 100)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = se.Insert(ctx, Point{Timestamp: int64(i % 50), Value: float64(i)})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			_ = store.RotateAll(ctx, testKey(byte(51+i%3)))
		}
	}()

	time.Sleep(150 * time.Millisecond)
	close(stop)
	wg.Wait()
}

// TestRotateAllRollsBackOnFailure guards T3: a failed rotation must leave the
// whole store readable with the old key.
func TestRotateAllRollsBackOnFailure(t *testing.T) {
	ctx := context.Background()
	root := [][]byte{[]byte(internal.SERIES)}
	key1, key2 := testKey(55), testKey(56)
	path := filepath.Join(t.TempDir(), "rollback.db")

	db, err := bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	store, err := Open(ctx, db, Config{Secret: key1, EncryptValues: true, Root: root})
	require.NoError(t, err)

	require.NoError(t, store.Series("a").Insert(ctx, Point{Timestamp: 1, Value: 1}))
	require.NoError(t, store.Series("b").Insert(ctx, Point{Timestamp: 1, Value: 2}))

	// Corrupt the second series so the rotation aborts after rewriting "a".
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte(internal.SERIES)).Bucket([]byte("b"))
		key := encodeKey(1)
		// Copy before mutating: bucket.Get returns a slice into bbolt's mmap,
		// and writing to it corrupts the mapped file (and faults under a
		// CGO-free build) instead of staging a change in the transaction.
		raw := append([]byte(nil), bucket.Get(key[:])...)
		require.NotNil(t, raw)
		raw[len(raw)-1] ^= 0xFF
		return bucket.Put(key[:], raw)
	}))

	err = store.RotateAll(ctx, key2)
	require.ErrorIs(t, err, ErrAuthFailed)

	// "a" was rewritten inside the aborted transaction, so it must still hold
	// its old-key ciphertext.
	points, err := store.Series("a").Range(ctx, 0, 10)
	require.NoError(t, err)
	require.Equal(t, []Point{{1, 1}}, points)

	require.NoError(t, store.Close())
	require.NoError(t, db.Close())

	// The old key still opens the store; the marker was never rewritten.
	db, err = bolt.Open(path, 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	store, err = Open(ctx, db, Config{Secret: key1, EncryptValues: true, Root: root})
	require.NoError(t, err)
	points, err = store.Series("a").Range(ctx, 0, 10)
	require.NoError(t, err)
	require.Equal(t, []Point{{1, 1}}, points)
	require.NoError(t, store.Close())
	require.NoError(t, db.Close())
}

// TestZeroRetentionDoesNotScan guards T4: a zero policy must not read (or
// decrypt) the bucket.
func TestZeroRetentionDoesNotScan(t *testing.T) {
	ctx := context.Background()
	store, db := openTodoStore(t, Config{Root: [][]byte{[]byte(internal.SERIES)}})

	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte("plain"))
		if err != nil {
			return err
		}
		for i := 0; i < 10; i++ {
			key := encodeKey(int64(i))
			if err := bucket.Put(key[:], []byte("x")); err != nil {
				return err
			}
		}
		n, err := store.pruneSeriesBucket(ctx, bucket, Retention{}, 0)
		require.NoError(t, err)
		require.Zero(t, n)
		count := 0
		cursor := bucket.Cursor()
		for key, _ := cursor.First(); key != nil; key, _ = cursor.Next() {
			count++
		}
		require.Equal(t, 10, count)

		// A garbage block would fail to decrypt; the zero policy must return
		// before openBlock is ever called.
		blocks, err := tx.CreateBucketIfNotExists([]byte("blocks"))
		if err != nil {
			return err
		}
		key := encodeKey(0)
		if err := blocks.Put(key[:], []byte("not a sealed block")); err != nil {
			return err
		}
		n, err = store.pruneSeriesBucket(ctx, blocks, Retention{}, 0)
		require.NoError(t, err)
		require.Zero(t, n)
		return nil
	}))
}

// TestEncryptionRequiresRoot guards T5: at the database root encrypted stores
// cannot tell series buckets from unrelated top-level buckets.
func TestEncryptionRequiresRoot(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "root.db"), 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = Open(context.Background(), db, Config{Secret: testKey(60), EncryptValues: true})
	require.ErrorIs(t, err, ErrInvalidConfig)

	// Plaintext DB-root stores remain supported.
	store, err := Open(context.Background(), db, Config{})
	require.NoError(t, err)
	require.Nil(t, store.Root())
}

// TestEmptyRootSegmentsDoNotPanic guards T7.
func TestEmptyRootSegmentsDoNotPanic(t *testing.T) {
	ctx := context.Background()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "empty-root.db"), 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	store, err := Open(ctx, db, Config{Root: [][]byte{{}}})
	require.NoError(t, err)
	require.Nil(t, store.Root(), "empty segments are filtered out")
	require.NoError(t, store.Series("s").Insert(ctx, Point{Timestamp: 1, Value: 1}))

	_, err = Open(ctx, db, Config{Root: [][]byte{{}}, Secret: testKey(61), EncryptValues: true})
	require.ErrorIs(t, err, ErrInvalidConfig)
}

// TestDeleteSeriesNeverEscapesAMissingRoot guards T6.
func TestDeleteSeriesNeverEscapesAMissingRoot(t *testing.T) {
	ctx := context.Background()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "missing-root.db"), 0600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	// An unrelated top-level bucket that happens to share the series name.
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		bucket, err := tx.CreateBucket([]byte("cpu"))
		if err != nil {
			return err
		}
		return bucket.Put([]byte("keep"), []byte("me"))
	}))

	store, err := Open(ctx, db, Config{Root: [][]byte{[]byte("missing")}})
	require.NoError(t, err)

	err = store.DeleteSeries(ctx, "cpu")
	require.ErrorIs(t, err, ErrNotFound)

	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		bucket := tx.Bucket([]byte("cpu"))
		require.NotNil(t, bucket, "unrelated top-level bucket was deleted")
		require.Equal(t, []byte("me"), bucket.Get([]byte("keep")))
		return nil
	}))
}

// TestEncryptValuesOffKeepsValuesPlaintext guards T8.
func TestEncryptValuesOffKeepsValuesPlaintext(t *testing.T) {
	ctx := context.Background()
	root := []byte(internal.SERIES)
	store, db := openTodoStore(t, Config{Secret: testKey(62), EncryptSeriesNames: true, Root: [][]byte{root}})

	const ts = int64(42)
	require.NoError(t, store.Series("names-only").Insert(ctx, Point{Timestamp: ts, Value: 1.5}))

	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		rootBucket := tx.Bucket(root)
		require.NotNil(t, rootBucket)
		var series []byte
		require.NoError(t, rootBucket.ForEach(func(name, value []byte) error {
			if value == nil && !bytes.Equal(name, []byte(metaBucketName)) {
				series = append([]byte(nil), name...)
			}
			return nil
		}))
		require.NotNil(t, series, "encrypted series bucket not found")

		key := encodeKey(ts)
		raw := rootBucket.Bucket(series).Get(key[:])
		require.Len(t, raw, recordSize, "point values must stay 8 plaintext bytes when EncryptValues is off")
		require.Equal(t, 1.5, decodeValue(raw))
		return nil
	}))
}

// ensure imports used by helpers stay referenced.
var _ = errors.Is
var _ = fmt.Sprintf
