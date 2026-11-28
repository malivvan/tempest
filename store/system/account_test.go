package system

import (
	"bytes"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
)

// testKDF keeps the Argon2id cost low enough for a test process while staying
// inside the accepted parameter range.
func testKDF() KDFParams {
	return KDFParams{Time: 1, Memory: 8 * 1024, Threads: 1}
}

func bootstrapDB(t *testing.T) (*bolt.DB, *Session) {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "accounts.db"), 0o600, nil)
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = bdb.Close() })
	session, err := Bootstrap(bdb, BootstrapOptions{Username: "owner", Password: "owner-password", KDF: testKDF()})
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	t.Cleanup(session.Close)
	return bdb, session
}

func ownerIdentityKey(t *testing.T, bdb *bolt.DB, username, password string) ed25519.PrivateKey {
	t.Helper()
	account, found, err := LoadAccount(bdb, username)
	if err != nil || !found {
		t.Fatalf("LoadAccount(%s) = %v, %v", username, found, err)
	}
	kek, identity, err := DeriveAccountKeys(password, account.Salt, account.KDFTime, account.KDFMemory, account.KDFThreads)
	if err != nil {
		t.Fatalf("DeriveAccountKeys: %v", err)
	}
	wipe(kek)
	return identity
}

func TestBootstrapOwner(t *testing.T) {
	bdb, session := bootstrapDB(t)

	header, err := ReadHeader(bdb)
	if err != nil {
		t.Fatalf("ReadHeader: %v", err)
	}
	if header.DefaultSchema != DefaultSchemaName {
		t.Fatalf("default schema = %q", header.DefaultSchema)
	}
	if !bytes.Equal(header.Admin, session.Identity()) {
		t.Fatal("header admin is not the owner identity")
	}

	if !session.CanRead(DefaultSchemaName) || !session.CanWrite(DefaultSchemaName) {
		t.Fatal("owner must read and write the default schema")
	}
	if session.CanRead("other") || session.CanWrite("other") {
		t.Fatal("owner must not inherit grants on unknown schemas")
	}
	if len(session.Master()) != KeySize {
		t.Fatal("session has no master key")
	}

	accounts, err := ListAccounts(bdb)
	if err != nil || len(accounts) != 1 || accounts[0] != "owner" {
		t.Fatalf("ListAccounts = %v, %v", accounts, err)
	}
	schemas, err := ListSchemas(bdb, session.Master())
	if err != nil || len(schemas) != 1 || schemas[0] != DefaultSchemaName {
		t.Fatalf("ListSchemas = %v, %v", schemas, err)
	}

	// Bootstrap runs once.
	if _, err := Bootstrap(bdb, BootstrapOptions{Username: "other", Password: "x", KDF: testKDF()}); !errors.Is(err, ErrAlreadyInitialized) {
		t.Fatalf("second Bootstrap = %v, want ErrAlreadyInitialized", err)
	}
}

func TestAuthenticateWrongPassword(t *testing.T) {
	bdb, _ := bootstrapDB(t)

	if _, err := Authenticate(bdb, "owner", "wrong", ""); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("wrong password = %v, want ErrAuthFailed", err)
	}
	if _, err := Authenticate(bdb, "owner", "", ""); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("empty password = %v, want ErrAuthFailed", err)
	}
}

func TestAuthenticateUnknownUserIsIndistinguishable(t *testing.T) {
	bdb, _ := bootstrapDB(t)

	// The unknown-user path still runs the KDF and a failing open, and reports
	// the same sentinel as a wrong password.
	_, unknownErr := Authenticate(bdb, "nobody", "some-password", "")
	_, wrongErr := Authenticate(bdb, "owner", "some-password", "")
	if !errors.Is(unknownErr, ErrAuthFailed) || !errors.Is(wrongErr, ErrAuthFailed) {
		t.Fatalf("unknown=%v wrong=%v, want both ErrAuthFailed", unknownErr, wrongErr)
	}
	if unknownErr.Error() != wrongErr.Error() {
		t.Fatalf("error text leaks the account state: %q vs %q", unknownErr, wrongErr)
	}
}

func TestAuthenticateOriginFilter(t *testing.T) {
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "origins.db"), 0o600, nil)
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = bdb.Close() })

	_, err = Bootstrap(bdb, BootstrapOptions{
		Username: "owner",
		Password: "owner-password",
		KDF:      testKDF(),
		Origins: []OriginRule{
			{Label: "host-", Suffix: true},
			{Label: "host-evil", Deny: true},
		},
	})
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}

	for _, label := range []string{"host-a", "host-b"} {
		session, err := Authenticate(bdb, "owner", "owner-password", label)
		if err != nil {
			t.Fatalf("Authenticate(%q): %v", label, err)
		}
		session.Close()
	}
	for _, label := range []string{"", "other", "host-evil"} {
		if _, err := Authenticate(bdb, "owner", "owner-password", label); !errors.Is(err, ErrOriginDenied) {
			t.Fatalf("Authenticate(%q) = %v, want ErrOriginDenied", label, err)
		}
	}
}

