package system

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"

	"github.com/malivvan/tempest/internal"
	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
)

// schemaDB opens a temporary database and returns it with a master key.
func schemaDB(t *testing.T) (*bolt.DB, []byte) {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "schemas.db"), 0o600, nil)
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = bdb.Close() })
	master, err := GenerateMasterKey()
	if err != nil {
		t.Fatalf("GenerateMasterKey: %v", err)
	}
	return bdb, master
}

func TestMasterWrapUnwrap(t *testing.T) {
	master, err := GenerateMasterKey()
	if err != nil {
		t.Fatalf("GenerateMasterKey: %v", err)
	}
	if len(master) != KeySize {
		t.Fatalf("master length = %d, want %d", len(master), KeySize)
	}
	kek := bytes.Repeat([]byte{7}, KeySize)

	wrapped, err := WrapMaster(master, kek)
	if err != nil {
		t.Fatalf("WrapMaster: %v", err)
	}
	if bytes.Contains(wrapped, master) {
		t.Fatal("wrapped master contains the plaintext key")
	}
	got, err := UnwrapMaster(wrapped, kek)
	if err != nil {
		t.Fatalf("UnwrapMaster: %v", err)
	}
	if !bytes.Equal(got, master) {
		t.Fatal("unwrapped master differs from the original")
	}

	// Every wrap uses a fresh nonce, so the same key never produces the same
	// bytes twice.
	again, err := WrapMaster(master, kek)
	if err != nil {
		t.Fatalf("WrapMaster again: %v", err)
	}
	if bytes.Equal(wrapped, again) {
		t.Fatal("two wraps of the same key are identical")
	}
}

func TestWrongKEKFails(t *testing.T) {
	master, err := GenerateMasterKey()
	if err != nil {
		t.Fatalf("GenerateMasterKey: %v", err)
	}
	kek := bytes.Repeat([]byte{1}, KeySize)
	wrapped, err := WrapMaster(master, kek)
	if err != nil {
		t.Fatalf("WrapMaster: %v", err)
	}

	wrong := bytes.Repeat([]byte{2}, KeySize)
	if _, err := UnwrapMaster(wrapped, wrong); !errors.Is(err, crypto.ErrAuthFailed) {
		t.Fatalf("UnwrapMaster with a wrong KEK = %v, want ErrAuthFailed", err)
	}

	// A tampered payload fails the same way.
	tampered := append([]byte(nil), wrapped...)
	tampered[len(tampered)-1] ^= 0x01
	if _, err := UnwrapMaster(tampered, kek); !errors.Is(err, crypto.ErrAuthFailed) {
		t.Fatalf("UnwrapMaster tampered = %v, want ErrAuthFailed", err)
	}
}

func TestSchemaRegistryCreateLoadDrop(t *testing.T) {
	bdb, master := schemaDB(t)

	rec, err := CreateSchema(bdb, master, "alpha")
	if err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}
	if rec.Name != "alpha" || rec.Shredded || len(rec.WrappedSeed) == 0 || len(rec.Attestation) != 32 {
		t.Fatalf("record = %+v, want a live schema", rec)
	}
	if _, err := CreateSchema(bdb, master, "alpha"); !errors.Is(err, ErrSchemaExists) {
		t.Fatalf("duplicate CreateSchema = %v, want ErrSchemaExists", err)
	}

	loaded, found, err := LoadSchema(bdb, master, "alpha")
	if err != nil || !found {
		t.Fatalf("LoadSchema = %v, %v", found, err)
	}
	if !bytes.Equal(loaded.WrappedSeed, rec.WrappedSeed) {
		t.Fatal("loaded wrapped seed differs")
	}
	if _, found, err := LoadSchema(bdb, master, "missing"); err != nil || found {
		t.Fatalf("LoadSchema(missing) = %v, %v", found, err)
	}

	names, err := ListSchemas(bdb, master)
	if err != nil {
		t.Fatalf("ListSchemas: %v", err)
	}
	if len(names) != 1 || names[0] != "alpha" {
		t.Fatalf("ListSchemas = %v, want [alpha]", names)
	}

	if err := DropSchema(bdb, master, "alpha", false); err != nil {
		t.Fatalf("DropSchema: %v", err)
	}
	if _, found, err := LoadSchema(bdb, master, "alpha"); err != nil || found {
		t.Fatalf("after drop = %v, %v", found, err)
	}
	// Without shred the name is free again.
	if _, err := CreateSchema(bdb, master, "alpha"); err != nil {
		t.Fatalf("re-create after drop: %v", err)
	}
}

func TestSchemaShredLeavesTombstone(t *testing.T) {
	bdb, master := schemaDB(t)
	if _, err := CreateSchema(bdb, master, "beta"); err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}
	if err := DropSchema(bdb, master, "beta", true); err != nil {
		t.Fatalf("DropSchema shred: %v", err)
	}

	rec, found, err := LoadSchema(bdb, master, "beta")
	if err != nil || !found {
		t.Fatalf("LoadSchema after shred = %v, %v", found, err)
	}
	if !rec.Shredded || len(rec.WrappedSeed) != 0 {
		t.Fatalf("record = %+v, want a tombstone without a seed", rec)
	}
	if _, err := CreateSchema(bdb, master, "beta"); !errors.Is(err, ErrSchemaExists) {
		t.Fatalf("CreateSchema on a shredded name = %v, want ErrSchemaExists", err)
	}
	names, err := ListSchemas(bdb, master)
	if err != nil {
		t.Fatalf("ListSchemas: %v", err)
	}
	if len(names) != 0 {
		t.Fatalf("ListSchemas = %v, want no live schema", names)
	}
	if _, err := OpenSchema(bdb, master, "beta", nil); !errors.Is(err, ErrSchemaShredded) {
		t.Fatalf("OpenSchema on a shredded name = %v, want ErrSchemaShredded", err)
	}

	// A wrong master cannot even read the tombstone.
	wrong := bytes.Repeat([]byte{9}, KeySize)
	if _, _, err := LoadSchema(bdb, wrong, "beta"); !errors.Is(err, crypto.ErrAuthFailed) {
		t.Fatalf("LoadSchema with a wrong master = %v, want ErrAuthFailed", err)
	}
}

