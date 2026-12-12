package record

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type multiFieldRec struct {
	ID          int    `tempest:"id"`
	Name        string `tempest:"index"`
	Count       int
	Note        string
	Content     string
	Vector      []float32
	UpdatedAtMs int64
}

// One call writes several fields, one revision, and leaves the fields it did
// not name exactly as stored — content and vector included.
func TestUpdateFieldsWritesOneRevision(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()

	require.NoError(t, db.Save(ctx, &multiFieldRec{
		ID: 1, Name: "alice", Count: 1, Note: "keep me", Content: "body",
		Vector: []float32{1, 2, 3}, UpdatedAtMs: 10,
	}))
	before, err := db.Revision(ctx, &multiFieldRec{ID: 1})
	require.NoError(t, err)

	require.NoError(t, db.UpdateFields(ctx, &multiFieldRec{ID: 1}, map[string]any{
		"Name":        "bob",
		"Count":       2,
		"UpdatedAtMs": int64(20),
	}))

	var got multiFieldRec
	require.NoError(t, db.One(ctx, "ID", 1, &got))
	require.Equal(t, "bob", got.Name)
	require.Equal(t, 2, got.Count)
	require.Equal(t, int64(20), got.UpdatedAtMs)
	require.Equal(t, "keep me", got.Note, "an unlisted field changed")
	require.Equal(t, "body", got.Content, "content changed")
	require.Equal(t, []float32{1, 2, 3}, got.Vector, "vector changed")

	after, err := db.Revision(ctx, &multiFieldRec{ID: 1})
	require.NoError(t, err)
	require.Equal(t, before+1, after, "one call must take one revision")

	// The named indexed field is found under its new value, and only that.
	var byName []multiFieldRec
	require.NoError(t, db.Find(ctx, "Name", "bob", &byName))
	require.Len(t, byName, 1)
	byName = nil
	if err := db.Find(ctx, "Name", "alice", &byName); err != nil {
		require.ErrorIs(t, err, ErrNotFound)
	}
	require.Empty(t, byName, "the old index value still answers")
}

// A refused field refuses the whole call: nothing is half-written.
func TestUpdateFieldsRefusals(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	ctx := context.Background()
	require.NoError(t, db.Save(ctx, &multiFieldRec{ID: 1, Name: "alice"}))

	require.ErrorIs(t, db.UpdateFields(ctx, &multiFieldRec{ID: 1}, map[string]any{"ID": 2}), ErrImmutableID)
	require.ErrorIs(t, db.UpdateFields(ctx, &multiFieldRec{ID: 1}, map[string]any{"Missing": "x"}), ErrNotFound)
	require.ErrorIs(t, db.UpdateFields(ctx, &multiFieldRec{ID: 1}, map[string]any{"Name": 42}), ErrIncompatibleValue)
	require.ErrorIs(t, db.UpdateFields(ctx, &multiFieldRec{ID: 1}, map[string]any{}), ErrNoFields)
	require.ErrorIs(t, db.UpdateFields(ctx, &multiFieldRec{ID: 9}, map[string]any{"Name": "x"}), ErrNotFound,
		"a missing record is not created by an update")

	// A valid field beside an invalid one must not land on its own.
	require.ErrorIs(t, db.UpdateFields(ctx, &multiFieldRec{ID: 1}, map[string]any{
		"Name": "bob", "Missing": "x",
	}), ErrNotFound)
	var got multiFieldRec
	require.NoError(t, db.One(ctx, "ID", 1, &got))
	require.Equal(t, "alice", got.Name, "a refused call wrote one of its fields")
}

func TestUpdateFieldsHonoursCancellation(t *testing.T) {
	db, cleanup := createDB(t)
	defer cleanup()
	require.NoError(t, db.Save(context.Background(), &multiFieldRec{ID: 1, Name: "alice"}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, db.UpdateFields(ctx, &multiFieldRec{ID: 1}, map[string]any{"Name": "bob"}))

	var got multiFieldRec
	require.NoError(t, db.One(context.Background(), "ID", 1, &got))
	require.Equal(t, "alice", got.Name)
}