func TestMultipleAccounts(t *testing.T) {
	bdb, owner := bootstrapDB(t)

	second, err := NewAccount("second", "second-password", owner.Master(), testKDF(), nil)
	if err != nil {
		t.Fatalf("NewAccount: %v", err)
	}
	if err := CreateAccount(bdb, owner.Master(), second); err != nil {
		t.Fatalf("CreateAccount: %v", err)
	}

	// The owner signs a read-only grant on a second schema.
	if _, err := CreateSchema(bdb, owner.Master(), "shared"); err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}
	admin := ownerIdentityKey(t, bdb, "owner", "owner-password")
	if err := SetGrants(bdb, owner.Master(), admin, "second", GrantRecord{
		Grants: []Grant{{Schema: "shared", Read: true}},
	}); err != nil {
		t.Fatalf("SetGrants: %v", err)
	}

	session, err := Authenticate(bdb, "second", "second-password", "")
	if err != nil {
		t.Fatalf("Authenticate(second): %v", err)
	}
	defer session.Close()
	if !session.CanRead("shared") || session.CanWrite("shared") {
		t.Fatal("second must be read-only on the shared schema")
	}
	if !bytes.Equal(session.Master(), owner.Master()) {
		t.Fatal("both accounts must unwrap the same master key")
	}

	if err := CreateAccount(bdb, owner.Master(), second); !errors.Is(err, ErrAccountExists) {
		t.Fatalf("duplicate account = %v, want ErrAccountExists", err)
	}

	if err := DeleteAccount(bdb, "second"); err != nil {
		t.Fatalf("DeleteAccount(second): %v", err)
	}
	if _, err := Authenticate(bdb, "second", "second-password", ""); !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("deleted account = %v, want ErrAuthFailed", err)
	}
	// The last account cannot be deleted.
	if err := DeleteAccount(bdb, "owner"); err == nil {
		t.Fatal("deleting the last account must fail")
	}
}

func TestGrantsTamperFails(t *testing.T) {
	bdb, owner := bootstrapDB(t)
	admin := ownerIdentityKey(t, bdb, "owner", "owner-password")

	// A non-administrator cannot sign.
	other := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
	if err := SetGrants(bdb, owner.Master(), other, "owner", GrantRecord{
		Grants: []Grant{{Schema: DefaultSchemaName, Read: true, Write: true}},
	}); !errors.Is(err, ErrGrantTampered) {
		t.Fatalf("SetGrants with a foreign key = %v, want ErrGrantTampered", err)
	}

	// A valid record with read-only access verifies.
	if _, err := CreateSchema(bdb, owner.Master(), "shared"); err != nil {
		t.Fatalf("CreateSchema: %v", err)
	}
	if err := SetGrants(bdb, owner.Master(), admin, "owner", GrantRecord{
		Grants: []Grant{{Schema: DefaultSchemaName, Read: true, Write: true}, {Schema: "shared", Read: true}},
	}); err != nil {
		t.Fatalf("SetGrants: %v", err)
	}
	rec, found, err := LoadGrants(bdb, owner.Master(), "owner")
	if err != nil || !found {
		t.Fatalf("LoadGrants = %v, %v", found, err)
	}
	if g, ok := rec.GrantFor("shared"); !ok || !g.Read || g.Write {
		t.Fatalf("shared grant = %+v", g)
	}

	// Reseal a record whose grants were edited without re-signing: it must fail
	// verification rather than grant the added permission.
	if err := bdb.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(metadataBucket)).Bucket([]byte(grantsBucket))
		keychain, err := crypto.NewKeychain([][]byte{owner.Master()})
		if err != nil {
			return err
		}
		plain, err := keychain.Open(b.Get([]byte("owner")))
		if err != nil {
			return err
		}
		var stored storedGrants
		if err := json.Unmarshal(plain, &stored); err != nil {
			return err
		}
		for i := range stored.Grants {
			if stored.Grants[i].Schema == "shared" {
				stored.Grants[i].Write = true
			}
		}
		raw, err := json.Marshal(stored)
		if err != nil {
			return err
		}
		sealed, err := keychain.Seal(raw)
		if err != nil {
			return err
		}
		return b.Put([]byte("owner"), sealed)
	}); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	if _, _, err := LoadGrants(bdb, owner.Master(), "owner"); !errors.Is(err, ErrGrantTampered) {
		t.Fatalf("LoadGrants tampered = %v, want ErrGrantTampered", err)
	}
	if _, err := Authenticate(bdb, "owner", "owner-password", ""); !errors.Is(err, ErrGrantTampered) {
		t.Fatalf("Authenticate tampered = %v, want ErrGrantTampered", err)
	}
}

func TestDeriveAccountKeysDeterministic(t *testing.T) {
	salt := bytes.Repeat([]byte{4}, SaltSize)
	firstKEK, firstID, err := DeriveAccountKeys("password", salt, 1, 8*1024, 1)
	if err != nil {
		t.Fatalf("DeriveAccountKeys: %v", err)
	}
	defer wipe(firstKEK)
	secondKEK, secondID, err := DeriveAccountKeys("password", salt, 1, 8*1024, 1)
	if err != nil {
		t.Fatalf("DeriveAccountKeys again: %v", err)
	}
	defer wipe(secondKEK)
	if !bytes.Equal(firstKEK, secondKEK) || !bytes.Equal(firstID, secondID) {
		t.Fatal("the same password and salt must derive the same keys")
	}

	otherKEK, otherID, err := DeriveAccountKeys("other", salt, 1, 8*1024, 1)
	if err != nil {
		t.Fatalf("DeriveAccountKeys other: %v", err)
	}
	defer wipe(otherKEK)
	if bytes.Equal(firstKEK, otherKEK) || bytes.Equal(firstID.Public().(ed25519.PublicKey), otherID.Public().(ed25519.PublicKey)) {
		t.Fatal("different passwords must derive different keys")
	}
}