func TestSchemaDerivationIsDeterministic(t *testing.T) {
	seed := bytes.Repeat([]byte{3}, KeySize)
	path := [][]byte{[]byte("tenants"), []byte("a")}

	first, err := DeriveSchema(seed, "tenant-a", path)
	if err != nil {
		t.Fatalf("DeriveSchema: %v", err)
	}
	second, err := DeriveSchema(seed, "tenant-a", path)
	if err != nil {
		t.Fatalf("DeriveSchema again: %v", err)
	}
	if !bytes.Equal(first.Secret(internal.RECORD), second.Secret(internal.RECORD)) {
		t.Fatal("the same seed must derive the same record key")
	}
	if !bytes.Equal(first.SigningKey(internal.RECORD), second.SigningKey(internal.RECORD)) {
		t.Fatal("the same seed must derive the same record signing key")
	}
	if !bytes.Equal(first.Attestation(), second.Attestation()) {
		t.Fatal("the same seed must derive the same attestation key")
	}

	// A different seed shares no key material.
	other, err := DeriveSchema(bytes.Repeat([]byte{4}, KeySize), "tenant-a", path)
	if err != nil {
		t.Fatalf("DeriveSchema other: %v", err)
	}
	if bytes.Equal(first.Secret(internal.RECORD), other.Secret(internal.RECORD)) {
		t.Fatal("different seeds must not share a record key")
	}
	if bytes.Equal(first.Attestation(), other.Attestation()) {
		t.Fatal("different seeds must not share an attestation key")
	}

	// Every store has an independent secret, and only the signing stores carry
	// an ed25519 keypair.
	for _, store := range []string{internal.RECORD, internal.FSTREE, internal.SERIES, internal.VECTOR,
		internal.SEARCH, internal.GRAPHS, internal.OBJECT, internal.EVENTS, internal.QUEUES} {
		if len(first.Secret(store)) != KeySize {
			t.Fatalf("store %s has a %d-byte secret", store, len(first.Secret(store)))
		}
	}
	if len(first.SigningKey(internal.RECORD)) != 64 || len(first.PublicKey(internal.RECORD)) != 32 {
		t.Fatal("record signing keypair is not a full ed25519 pair")
	}
	if first.SigningKey(internal.EVENTS) != nil {
		t.Fatal("events must not carry a signing key")
	}

	// Paths are copied, not aliased.
	got := first.Path()
	got[0][0] = 'X'
	if string(first.Path()[0]) != "tenants" {
		t.Fatal("Path must return a copy")
	}

	// The SIV domain binds schema, store and sub-domain.
	if got, want := first.SIVInfo(internal.RECORD, "id"), "tempest/record/siv/tenant-a/id/v1"; got != want {
		t.Fatalf("SIVInfo = %q, want %q", got, want)
	}
	named, err := DeriveSchema(seed, "tenant-b", path)
	if err != nil {
		t.Fatalf("DeriveSchema named: %v", err)
	}
	if first.SIVInfo(internal.RECORD, "id") == named.SIVInfo(internal.RECORD, "id") {
		t.Fatal("SIV domains must differ across schema names")
	}
	if first.SIVInfo(internal.RECORD, "id") == first.SIVInfo(internal.VECTOR, "id") {
		t.Fatal("SIV domains must differ across stores")
	}
}

func TestOpenSchemaUnwrapsSeed(t *testing.T) {
	bdb, master := schemaDB(t)
	if _, err := CreateSchema(bdb, master, DefaultSchemaName); err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}

	schema, err := OpenSchema(bdb, master, DefaultSchemaName, [][]byte{[]byte("tenants")})
	if err != nil {
		t.Fatalf("OpenSchema: %v", err)
	}
	if schema.Name != DefaultSchemaName || len(schema.Secret(internal.RECORD)) != KeySize {
		t.Fatalf("schema = %+v", schema)
	}
	if got := schema.Path(); len(got) != 1 || string(got[0]) != "tenants" {
		t.Fatalf("path = %q", got)
	}

	wrong := bytes.Repeat([]byte{5}, KeySize)
	if _, err := OpenSchema(bdb, wrong, DefaultSchemaName, nil); !errors.Is(err, crypto.ErrAuthFailed) {
		t.Fatalf("OpenSchema with a wrong master = %v, want ErrAuthFailed", err)
	}
}

func TestValidateSchemaName(t *testing.T) {
	for _, name := range []string{"", "a/b", string([]byte{'a', 0, 'b'})} {
		if err := ValidateSchemaName(name); !errors.Is(err, ErrInvalidSchemaName) {
			t.Fatalf("ValidateSchemaName(%q) = %v, want ErrInvalidSchemaName", name, err)
		}
	}
	if err := ValidateSchemaName("tenant-a"); err != nil {
		t.Fatalf("ValidateSchemaName(valid) = %v", err)
	}
}
