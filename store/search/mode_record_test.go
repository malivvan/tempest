package search

import (
	"context"
	"github.com/malivvan/tempest/internal"
	"path/filepath"
	"testing"

	"github.com/malivvan/tempest/internal/testify/require"
	bolt "go.etcd.io/bbolt"
)

// TestOpenIndexRejectsEmptyModeRecord covers a present-but-empty mode record:
// opening the index must report ErrWrongMode instead of indexing its first byte.
func TestOpenIndexRejectsEmptyModeRecord(t *testing.T) {
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "search.db"), 0o600, nil)
	require.NoError(t, err)
	defer bdb.Close()

	root := [][]byte{[]byte(internal.SEARCH)}
	st, err := Open(context.Background(), bdb, Config{Root: root})
	require.NoError(t, err)
	_, err = st.Open("idx", Config{})
	require.NoError(t, err)

	require.NoError(t, bdb.Update(func(tx *bolt.Tx) error {
		return tx.Bucket([]byte(internal.SEARCH)).Bucket([]byte("idx")).Put([]byte(modeKey), []byte{})
	}))

	_, err = st.Open("idx", Config{})
	require.ErrorIs(t, err, ErrWrongMode)
}
