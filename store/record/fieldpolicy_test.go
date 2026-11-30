package record

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal/testify/require"
	"github.com/malivvan/tempest/store/ledger"
	bolt "go.etcd.io/bbolt"
)

// policyRow is the record the field-policy tests write.
type policyRow struct {
	ID    int    `tempest:"id,increment"`
	Name  string `tempest:"index"`
	Email string
	Note  string
}

// openPolicyStore opens a store over a temporary database with cfg.
func openPolicyStore(t *testing.T, bdb *bolt.DB, cfg Config) *Store {
	t.Helper()
	st, err := Open(context.Background(), bdb, cfg)
	require.NoError(t, err)
	return st
}

// policyTestDB opens a temporary database and registers its cleanup.
func policyTestDB(t *testing.T) *bolt.DB {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "fields.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })
	return bdb
}

// rawValues returns every leaf value in the database, keyed by bucket path.
func rawValues(t *testing.T, bdb *bolt.DB) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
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
	require.NoError(t, bdb.View(func(tx *bolt.Tx) error {
		return tx.ForEach(func(name []byte, b *bolt.Bucket) error {
			return walk(string(name)+"/", b)
		})
	}))
	return out
}

// TestFieldSealedUnreadableInDump pins field-level sealing: the field is
// ciphertext at rest even though the rest of the record stays readable, and a
// store opened with the key restores it.
func TestFieldSealedUnreadableInDump(t *testing.T) {
	ctx := context.Background()
	bdb := policyTestDB(t)
	key := bytes.Repeat([]byte{7}, 32)
	cfg := Config{Secret: key}.WithFieldPolicy("Email", FieldPolicy{Sealed: true})
	st := openPolicyStore(t, bdb, cfg)

	row := policyRow{Name: "alice", Email: "alice@example.com", Note: "call me"}
	require.NoError(t, st.Save(ctx, &row))

	// The store's own caller keeps the plaintext: sealing happens on the copy it
	// writes, not on the value it was handed.
	require.Equal(t, "alice@example.com", row.Email)

	dump := rawValues(t, bdb)
	var sealed int
	for path, raw := range dump {
		if bytes.Contains(raw, []byte("alice@example.com")) {
			t.Fatalf("%s holds the sealed field in the clear: %q", path, raw)
		}
		if bytes.Contains(raw, []byte(sealedFieldPrefix)) {
			sealed++
		}
	}
	if sealed == 0 {
		t.Fatal("no sealed field was written")
	}
	// Everything else is still readable, which is what distinguishes a sealed
	// field from a sealed store.
	var readable bool
	for _, raw := range dump {
		if bytes.Contains(raw, []byte("call me")) || bytes.Contains(raw, []byte("alice")) {
			readable = true
		}
	}
	if !readable {
		t.Fatal("the rest of the record is not readable")
	}

	var rows []policyRow
	require.NoError(t, st.All(ctx, &rows))
	require.Len(t, rows, 1)
	require.Equal(t, "alice@example.com", rows[0].Email)
	require.Equal(t, "call me", rows[0].Note)

	// A fresh open with the same key reads it back too.
	again := openPolicyStore(t, bdb, cfg)
	var againRows []policyRow
	require.NoError(t, again.All(ctx, &againRows))
	require.Equal(t, "alice@example.com", againRows[0].Email)

	// With the same policy but a different key the sealed field cannot be read:
	// the value fails authentication instead of coming back as plaintext.
	wrongCfg := cfg
	wrongCfg.Secret = bytes.Repeat([]byte{9}, 32)
	wrong := openPolicyStore(t, bdb, wrongCfg)
	err := wrong.All(ctx, &againRows)
	require.ErrorIs(t, err, ErrAuthFailed)
}

