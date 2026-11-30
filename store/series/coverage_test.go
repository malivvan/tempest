package series

import (
	"context"
	"github.com/malivvan/tempest/internal"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	"path/filepath"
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
