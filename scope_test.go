package tempest

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/malivvan/tempest/store/record"
	"github.com/malivvan/tempest/store/search"
)

// scopeTodo is the generality test's model: a plain tenant-scoped todo list
// with no domain vocabulary from any companion product.
type scopeTodo struct {
	ID      string `tempest:"id"`
	Tenant  string
	Subject string
	Visible string
	Title   string `tempest:"index"`
	Done    bool
}

func openScopeStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(context.Background(), filepath.Join(t.TempDir(), "scope.db"), 0o600, &Options{
		Password:   "scope-password",
		NoLedger:   true,
		Plaintext:  true,
		KDFTime:    FastKDFTime,
		KDFMemory:  FastKDFMemory,
		KDFThreads: FastKDFThreads,
		Scope: ScopeOptions{
			Record: record.ScopeFields{Tenant: "Tenant", Subject: "Subject", Visible: "Visible"},
			Search: true,
		},
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func scopeTodoCtx(tenant, subject string) context.Context {
	return record.WithScope(context.Background(), record.Scope{Tenant: tenant, Subject: subject})
}

func TestScopeTenantTodoList(t *testing.T) {
	store := openScopeStore(t)
	ctx := context.Background()

	alice := scopeTodoCtx("acme", "alice")
	bob := scopeTodoCtx("acme", "bob")
	eve := scopeTodoCtx("globex", "eve")

	require.NoError(t, store.Record(nil).Save(alice, &scopeTodo{ID: "a1", Title: "buy milk"}))
	// Visibility is part of the writing scope, so a caller cannot widen it by
	// filling the field itself.
	shared := record.WithScope(ctx, record.Scope{Tenant: "acme", Subject: "alice", Visible: record.VisibilityShared})
	require.NoError(t, store.Record(nil).Save(shared, &scopeTodo{ID: "a2", Title: "plan"}))
	require.NoError(t, store.Record(nil).Save(bob, &scopeTodo{ID: "b1", Title: "walk dog"}))
	require.NoError(t, store.Record(nil).Save(eve, &scopeTodo{ID: "e1", Title: "other tenant"}))

	// Each tenant sees only what it may read, through every read path.
	var bobTodos []scopeTodo
	require.NoError(t, store.Record(nil).All(bob, &bobTodos))
	require.Len(t, bobTodos, 2)
	for _, todo := range bobTodos {
		require.NotEqual(t, "a1", todo.ID)
		require.NotEqual(t, "e1", todo.ID)
	}

	var found []scopeTodo
	require.ErrorIs(t, store.Record(nil).Find(bob, "Title", "buy milk", &found), record.ErrNotFound)
	require.NoError(t, store.Record(nil).Find(bob, "Title", "walk dog", &found))
	require.Len(t, found, 1)

	// A second tenant is fully isolated.
	var eveTodos []scopeTodo
	require.NoError(t, store.Record(nil).All(eve, &eveTodos))
	require.Len(t, eveTodos, 1)
	require.Equal(t, "e1", eveTodos[0].ID)

	// Cross-tenant and cross-subject writes are refused.
	require.ErrorIs(t, store.Record(nil).Update(bob, &scopeTodo{ID: "a1", Done: true}), record.ErrNotFound)
	require.ErrorIs(t, store.Record(nil).Save(bob, &scopeTodo{ID: "a1", Title: "hijacked"}), record.ErrScopeDenied)
	require.ErrorIs(t, store.Record(nil).DeleteStruct(bob, &scopeTodo{ID: "a1"}), record.ErrNotFound)

	// An unscoped call fails closed instead of listing every tenant's rows.
	var everything []scopeTodo
	require.ErrorIs(t, store.Record(nil).All(ctx, &everything), record.ErrNoScope)
}

func TestScopeSharedContextAcrossStores(t *testing.T) {
	store := openScopeStore(t)
	alice := scopeTodoCtx("acme", "alice")
	bob := scopeTodoCtx("acme", "bob")

	idx, err := store.Search(nil).Open("docs", search.Config{Scope: true})
	require.NoError(t, err)
	require.NoError(t, idx.Upsert(alice, "a1", "buy milk and plan the week"))
	require.NoError(t, idx.Upsert(bob, "b1", "walk the dog"))

	hits, err := idx.Search(bob, "milk", 10)
	require.NoError(t, err)
	require.Empty(t, hits)
	hits, err = idx.Search(alice, "milk", 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)

	// One context scope drives the record and search stores alike.
	require.NoError(t, store.Record(nil).Save(alice, &scopeTodo{ID: "a1", Title: "buy milk"}))
	var todos []scopeTodo
	require.NoError(t, store.Record(nil).All(alice, &todos))
	require.Len(t, todos, 1)
	require.NoError(t, store.Record(nil).All(bob, &todos))
	require.Empty(t, todos)
}

func TestScopeWriteTransaction(t *testing.T) {
	store := openScopeStore(t)
	alice := scopeTodoCtx("acme", "alice")

	require.NoError(t, store.WriteTransaction(alice, func(tx *Tx) error {
		if err := tx.Record().Save(alice, &scopeTodo{ID: "a1", Title: "buy milk"}); err != nil {
			return err
		}
		var todos []scopeTodo
		return tx.Record().All(alice, &todos)
	}))

	var todos []scopeTodo
	require.NoError(t, store.Record(nil).All(alice, &todos))
	require.Len(t, todos, 1)
	require.Equal(t, "alice", todos[0].Subject)

	// A transaction without a scope cannot write scoped records.
	err := store.WriteTransaction(context.Background(), func(tx *Tx) error {
		return tx.Record().Save(context.Background(), &scopeTodo{ID: "x", Title: "nope"})
	})
	require.ErrorIs(t, err, record.ErrNoScope)
}

func TestScopeConcurrentTenants(t *testing.T) {
	store := openScopeStore(t)
	tenants := []string{"acme", "globex", "initech", "umbrella"}

	errs := make(chan error, len(tenants))
	for _, tenant := range tenants {
		go func(tenant string) {
			scope := scopeTodoCtx(tenant, "worker")
			for i := 0; i < 20; i++ {
				todo := &scopeTodo{ID: tenant + "-" + string(rune('a'+i%26)), Title: "task"}
				if err := store.Record(nil).Save(scope, todo); err != nil {
					errs <- err
					return
				}
				var seen []scopeTodo
				if err := store.Record(nil).All(scope, &seen); err != nil {
					errs <- err
					return
				}
				for _, item := range seen {
					if item.Tenant != tenant {
						errs <- errors.New("scope leak: " + item.Tenant + " read under " + tenant)
						return
					}
				}
			}
			errs <- nil
		}(tenant)
	}
	for range tenants {
		require.NoError(t, <-errs)
	}
}