// TestFieldRedacted pins redaction: the hook runs on every write and the stored
// value, not the caller's, is the redacted one.
func TestFieldRedacted(t *testing.T) {
	ctx := context.Background()
	bdb := policyTestDB(t)
	calls := 0
	cfg := Config{}.WithFieldPolicy("Note", FieldPolicy{
		Indexable: true,
		Redact: func(s string) string {
			calls++
			if s == "" {
				return s
			}
			return "redacted:" + s[:1] + "***"
		},
	})
	st := openPolicyStore(t, bdb, cfg)

	row := policyRow{Name: "alice", Note: "secret note"}
	require.NoError(t, st.Save(ctx, &row))
	require.Equal(t, 1, calls, "the redactor runs once per write")
	require.Equal(t, "secret note", row.Note, "the caller's value is untouched")

	var rows []policyRow
	require.NoError(t, st.All(ctx, &rows))
	require.Equal(t, "redacted:s***", rows[0].Note, "a read returns the redacted value")
	require.NotContains(t, string(rawValues(t, bdb)["policyRow///"]), "secret note")

	// A second write runs the hook again, on the caller's value, not on the
	// already-redacted one.
	row.ID = rows[0].ID
	row.Note = "another note"
	require.NoError(t, st.Save(ctx, &row))
	require.Equal(t, 2, calls)
	var updated []policyRow
	require.NoError(t, st.All(ctx, &updated))
	require.Equal(t, "redacted:a***", updated[0].Note)
}

// TestFieldPolicyChangeFailsClosed pins that a policy is part of how the stored
// values are read: opening with another one is refused instead of leaving sealed
// values unsealed.
func TestFieldPolicyChangeFailsClosed(t *testing.T) {
	ctx := context.Background()
	bdb := policyTestDB(t)
	key := bytes.Repeat([]byte{7}, 32)
	cfg := Config{Secret: key}.WithFieldPolicy("Email", FieldPolicy{Sealed: true})
	st := openPolicyStore(t, bdb, cfg)
	require.NoError(t, st.Save(ctx, &policyRow{Name: "alice", Email: "alice@example.com"}))

	// No policy at all, a different field, and a redaction-only policy are all
	// different rules for the same stored bytes.
	for name, other := range map[string]Config{
		"none":         {Secret: key},
		"other field":  Config{Secret: key}.WithFieldPolicy("Note", FieldPolicy{Sealed: true}),
		"not sealed":   Config{Secret: key}.WithFieldPolicy("Email", FieldPolicy{Indexable: true}),
		"extra policy": cfg.WithFieldPolicy("Note", FieldPolicy{Indexable: true}),
	} {
		if _, err := Open(ctx, bdb, other); err == nil {
			t.Fatalf("%s: opening with a different policy succeeded", name)
		} else {
			require.ErrorIs(t, err, ErrPolicyConflict, name)
		}
	}

	// The same policy still opens, and so does a redaction change that the same
	// digest covers... which it does not: a different Redact function is a
	// different policy, so it is refused as well.
	require.NoError(t, func() error {
		_, err := Open(ctx, bdb, cfg)
		return err
	}())
	changedRedact := Config{Secret: key}.WithFieldPolicy("Email", FieldPolicy{
		Sealed: true,
		Redact: func(s string) string { return strings.ToUpper(s) },
	})
	_, err := Open(ctx, bdb, changedRedact)
	require.ErrorIs(t, err, ErrPolicyConflict)
}

// TestFieldPolicyValidation pins the configurations that can never work: a sealed
// field without a key, a sealed field that is also indexed, and an empty name.
func TestFieldPolicyValidation(t *testing.T) {
	bdb := policyTestDB(t)
	ctx := context.Background()

	for name, cfg := range map[string]Config{
		"sealed without key": Config{}.WithFieldPolicy("Email", FieldPolicy{Sealed: true}),
		"sealed and index":   Config{Secret: bytes.Repeat([]byte{7}, 32)}.WithFieldPolicy("Email", FieldPolicy{Sealed: true, Indexable: true}),
		"empty name":         Config{Secret: bytes.Repeat([]byte{7}, 32)}.WithFieldPolicy("", FieldPolicy{Indexable: false}),
	} {
		if _, err := Open(ctx, bdb, cfg); err == nil {
			t.Fatalf("%s: open succeeded", name)
		} else {
			require.ErrorIs(t, err, ErrInvalidConfig, name)
		}
	}

	// WithFieldPolicy copies: the receiver keeps its own map.
	base := Config{Secret: bytes.Repeat([]byte{7}, 32)}
	withEmail := base.WithFieldPolicy("Email", FieldPolicy{Sealed: true})
	require.Empty(t, base.Fields)
	require.Len(t, withEmail.Fields, 1)
	both := withEmail.WithFieldPolicy("Note", FieldPolicy{Indexable: true})
	require.Len(t, both.Fields, 2)
	require.Len(t, withEmail.Fields, 1, "WithFieldPolicy must not mutate the receiver")
}

