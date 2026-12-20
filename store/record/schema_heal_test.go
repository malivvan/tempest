package record

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

// Reminder mirrors the shape of the persisted eidos_proactive_reminder
// bucket that motivated the empty-bucket heal: three list-indexed fields plus
// the primary key. The field names determine the index bucket names.
type Reminder struct {
	ID       int       `tempest:"id,increment"`
	DueAt    time.Time `tempest:"index"`
	PersonID int       `tempest:"index"`
	Status   string    `tempest:"index"`
}

// legacyReminderShape is the layout an older build persisted: the same fields
// in a different declaration order, so its fingerprint differs from the
// current Reminder layout.
type legacyReminderShape struct {
	Status   string    `tempest:"index"`
	ID       int       `tempest:"id"`
	PersonID int       `tempest:"index"`
	DueAt    time.Time `tempest:"index"`
}

// ReminderRoot is the bucket path below the database root from the live
// incident: record/eidos/eidos_proactive_reminder/Reminder.
func ReminderRoot() [][]byte {
	return [][]byte{
		[]byte("record"),
		[]byte("eidos"),
		[]byte("eidos_proactive_reminder"),
	}
}

// bucketAt resolves root.../name inside a test transaction.
func bucketAt(t *testing.T, tx *bolt.Tx, root [][]byte, name string) *bolt.Bucket {
	t.Helper()
	var b *bolt.Bucket
	for _, part := range root {
		if b == nil {
			b = tx.Bucket(part)
		} else {
			b = b.Bucket(part)
		}
		require.NotNil(t, b, "bucket %q missing", string(part))
	}
	b = b.Bucket([]byte(name))
	require.NotNil(t, b, "bucket %q missing", name)
	return b
}

// clearBucketKeepingSchema removes every key below b but leaves the bucket
// shells in place, so the result is the live shape: empty record and index
// buckets (with their tempest__ids children) and a __metadata bucket holding
// the schema row alone.
func clearBucketKeepingSchema(t *testing.T, b *bolt.Bucket) {
	t.Helper()

	var values [][]byte
	require.NoError(t, b.ForEach(func(k, v []byte) error {
		if v != nil {
			values = append(values, append([]byte(nil), k...))
		}
		return nil
	}))
	for _, k := range values {
		require.NoError(t, b.Delete(k))
	}

	var children [][]byte
	require.NoError(t, b.ForEach(func(k, v []byte) error {
		if v == nil {
			children = append(children, append([]byte(nil), k...))
		}
		return nil
	}))
	for _, name := range children {
		child := b.Bucket(name)
		require.NotNil(t, child)
		if string(name) == metadataBucket {
			var doomed [][]byte
			require.NoError(t, child.ForEach(func(k, v []byte) error {
				if string(k) != metaSchema {
					doomed = append(doomed, append([]byte(nil), k...))
				}
				return nil
			}))
			for _, k := range doomed {
				require.NoError(t, child.Delete(k))
			}
			continue
		}
		clearBucketKeepingSchema(t, child)
	}
}

// countKeys returns how many key/value entries sit directly in b.
func countKeys(t *testing.T, b *bolt.Bucket) int {
	t.Helper()
	n := 0
	require.NoError(t, b.ForEach(func(k, v []byte) error {
		if v != nil {
			n++
		}
		return nil
	}))
	return n
}

// TestInitHealsLiveShapedBucket is the acceptance test for the persisted eidos
// bucket that started the incident: a bucket written under fingerprint A with
// no records and only empty index buckets, plus the single __metadata/schema
// row. Reopening the file and running Init with fingerprint B must drop and
// re-create the bucket instead of refusing forever.
func TestInitHealsLiveShapedBucket(t *testing.T) {
	ctx := context.Background()
	root := ReminderRoot()
	fingerprintA := typeFingerprint(reflect.TypeFor[legacyReminderShape]())
	fingerprintB := typeFingerprint(reflect.TypeFor[Reminder]())
	require.NotEqual(t, fingerprintA, fingerprintB)

	path := filepath.Join(t.TempDir(), "live.db")
	bdb, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)

	st, err := Open(ctx, bdb, Config{Root: root})
	require.NoError(t, err)
	require.NoError(t, st.Init(ctx, new(Reminder)))

	due := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	require.NoError(t, st.Save(ctx, &Reminder{ID: 1, DueAt: due, PersonID: 7, Status: "pending"}))
	require.NoError(t, st.Save(ctx, &Reminder{ID: 2, DueAt: due.Add(time.Hour), PersonID: 7, Status: "done"}))

	// Wipe the bucket back to the persisted incident shape: no records, empty
	// index buckets (tempest__ids children included), one schema row holding
	// fingerprint A.
	require.NoError(t, bdb.Update(func(tx *bolt.Tx) error {
		b := bucketAt(t, tx, root, "Reminder")
		clearBucketKeepingSchema(t, b)
		return b.Bucket([]byte(metadataBucket)).Put([]byte(metaSchema), []byte(fingerprintA))
	}))

	// Assert the shape really matches the live bucket before reopening.
	require.NoError(t, bdb.View(func(tx *bolt.Tx) error {
		b := bucketAt(t, tx, root, "Reminder")
		require.Equal(t, 0, countKeys(t, b))
		meta := b.Bucket([]byte(metadataBucket))
		require.NotNil(t, meta)
		require.Equal(t, 1, countKeys(t, meta))
		require.Equal(t, fingerprintA, string(meta.Get([]byte(metaSchema))))
		for _, field := range []string{"DueAt", "PersonID", "Status"} {
			idx := b.Bucket([]byte(indexPrefix + field))
			require.NotNil(t, idx, "index bucket %s missing", field)
			require.Equal(t, 0, countKeys(t, idx))
			ids := idx.Bucket([]byte(idsIndexBucketName))
			require.NotNil(t, ids, "tempest__ids missing from %s", field)
			require.Equal(t, 0, countKeys(t, ids))
		}
		return nil
	}))

	require.NoError(t, bdb.Close())

	// Reopen the file with the current build (fingerprint B) and heal.
	bdb, err = bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, bdb.Close()) })
	st, err = Open(ctx, bdb, Config{Root: root})
	require.NoError(t, err)
	require.NoError(t, st.Init(ctx, new(Reminder)))

	require.NoError(t, bdb.View(func(tx *bolt.Tx) error {
		b := bucketAt(t, tx, root, "Reminder")
		meta := b.Bucket([]byte(metadataBucket))
		require.NotNil(t, meta)
		require.Equal(t, fingerprintB, string(meta.Get([]byte(metaSchema))))
		for _, field := range []string{"DueAt", "PersonID", "Status"} {
			require.NotNil(t, b.Bucket([]byte(indexPrefix+field)), "index bucket %s missing after heal", field)
		}
		return nil
	}))

	// The healed bucket is writable and fully indexed.
	require.NoError(t, st.Save(ctx, &Reminder{ID: 3, DueAt: due, PersonID: 9, Status: "pending"}))
	var got Reminder
	require.NoError(t, st.One(ctx, "ID", 3, &got))
	require.Equal(t, "pending", got.Status)
	var byStatus []Reminder
	require.NoError(t, st.Find(ctx, "Status", "pending", &byStatus))
	require.Len(t, byStatus, 1)
	require.Equal(t, 3, byStatus[0].ID)
}

