package tempest

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal"
	"github.com/malivvan/tempest/internal/crypto"
	"github.com/malivvan/tempest/store/ledger"
	"github.com/malivvan/tempest/store/system"
	bolt "go.etcd.io/bbolt"
)

// openPartitionTestStore opens a store in a temporary directory with cheap KDF
// parameters and returns its path so a test can reopen it.
func openPartitionTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "partitions.db")
	s, err := Open(context.Background(), path, 0o600, testOptions("partition-password"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s, path
}

// bucketValues returns every leaf key/value pair under a bucket path, keyed by
// its slash-joined relative path, and reports whether the path exists at all.
func bucketValues(t *testing.T, bdb *bolt.DB, path ...string) (map[string][]byte, bool) {
	t.Helper()
	out := map[string][]byte{}
	exists := false
	var walk func(prefix string, b *bolt.Bucket) error
	walk = func(prefix string, b *bolt.Bucket) error {
		return b.ForEach(func(k, v []byte) error {
			if v != nil {
				out[prefix+string(k)] = append([]byte(nil), v...)
				return nil
			}
			return walk(prefix+string(k)+"/", b.Bucket(k))
		})
	}
	if err := bdb.View(func(tx *bolt.Tx) error {
		var b *bolt.Bucket
		for _, name := range path {
			if b == nil {
				b = tx.Bucket([]byte(name))
			} else if b != nil {
				b = b.Bucket([]byte(name))
			}
			if b == nil {
				return nil
			}
		}
		exists = true
		return walk("", b)
	}); err != nil {
		t.Fatalf("read %v: %v", path, err)
	}
	return out, exists
}

// TestPartitionIsolation pins the key-domain contract: two partitions of the same
// database, opened with the same password, share no key material, so one cannot
// read the other's values.
func TestPartitionIsolation(t *testing.T) {
	ctx := context.Background()
	s, _ := openPartitionTestStore(t)
	defer func() { _ = s.Close() }()

	alice, err := s.Partition("alice", PartitionOptions{Create: true})
	if err != nil {
		t.Fatalf("Partition(alice): %v", err)
	}
	defer func() { _ = alice.Close() }()
	bob, err := s.Partition("bob", PartitionOptions{Create: true})
	if err != nil {
		t.Fatalf("Partition(bob): %v", err)
	}
	defer func() { _ = bob.Close() }()

	if err := alice.Record().Save(ctx, &tempestRecord{Name: "alice-only"}); err != nil {
		t.Fatalf("save in alice: %v", err)
	}
	if err := bob.Record().Save(ctx, &tempestRecord{Name: "bob-only"}); err != nil {
		t.Fatalf("save in bob: %v", err)
	}

	// Each partition reads its own value.
	var aliceRows []tempestRecord
	if err := alice.Record().All(ctx, &aliceRows); err != nil {
		t.Fatalf("alice All: %v", err)
	}
	if len(aliceRows) != 1 || aliceRows[0].Name != "alice-only" {
		t.Fatalf("alice rows = %+v", aliceRows)
	}

	// Alice's stored values are unreadable with Bob's key material. The record
	// store also keeps plaintext structural records (`__database/version`, the
	// codec name), so only the mapped values are checked: those are the ones the
	// record key seals.
	all, found := bucketValues(t, s.bs, internal.PARTITIONS, "alice", internal.RECORD)
	if !found || len(all) == 0 {
		t.Fatalf("alice has no stored values under %s", internal.RECORD)
	}
	values := map[string][]byte{}
	for path, raw := range all {
		reserved := false
		for _, segment := range strings.Split(path, "/") {
			if strings.HasPrefix(segment, "__") {
				reserved = true
				break
			}
		}
		if reserved {
			continue
		}
		values[path] = raw
	}
	if len(values) == 0 {
		t.Fatalf("alice has no sealed record values: %v", all)
	}
	recAlice, found, err := system.LoadPartition(s.bs, s.canaryKey, "alice")
	if err != nil || !found {
		t.Fatalf("LoadPartition(alice) = %v, %v", found, err)
	}
	recBob, _, err := system.LoadPartition(s.bs, s.canaryKey, "bob")
	if err != nil {
		t.Fatalf("LoadPartition(bob): %v", err)
	}
	keysAlice, err := system.DeriveFromSeed(recAlice.DEK)
	if err != nil {
		t.Fatalf("DeriveFromSeed: %v", err)
	}
	defer keysAlice.Wipe()
	keysBob, err := system.DeriveFromSeed(recBob.DEK)
	if err != nil {
		t.Fatalf("DeriveFromSeed: %v", err)
	}
	defer keysBob.Wipe()

	own, err := crypto.NewKeychain([][]byte{keysAlice.Record})
	if err != nil {
		t.Fatalf("NewKeychain: %v", err)
	}
	foreign, err := crypto.NewKeychain([][]byte{keysBob.Record})
	if err != nil {
		t.Fatalf("NewKeychain: %v", err)
	}

	readOne := func(t *testing.T, kc *crypto.Keychain) error {
		t.Helper()
		readable := 0
		for path, raw := range values {
			if _, err := kc.Open(raw); err != nil {
				t.Logf("open %q (%d bytes): %v", path, len(raw), err)
				return err
			}
			readable++
		}
		if readable != len(values) {
			t.Fatalf("only %d of %d values opened", readable, len(values))
		}
		return nil
	}
	if err := readOne(t, own); err != nil {
		t.Fatalf("alice cannot read her own values: %v", err)
	}
	if err := readOne(t, foreign); !errors.Is(err, crypto.ErrAuthFailed) {
		t.Fatalf("bob reading alice's values: error = %v, want crypto.ErrAuthFailed", err)
	}

	// The main store's own data is a third domain.
	if err := s.Record().Save(ctx, &tempestRecord{Name: "shared"}); err != nil {
		t.Fatalf("save in the main store: %v", err)
	}
	mainValues, _ := bucketValues(t, s.bs, internal.RECORD)
	for _, raw := range mainValues {
		if _, err := foreign.Open(raw); err == nil {
			t.Fatal("a partition key opened a value written by the main store")
		}
	}
}

// TestDropPartitionShred pins crypto-shredding: after the drop the key is gone,
// the partition cannot be reopened or recreated, and its bytes stay on disk
// while nothing can read them.
func TestDropPartitionShred(t *testing.T) {
	ctx := context.Background()
	s, path := openPartitionTestStore(t)

	alice, err := s.Partition("alice", PartitionOptions{Create: true})
	if err != nil {
		t.Fatalf("Partition: %v", err)
	}
	if err := alice.Record().Save(ctx, &tempestRecord{Name: "alice-only"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	before, _ := bucketValues(t, s.bs, internal.PARTITIONS, "alice", internal.RECORD)
	if len(before) == 0 {
		t.Fatal("nothing was written to the partition")
	}
	if err := alice.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := s.DropPartition(ctx, "alice", true); err != nil {
		t.Fatalf("DropPartition(shred): %v", err)
	}

	// The bytes are still there.
	after, found := bucketValues(t, s.bs, internal.PARTITIONS, "alice", internal.RECORD)
	if !found || len(after) != len(before) {
		t.Fatalf("shredding removed the bytes: %d/%d values", len(after), len(before))
	}

	// The registry keeps a tombstone without a key.
	rec, found, err := system.LoadPartition(s.bs, s.canaryKey, "alice")
	if err != nil || !found {
		t.Fatalf("LoadPartition = %v, %v", found, err)
	}
	if !rec.Shredded || len(rec.DEK) != 0 {
		t.Fatalf("record = %+v, want a tombstone without a key", rec)
	}

	// Opening it again fails, and so does recreating it.
	if _, err := s.Partition("alice", PartitionOptions{}); !errors.Is(err, ErrPartitionShredded) {
		t.Fatalf("Partition after shred = %v, want ErrPartitionShredded", err)
	}
	if _, err := s.Partition("alice", PartitionOptions{Create: true}); !errors.Is(err, ErrPartitionShredded) {
		t.Fatalf("Partition(Create) after shred = %v, want ErrPartitionShredded", err)
	}

	// A reopen does not recover the key either.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	again, err := Open(ctx, path, 0o600, testOptions("partition-password"))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = again.Close() }()
	if _, err := again.Partition("alice", PartitionOptions{}); !errors.Is(err, ErrPartitionShredded) {
		t.Fatalf("Partition after reopen = %v, want ErrPartitionShredded", err)
	}
	// The registered key ids are still listed so the tombstone can be audited.
	infos, err := again.Partitions()
	if err != nil {
		t.Fatalf("Partitions: %v", err)
	}
	if len(infos) != 1 || infos[0].ID != "alice" || !infos[0].Shredded || infos[0].KeyID == "" {
		t.Fatalf("Partitions = %+v", infos)
	}
}

// TestPartitionPhysicalDelete pins the other drop: without shred the subtree and
// the registry entry are removed, and the id is free again.
func TestPartitionPhysicalDelete(t *testing.T) {
	ctx := context.Background()
	s, _ := openPartitionTestStore(t)
	defer func() { _ = s.Close() }()

	view, err := s.Partition("alice", PartitionOptions{Create: true})
	if err != nil {
		t.Fatalf("Partition: %v", err)
	}
	if err := view.Record().Save(ctx, &tempestRecord{Name: "alice-only"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := view.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.DropPartition(ctx, "alice", false); err != nil {
		t.Fatalf("DropPartition: %v", err)
	}

	if _, found := bucketValues(t, s.bs, internal.PARTITIONS, "alice"); found {
		t.Fatal("the partition subtree is still there")
	}
	if infos, err := s.Partitions(); err != nil || len(infos) != 0 {
		t.Fatalf("Partitions = %+v, %v; want none", infos, err)
	}

	// The id is free, and the new partition starts empty.
	fresh, err := s.Partition("alice", PartitionOptions{Create: true})
	if err != nil {
		t.Fatalf("recreate: %v", err)
	}
	defer func() { _ = fresh.Close() }()
	var rows []tempestRecord
	if err := fresh.Record().All(ctx, &rows); err != nil {
		t.Fatalf("All: %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("a recreated partition holds %d rows", len(rows))
	}
}

// TestPartitionRotate pins partition-local rotation: only the partition's own key
// changes, its data stays readable, and every other key domain is untouched.
func TestPartitionRotate(t *testing.T) {
	ctx := context.Background()
	s, _ := openPartitionTestStore(t)
	defer func() { _ = s.Close() }()

	alice, err := s.Partition("alice", PartitionOptions{Create: true})
	if err != nil {
		t.Fatalf("Partition(alice): %v", err)
	}
	if err := alice.Record().Save(ctx, &tempestRecord{Name: "alice-only"}); err != nil {
		t.Fatalf("save in alice: %v", err)
	}
	if err := alice.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	bob, err := s.Partition("bob", PartitionOptions{Create: true})
	if err != nil {
		t.Fatalf("Partition(bob): %v", err)
	}
	if err := bob.Record().Save(ctx, &tempestRecord{Name: "bob-only"}); err != nil {
		t.Fatalf("save in bob: %v", err)
	}
	if err := bob.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := s.Record().Save(ctx, &tempestRecord{Name: "shared"}); err != nil {
		t.Fatalf("save in the main store: %v", err)
	}

	before, found, err := system.LoadPartition(s.bs, s.canaryKey, "alice")
	if err != nil || !found {
		t.Fatalf("LoadPartition = %v, %v", found, err)
	}
	bobBefore, _, err := system.LoadPartition(s.bs, s.canaryKey, "bob")
	if err != nil {
		t.Fatalf("LoadPartition(bob): %v", err)
	}

	if err := s.RotatePartition(ctx, "alice"); err != nil {
		t.Fatalf("RotatePartition: %v", err)
	}

	after, _, err := system.LoadPartition(s.bs, s.canaryKey, "alice")
	if err != nil {
		t.Fatalf("LoadPartition: %v", err)
	}
	if after.KeyID == before.KeyID {
		t.Fatal("the rotated key id did not change")
	}
	if after.Pending() {
		t.Fatal("the rotation left a staged key behind")
	}
	bobAfter, _, err := system.LoadPartition(s.bs, s.canaryKey, "bob")
	if err != nil {
		t.Fatalf("LoadPartition(bob): %v", err)
	}
	if bobAfter.KeyID != bobBefore.KeyID {
		t.Fatal("rotating alice changed bob's key")
	}

	// Every domain still reads: the rotated partition, the other partition and
	// the main store.
	for _, tc := range []struct {
		name string
		open func() (*Store, error)
	}{
		{"alice", func() (*Store, error) { return s.Partition("alice", PartitionOptions{}) }},
		{"bob", func() (*Store, error) { return s.Partition("bob", PartitionOptions{}) }},
	} {
		view, err := tc.open()
		if err != nil {
			t.Fatalf("reopen %s: %v", tc.name, err)
		}
		var rows []tempestRecord
		if err := view.Record().All(ctx, &rows); err != nil {
			t.Fatalf("%s All: %v", tc.name, err)
		}
		if len(rows) != 1 || rows[0].Name != tc.name+"-only" {
			t.Fatalf("%s rows = %+v", tc.name, rows)
		}
		if err := view.Close(); err != nil {
			t.Fatalf("Close %s: %v", tc.name, err)
		}
	}
	var mainRows []tempestRecord
	if err := s.Record().All(ctx, &mainRows); err != nil {
		t.Fatalf("main All: %v", err)
	}
	if len(mainRows) != 1 || mainRows[0].Name != "shared" {
		t.Fatalf("main rows = %+v", mainRows)
	}

	// Rotate through the option path too, so both entry points are covered.
	if _, err := s.Partition("alice", PartitionOptions{Rotate: true}); err != nil {
		t.Fatalf("Partition(Rotate): %v", err)
	}
}

// TestPartitionRotateResumesAfterCrash pins the crash path: a rotation that was
// interrupted after one sub-store had been re-keyed is finished by the next open
// from the recorded step, not by guessing which key each store holds.
func TestPartitionRotateResumesAfterCrash(t *testing.T) {
	ctx := context.Background()
	s, path := openPartitionTestStore(t)

	alice, err := s.Partition("alice", PartitionOptions{Create: true})
	if err != nil {
		t.Fatalf("Partition: %v", err)
	}
	if err := alice.Record().Save(ctx, &tempestRecord{Name: "alice-only"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	fsys, err := alice.Fstree().Open("notes")
	if err != nil {
		t.Fatalf("fstree Open: %v", err)
	}
	file, err := fsys.Create("/note.txt")
	if err != nil {
		t.Fatalf("fstree Create: %v", err)
	}
	if _, err := file.Write([]byte("hello")); err != nil {
		t.Fatalf("fstree Write: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("fstree Close: %v", err)
	}
	if err := alice.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Simulate the crash: stage the next key, re-key the first store in the
	// rotation order, and record that boundary exactly as the driver does.
	staged, err := system.StagePartitionKey(s.bs, s.canaryKey, "alice")
	if err != nil {
		t.Fatalf("StagePartitionKey: %v", err)
	}
	oldKeys, err := system.DeriveFromSeed(staged.DEK)
	if err != nil {
		t.Fatalf("DeriveFromSeed: %v", err)
	}
	newKeys, err := system.DeriveFromSeed(staged.NextDEK)
	if err != nil {
		t.Fatalf("DeriveFromSeed: %v", err)
	}
	half, err := s.partitionViewWithKeys(ctx, "alice", oldKeys)
	if err != nil {
		t.Fatalf("open the partition with its current key: %v", err)
	}
	if err := half.Record().RotateAll(ctx, storeKey(newKeys, "record")); err != nil {
		t.Fatalf("rotate one store: %v", err)
	}
	if err := half.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	oldKeys.Wipe()
	newKeys.Wipe()
	if err := system.SetPartitionRotateStep(s.bs, s.canaryKey, "alice", 1); err != nil {
		t.Fatalf("SetPartitionRotateStep: %v", err)
	}

	// A fresh process resumes the rotation on open.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	again, err := Open(ctx, path, 0o600, testOptions("partition-password"))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = again.Close() }()

	recovered, err := again.Partition("alice", PartitionOptions{})
	if err != nil {
		t.Fatalf("Partition after a crash: %v", err)
	}
	defer func() { _ = recovered.Close() }()

	var rows []tempestRecord
	if err := recovered.Record().All(ctx, &rows); err != nil {
		t.Fatalf("record store after recovery: %v", err)
	}
	if len(rows) != 1 || rows[0].Name != "alice-only" {
		t.Fatalf("rows after recovery = %+v", rows)
	}
	reopenedFS, err := recovered.Fstree().Open("notes")
	if err != nil {
		t.Fatalf("fstree after recovery: %v", err)
	}
	content, err := reopenedFS.ReadFile("/note.txt")
	if err != nil {
		t.Fatalf("fstree ReadFile after recovery: %v", err)
	}
	if string(content) != "hello" {
		t.Fatalf("file content = %q", content)
	}
	rec, _, err := system.LoadPartition(again.bs, again.canaryKey, "alice")
	if err != nil {
		t.Fatalf("LoadPartition: %v", err)
	}
	if rec.Pending() || rec.KeyID != staged.NextKeyID || rec.RotateStep != 0 {
		t.Fatalf("record = %+v, want the staged key committed and no step", rec)
	}
}

// partitionViewWithKeys opens a partition view with an explicit key set, which is
// how a test reproduces a rotation that stopped part way.
func (s *Store) partitionViewWithKeys(ctx context.Context, id string, keys *system.Keys) (*Store, error) {
	view := &Store{
		bs:          s.bs,
		quota:       s.quota,
		md:          s.md,
		opts:        s.opts,
		canaryKey:   append([]byte(nil), s.canaryKey...),
		rootPrefix:  [][]byte{[]byte(internal.PARTITIONS), []byte(id)},
		partitionID: id,
	}
	noTrace := func(uint16) ledger.Sink { return nil }
	if err := view.openSubStores(ctx, s.bs, s.md, keys, &view.opts, nil, noTrace); err != nil {
		return nil, err
	}
	return view, nil
}

// TestPartitionZeroValueIdentical pins that a store which never uses partitions
// stays byte-for-byte what it was: no partition bucket, and the main store's
// values are untouched by a partition's writes.
func TestPartitionZeroValueIdentical(t *testing.T) {
	ctx := context.Background()
	s, _ := openPartitionTestStore(t)
	defer func() { _ = s.Close() }()

	if err := s.Record().Save(ctx, &tempestRecord{Name: "shared"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	before, _ := bucketValues(t, s.bs, internal.RECORD)
	if _, found := bucketValues(t, s.bs, internal.PARTITIONS); found {
		t.Fatal("the partition bucket exists before any partition is created")
	}

	view, err := s.Partition("alice", PartitionOptions{Create: true})
	if err != nil {
		t.Fatalf("Partition: %v", err)
	}
	if err := view.Record().Save(ctx, &tempestRecord{Name: "alice-only"}); err != nil {
		t.Fatalf("save: %v", err)
	}
	if err := view.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	after, _ := bucketValues(t, s.bs, internal.RECORD)
	if len(before) != len(after) {
		t.Fatalf("the main record bucket changed: %d -> %d entries", len(before), len(after))
	}
	for k, v := range before {
		if got, ok := after[k]; !ok || string(got) != string(v) {
			t.Fatalf("main record %q changed", k)
		}
	}
}

// TestPartitionErrors pins the typed refusals: an unknown partition with no
// Create, a malformed id, and the deferred rotation path.
func TestPartitionErrors(t *testing.T) {
	s, _ := openPartitionTestStore(t)
	defer func() { _ = s.Close() }()

	if _, err := s.Partition("missing", PartitionOptions{}); !errors.Is(err, ErrPartitionNotFound) {
		t.Fatalf("unknown partition = %v, want ErrPartitionNotFound", err)
	}
	if _, err := s.Partition("", PartitionOptions{Create: true}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("empty id = %v, want ErrInvalidPartition", err)
	}
	if _, err := s.Partition("a/b", PartitionOptions{Create: true}); !errors.Is(err, ErrInvalidPartition) {
		t.Fatalf("separator id = %v, want ErrInvalidPartition", err)
	}
	if _, err := s.Partition("alice", PartitionOptions{Create: true}); err != nil {
		t.Fatalf("Partition: %v", err)
	}
	// Create on an existing partition is idempotent: it opens the same key domain
	// instead of replacing the key, which would make the stored data unreadable.
	before, found, err := system.LoadPartition(s.bs, s.canaryKey, "alice")
	if err != nil || !found {
		t.Fatalf("LoadPartition = %v, %v", found, err)
	}
	again, err := s.Partition("alice", PartitionOptions{Create: true})
	if err != nil {
		t.Fatalf("second create: %v", err)
	}
	_ = again.Close()
	after, _, err := system.LoadPartition(s.bs, s.canaryKey, "alice")
	if err != nil {
		t.Fatalf("LoadPartition: %v", err)
	}
	if after.KeyID != before.KeyID {
		t.Fatalf("key id changed from %q to %q", before.KeyID, after.KeyID)
	}
	//lint:ignore SA1012 the nil context is the value under test: DropPartition
	// must reject it, not dereference it.
	if err := s.DropPartition(nil, "alice", true); err == nil {
		t.Fatal("a nil context was accepted")
	}
	if err := s.DropPartition(context.Background(), "missing", true); !errors.Is(err, ErrPartitionNotFound) {
		t.Fatalf("shred of an unknown partition = %v, want ErrPartitionNotFound", err)
	}

	// A partition view reports its own id and lists through the shared registry.
	view, err := s.Partition("alice", PartitionOptions{})
	if err != nil {
		t.Fatalf("Partition: %v", err)
	}
	defer func() { _ = view.Close() }()
	infos, err := view.Partitions()
	if err != nil || len(infos) != 1 {
		t.Fatalf("Partitions from a view = %+v, %v", infos, err)
	}
	if infos[0].CreatedAt.IsZero() || time.Since(infos[0].CreatedAt) > time.Hour {
		t.Fatalf("CreatedAt = %v", infos[0].CreatedAt)
	}
}