// TestFieldNonIndexable pins the index half of the policy: a field the policy
// keeps out of the indexes gets no index entries, and looking it up is refused
// instead of scanning values the store cannot interpret.
func TestFieldNonIndexable(t *testing.T) {
	ctx := context.Background()
	bdb := policyTestDB(t)
	st := openPolicyStore(t, bdb, Config{}.WithFieldPolicy("Note", FieldPolicy{Indexable: false}))
	require.NoError(t, st.Save(ctx, &policyRow{Name: "alice", Note: "hidden"}))
	require.NoError(t, st.Save(ctx, &policyRow{Name: "bob", Note: "other"}))

	for path := range rawValues(t, bdb) {
		if strings.Contains(path, "__tempest_index_Note") {
			t.Fatalf("a non-indexable field was indexed: %s", path)
		}
	}
	var rows []policyRow
	err := st.Find(ctx, "Note", "hidden", &rows)
	require.ErrorIs(t, err, ErrFieldNotQueryable, "a non-indexable field must not be queried")

	// The other indexed field still works, and the index for it exists.
	require.NoError(t, st.Find(ctx, "Name", "alice", &rows))
	require.Len(t, rows, 1)
	var indexed bool
	for path := range rawValues(t, bdb) {
		if strings.Contains(path, "__tempest_index_Name") {
			indexed = true
		}
	}
	require.True(t, indexed, "an indexable field keeps its index")

	// A sealed field is not queryable either.
	key := bytes.Repeat([]byte{7}, 32)
	sealed := openPolicyStore(t, policyTestDB(t), Config{Secret: key}.WithFieldPolicy("Email", FieldPolicy{Sealed: true}))
	require.NoError(t, sealed.Save(ctx, &policyRow{Name: "carol", Email: "carol@example.com"}))
	require.ErrorIs(t, sealed.Find(ctx, "Email", "carol@example.com", &rows), ErrFieldNotQueryable)
}

// TestFieldPolicyLedgerDigest pins what the ledger sees: a write's digest covers
// the stored form, so two rows that differ only in a sealed field produce the same
// digest and the sealed plaintext is never hashed.
func TestFieldPolicyLedgerDigest(t *testing.T) {
	ctx := context.Background()
	var entries []ledger.Entry
	sink := ledger.SinkFunc(func(e ledger.Entry) error {
		entries = append(entries, e)
		return nil
	})
	key := bytes.Repeat([]byte{7}, 32)
	cfg := Config{Secret: key, Ledger: sink}.WithFieldPolicy("Email", FieldPolicy{Sealed: true})
	st := openPolicyStore(t, policyTestDB(t), cfg)

	// The same row, rewritten with a different sealed value: the digest covers the
	// stored form, and a sealed field is stored as a marker.
	row := policyRow{Name: "alice", Email: "first@example.com", Note: "a"}
	require.NoError(t, st.Save(ctx, &row))
	var stored []policyRow
	require.NoError(t, st.All(ctx, &stored))
	require.Len(t, stored, 1)

	row.ID = stored[0].ID
	row.Email = "second@example.com"
	require.NoError(t, st.Save(ctx, &row))
	require.Len(t, entries, 2)
	require.Equal(t, entries[0].Digest, entries[1].Digest,
		"a sealed field must not reach the ledger digest")

	// A plain field still does.
	row.Note = "b"
	require.NoError(t, st.Save(ctx, &row))
	require.Len(t, entries, 3)
	require.NotEqual(t, entries[0].Digest, entries[2].Digest)
}