// openSchemaStore opens a store on a fresh file with the given config.
func openSchemaStore(t *testing.T, cfg Config) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "schema.db")
	bdb, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })
	st, err := Open(context.Background(), bdb, cfg)
	require.NoError(t, err)
	return st
}

// TestInitRefusesMismatchedBucketWithDerivedData spot-checks what makes a
// bucket non-empty once the record itself is gone or hidden: stray index rows
// and tombstones/expiry/history attached to a record must all refuse the heal.
func TestInitRefusesMismatchedBucketWithDerivedData(t *testing.T) {
	ctx := context.Background()
	fingerprint := typeFingerprint(reflect.TypeFor[User]())
	const oldLayout = "legacy-layout"
	tamper := func(t *testing.T, db *Store) {
		t.Helper()
		require.NoError(t, db.bolt.Update(func(tx *bolt.Tx) error {
			meta := tx.Bucket([]byte("User")).Bucket([]byte(metadataBucket))
			return meta.Put([]byte(metaSchema), []byte(oldLayout))
		}))
	}
	assertRefused := func(t *testing.T, db *Store) {
		t.Helper()
		err := db.Init(ctx, new(User))
		require.ErrorIs(t, err, ErrSchemaMismatch)
		require.ErrorContains(t, err, `bucket "User"`)
		require.ErrorContains(t, err, oldLayout)
		require.ErrorContains(t, err, fingerprint)
		require.ErrorContains(t, err, "re-init")
		require.ErrorContains(t, err, "migrate")
	}

	t.Run("partial index rows", func(t *testing.T) {
		db, cleanup := createDB(t)
		defer cleanup()

		require.NoError(t, db.Save(ctx, &User{Name: "indexed", Group: "staff", Slug: "indexed"}))
		// Delete the record key but leave every index row behind.
		require.NoError(t, db.bolt.Update(func(tx *bolt.Tx) error {
			b := tx.Bucket([]byte("User"))
			var keys [][]byte
			if err := b.ForEach(func(k, v []byte) error {
				if v != nil {
					keys = append(keys, append([]byte(nil), k...))
				}
				return nil
			}); err != nil {
				return err
			}
			for _, k := range keys {
				if err := b.Delete(k); err != nil {
					return err
				}
			}
			return nil
		}))
		tamper(t, db)
		assertRefused(t, db)
	})

	t.Run("tombstone", func(t *testing.T) {
		db := openSchemaStore(t, Config{Tombstone: true})
		require.NoError(t, db.Init(ctx, new(User)))
		u := &User{Name: "soft", Group: "staff", Slug: "soft"}
		require.NoError(t, db.Save(ctx, u))
		require.NoError(t, db.DeleteStructWith(ctx, u, DeleteOptions{Soft: true}))
		tamper(t, db)
		assertRefused(t, db)

		// The refusal must not have dropped the record or its tombstone.
		refs, err := db.Deleted(ctx, new(User), 0)
		require.NoError(t, err)
		require.Len(t, refs, 1)
	})

	t.Run("expiry row", func(t *testing.T) {
		db := openSchemaStore(t, Config{Expiry: true})
		require.NoError(t, db.Init(ctx, new(User)))
		u := &User{Name: "expiring", Group: "staff", Slug: "expiring"}
		require.NoError(t, db.Save(ctx, u))
		at := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		require.NoError(t, db.SetExpiry(ctx, u, at))
		tamper(t, db)
		assertRefused(t, db)

		got, ok, err := db.Expiry(ctx, u)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, at, got)
	})

	t.Run("history only", func(t *testing.T) {
		db := openSchemaStore(t, Config{History: true})
		require.NoError(t, db.Init(ctx, new(User)))
		u := &User{Name: "historic", Group: "staff", Slug: "historic"}
		require.NoError(t, db.Save(ctx, u))
		require.NoError(t, db.DeleteStruct(ctx, u))
		tamper(t, db)
		assertRefused(t, db)
	})
}
