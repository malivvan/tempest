package record

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"github.com/malivvan/tempest/internal"
	"path/filepath"
	"testing"
	"time"

	"github.com/malivvan/tempest/store/ledger"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type ledgerUser struct {
	ID   string `tempest:"id"`
	Name string `tempest:"index"`
}

func (ledgerUser) TempestBucketName() string { return "ledger_users" }

// ledgerSeed is a fixed 32-byte seed so the derived key is deterministic.
func ledgerSeed() []byte {
	return []byte("000102030405060708090a0b0c0d0e0f")
}

func openLedgered(t *testing.T) (*Store, *bolt.DB, ed25519.PublicKey) {
	t.Helper()
	pub, priv, err := ledger.DeriveKey(ledgerSeed(), "m/0'")
	require.NoError(t, err)

	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "ledger.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })

	rec := ledger.NewRecorder(bdb, priv, "test", "default")
	st, err := Open(context.Background(), bdb, Config{Ledger: rec})
	require.NoError(t, err)
	return st, bdb, pub
}

func TestLedgerRecordsStructWrites(t *testing.T) {
	st, bdb, _ := openLedgered(t)
	ctx := context.Background()

	u := ledgerUser{ID: "u1", Name: "alice"}
	require.NoError(t, st.Save(ctx, &u))
	u.Name = "bob"
	require.NoError(t, st.Update(ctx, &u))
	require.NoError(t, st.UpdateField(ctx, &u, "Name", "carol"))
	require.NoError(t, st.DeleteStruct(ctx, &u))

	res, err := ledger.Verify(bdb, func(ed25519.PublicKey, string) bool { return true })
	require.NoError(t, err)
	require.Equal(t, uint64(4), res.Count)
}

func TestLedgerRecordsKeyValueWrites(t *testing.T) {
	st, bdb, _ := openLedgered(t)
	ctx := context.Background()

	require.NoError(t, st.Set(ctx, "cfg", "k", "v"))
	require.NoError(t, st.SetBytes(ctx, "cfg", "raw", []byte("bytes")))
	require.NoError(t, st.Delete(ctx, "cfg", "k"))

	res, err := ledger.Verify(bdb, func(ed25519.PublicKey, string) bool { return true })
	require.NoError(t, err)
	require.Equal(t, uint64(3), res.Count)
}

func TestLedgerDisabledRecordsNothing(t *testing.T) {
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "noledger.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })

	st, err := Open(context.Background(), bdb, Config{})
	require.NoError(t, err)

	u := ledgerUser{ID: "u1", Name: "alice"}
	require.NoError(t, st.Save(context.Background(), &u))

	_, err = ledger.Verify(bdb, func(ed25519.PublicKey, string) bool { return false })
	require.ErrorIs(t, err, ledger.ErrNoLog)
}

func TestLedgerDigestMatchesPayload(t *testing.T) {
	st, bdb, _ := openLedgered(t)
	ctx := context.Background()

	u := ledgerUser{ID: "u1", Name: "alice"}
	require.NoError(t, st.Save(ctx, &u))

	var ev ledger.Event
	require.NoError(t, bdb.View(func(tx *bolt.Tx) error {
		events := tx.Bucket([]byte(internal.LEDGER)).Bucket([]byte("events"))
		v := events.Get([]byte{0, 0, 0, 0, 0, 0, 0, 0})
		encoded := v[:len(v)-ed25519.SignatureSize]
		return json.Unmarshal(encoded, &ev)
	}))
	require.Equal(t, "save", ev.Op)
	require.Equal(t, "ledger_users:u1", ev.Entity)
	require.Len(t, ev.Digest, 32)

	// The recorded digest is the SHA-256 of the codec-encoded record.
	raw, err := st.Node.Codec().Marshal(&u)
	require.NoError(t, err)
	require.Equal(t, digestOf(raw), ev.Digest)
}

// Rule: Set and SetBytes are distinguishable in the ledger log even though
// they share the write path.
func TestLedgerSetOperationNames(t *testing.T) {
	st, bdb, _ := openLedgered(t)
	ctx := context.Background()

	require.NoError(t, st.Set(ctx, "cfg", "typed", "v"))
	require.NoError(t, st.SetBytes(ctx, "cfg", "raw", []byte("bytes")))

	var ops []string
	require.NoError(t, bdb.View(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(internal.LEDGER))
		events := root.Bucket([]byte("events"))
		return events.ForEach(func(_, v []byte) error {
			var event ledger.Event
			if err := json.Unmarshal(v[:len(v)-ed25519.SignatureSize], &event); err != nil {
				return err
			}
			ops = append(ops, event.Op)
			return nil
		})
	}))
	require.Equal(t, []string{"set", "set_bytes"}, ops)
}
