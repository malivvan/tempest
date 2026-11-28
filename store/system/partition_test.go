package system

import (
	"errors"
	"path/filepath"
	"testing"

	bolt "go.etcd.io/bbolt"
)

// partitionDB opens a temporary database and returns it with a canary key.
func partitionDB(t *testing.T) (*bolt.DB, []byte) {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "partitions.db"), 0o600, nil)
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = bdb.Close() })
	return bdb, []byte("0123456789abcdef0123456789abcdef")
}

// TestPartitionRegistryLifecycle pins the registry contract: a partition gets a
// fresh data key, the id cannot be taken twice, and a shredded partition keeps a
// tombstone with no key material.
func TestPartitionRegistryLifecycle(t *testing.T) {
	bdb, canary := partitionDB(t)

	rec, err := CreatePartition(bdb, canary, "tenant-a")
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	if len(rec.DEK) != KeySize || rec.KeyID == "" || rec.Shredded {
		t.Fatalf("record = %+v, want a live key", rec)
	}

	loaded, found, err := LoadPartition(bdb, canary, "tenant-a")
	if err != nil || !found {
		t.Fatalf("LoadPartition = %v, %v", found, err)
	}
	if string(loaded.DEK) != string(rec.DEK) || loaded.KeyID != rec.KeyID {
		t.Fatalf("loaded = %+v, want the created record", loaded)
	}

	// A second create is refused: reusing the id would put new values under a key
	// the existing bytes do not share.
	if _, err := CreatePartition(bdb, canary, "tenant-a"); !errors.Is(err, ErrPartitionExists) {
		t.Fatalf("second create error = %v, want ErrPartitionExists", err)
	}

	// Two partitions never share key material.
	other, err := CreatePartition(bdb, canary, "tenant-b")
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}
	if string(other.DEK) == string(rec.DEK) || other.KeyID == rec.KeyID {
		t.Fatal("partitions reuse key material")
	}

	listed, err := ListPartitions(bdb, canary)
	if err != nil || len(listed) != 2 {
		t.Fatalf("ListPartitions = %v, %v; want 2", listed, err)
	}

	// Shredding wipes the key and keeps a tombstone.
	if err := ShredPartition(bdb, canary, "tenant-a"); err != nil {
		t.Fatalf("ShredPartition: %v", err)
	}
	shredded, found, err := LoadPartition(bdb, canary, "tenant-a")
	if err != nil || !found {
		t.Fatalf("LoadPartition after shred = %v, %v", found, err)
	}
	if !shredded.Shredded || len(shredded.DEK) != 0 {
		t.Fatalf("shredded record = %+v, want a tombstone without a key", shredded)
	}
	if shredded.KeyID != rec.KeyID {
		t.Fatalf("key id = %q, want %q kept for audit", shredded.KeyID, rec.KeyID)
	}
	if _, err := CreatePartition(bdb, canary, "tenant-a"); !errors.Is(err, ErrPartitionExists) {
		t.Fatalf("create over a tombstone error = %v, want ErrPartitionExists", err)
	}
	if _, err := StagePartitionKey(bdb, canary, "tenant-a"); !errors.Is(err, ErrPartitionShredded) {
		t.Fatalf("stage on a shredded partition error = %v, want ErrPartitionShredded", err)
	}

	// Removing the record is the physical-delete path, after which the id is
	// free again.
	if err := RemovePartition(bdb, canary, "tenant-a"); err != nil {
		t.Fatalf("RemovePartition: %v", err)
	}
	if _, found, err := LoadPartition(bdb, canary, "tenant-a"); err != nil || found {
		t.Fatalf("LoadPartition after remove = %v, %v", found, err)
	}
	if _, err := CreatePartition(bdb, canary, "tenant-a"); err != nil {
		t.Fatalf("CreatePartition after remove: %v", err)
	}
}

