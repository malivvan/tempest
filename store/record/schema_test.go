package record

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

type schemaDoc struct {
	ID   string `tempest:"id"`
	Name string
	Kind string
}

func TestTypeSchemaRequiredEnumAndDefaults(t *testing.T) {
	cfg := Config{}.WithSchema(TypeSchema{
		Type:     &schemaDoc{},
		Required: []string{"Name"},
		Enums:    map[string][]string{"Kind": {"human", "agent"}},
		Defaults: map[string]any{"Kind": "human"},
	})
	store, _ := openTombstoneStore(t, cfg)
	ctx := context.Background()

	err := store.Save(ctx, &schemaDoc{ID: "a"})
	require.ErrorIs(t, err, ErrSchemaInvalid)

	require.NoError(t, store.Save(ctx, &schemaDoc{ID: "a", Name: "alice"}))
	var got schemaDoc
	require.NoError(t, store.One(ctx, "ID", "a", &got))
	require.Equal(t, "human", got.Kind)

	require.NoError(t, store.Save(ctx, &schemaDoc{ID: "b", Name: "bob", Kind: "agent"}))
	require.NoError(t, store.One(ctx, "ID", "b", &got))
	require.Equal(t, "agent", got.Kind)

	err = store.Save(ctx, &schemaDoc{ID: "c", Name: "carol", Kind: "robot"})
	require.ErrorIs(t, err, ErrSchemaInvalid)

	require.NoError(t, store.Validate(ctx, &schemaDoc{ID: "d", Name: "dave"}))
	require.ErrorIs(t, store.Validate(ctx, &schemaDoc{ID: "e"}), ErrSchemaInvalid)
}

func TestTypeSchemaDisabledIsPermissive(t *testing.T) {
	store, _ := openTombstoneStore(t, Config{})
	ctx := context.Background()
	require.NoError(t, store.Save(ctx, &schemaDoc{ID: "a"}))
	require.NoError(t, store.Validate(ctx, &schemaDoc{ID: "b"}))
}

func TestTypeSchemaValidation(t *testing.T) {
	_, err := compileSchema(TypeSchema{})
	require.ErrorIs(t, err, ErrInvalidTypeSchema)
	_, err = compileSchema(TypeSchema{Type: &schemaDoc{}, Required: []string{"Missing"}})
	require.ErrorIs(t, err, ErrInvalidTypeSchema)
	_, err = compileSchema(TypeSchema{Type: &schemaDoc{}, Defaults: map[string]any{"Name": 42}})
	require.ErrorIs(t, err, ErrInvalidTypeSchema)
	_, err = compileSchema(TypeSchema{Type: &schemaDoc{}, Required: []string{"ID"}})
	require.NoError(t, err)
}