// TestPartitionRegistryRotate pins the two-phase key replacement: the staged key
// is visible until it is committed, and committing swaps it in.
func TestPartitionRegistryRotate(t *testing.T) {
	bdb, canary := partitionDB(t)
	created, err := CreatePartition(bdb, canary, "tenant-a")
	if err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}

	staged, err := StagePartitionKey(bdb, canary, "tenant-a")
	if err != nil {
		t.Fatalf("StagePartitionKey: %v", err)
	}
	if !staged.Pending() || string(staged.DEK) != string(created.DEK) {
		t.Fatalf("staged = %+v, want the live key plus a pending one", staged)
	}

	if err := CommitPartitionKey(bdb, canary, "tenant-a"); err != nil {
		t.Fatalf("CommitPartitionKey: %v", err)
	}
	committed, found, err := LoadPartition(bdb, canary, "tenant-a")
	if err != nil || !found {
		t.Fatalf("LoadPartition = %v, %v", found, err)
	}
	if committed.Pending() {
		t.Fatal("a committed record still has a pending key")
	}
	if string(committed.DEK) != string(staged.NextDEK) || committed.KeyID != staged.NextKeyID {
		t.Fatalf("committed = %+v, want the staged key", committed)
	}
	if string(committed.DEK) == string(created.DEK) {
		t.Fatal("rotation kept the same key")
	}
}

// TestPartitionRegistryRejectsTampering pins fail-closed behavior: a record
// sealed with another key, or truncated, is refused instead of interpreted.
func TestPartitionRegistryRejectsTampering(t *testing.T) {
	bdb, canary := partitionDB(t)
	if _, err := CreatePartition(bdb, canary, "tenant-a"); err != nil {
		t.Fatalf("CreatePartition: %v", err)
	}

	wrongKey := []byte("ffffffffffffffffffffffffffffffff")
	if _, _, err := LoadPartition(bdb, wrongKey, "tenant-a"); err == nil {
		t.Fatal("reading a partition record with the wrong key succeeded")
	}

	// A truncated value fails authentication too.
	if err := bdb.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(metadataBucket).Bucket([]byte(partitionsBucket))
		return b.Put([]byte("tenant-a"), []byte{1, 2, 3})
	}); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	if _, _, err := LoadPartition(bdb, canary, "tenant-a"); err == nil {
		t.Fatal("a truncated partition record was accepted")
	}
}

// TestValidatePartitionID pins the id rules: the id names a registry key and a
// path segment, so empty, oversized and separator-carrying ids are refused.
func TestValidatePartitionID(t *testing.T) {
	bad := map[string]string{
		"empty":     "",
		"nul":       "a\x00b",
		"slash":     "a/b",
		"too long":  string(make([]byte, maxPartitionIDLength+1)),
		"separator": "../other",
	}
	for name, id := range bad {
		if err := ValidatePartitionID(id); !errors.Is(err, ErrInvalidPartition) {
			t.Fatalf("%s: error = %v, want ErrInvalidPartition", name, err)
		}
	}
	for _, id := range []string{"a", "tenant-a", "tenant_01", "0f8c1d2e"} {
		if err := ValidatePartitionID(id); err != nil {
			t.Fatalf("%q: %v", id, err)
		}
	}
}

// TestDeriveFromSeedDomains pins that a seed selects a key domain on its own: two
// seeds share no component key, and the labels keep their meaning inside each.
func TestDeriveFromSeedDomains(t *testing.T) {
	one, err := DeriveFromSeed([]byte("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"))
	if err != nil {
		t.Fatalf("DeriveFromSeed: %v", err)
	}
	defer one.Wipe()
	two, err := DeriveFromSeed([]byte("bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"))
	if err != nil {
		t.Fatalf("DeriveFromSeed: %v", err)
	}
	defer two.Wipe()

	pairs := [][2][]byte{
		{one.Record, two.Record},
		{one.FSTree, two.FSTree},
		{one.Series, two.Series},
		{one.Vector, two.Vector},
		{one.Search, two.Search},
		{one.Canary, two.Canary},
	}
	for i, pair := range pairs {
		if string(pair[0]) == string(pair[1]) {
			t.Fatalf("component %d is shared between two seeds", i)
		}
		if len(pair[0]) != KeySize {
			t.Fatalf("component %d has %d bytes, want %d", i, len(pair[0]), KeySize)
		}
	}
	// The labels still separate the components within one domain.
	if string(one.Record) == string(one.FSTree) {
		t.Fatal("record and fstree keys collide inside one domain")
	}
	if _, err := DeriveFromSeed([]byte("short")); err == nil {
		t.Fatal("a short seed was accepted")
	}
}
