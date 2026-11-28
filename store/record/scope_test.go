package record

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
)

type scopeNote struct {
	ID      string `db:"id"`
	Tenant  string
	Subject string
	Visible string
	Title   string `db:"index"`
	Score   int    `db:"index"`
}

func openScopeStore(t *testing.T) *Store {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "scope.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })
	store, err := Open(context.Background(), bdb, Config{
		ScopeFields: ScopeFields{Tenant: "Tenant", Subject: "Subject", Visible: "Visible"},
	})
	require.NoError(t, err)
	return store
}

func aliceCtx(ctx context.Context) context.Context {
	return WithScope(ctx, Scope{Tenant: "acme", Subject: "alice"})
}

func bobCtx(ctx context.Context) context.Context {
	return WithScope(ctx, Scope{Tenant: "acme", Subject: "bob"})
}

func tenantCtx(ctx context.Context) context.Context {
	return WithScope(ctx, Scope{Tenant: "acme"})
}

func TestScopeStampsAndStoresOwnership(t *testing.T) {
	store := openScopeStore(t)
	ctx := bobCtx(context.Background())

	note := &scopeNote{ID: "n1", Title: "shopping", Score: 1}
	require.NoError(t, store.Save(ctx, note))
	require.Equal(t, "acme", note.Tenant)
	require.Equal(t, "bob", note.Subject)
	require.Equal(t, "private", note.Visible)

	// The ownership survives a read through any path.
	var loaded scopeNote
	require.NoError(t, store.One(ctx, "ID", "n1", &loaded))
	require.Equal(t, "acme", loaded.Tenant)
	require.Equal(t, "bob", loaded.Subject)

	// A later update keeps the stored owner even when the caller sends
	// different values.
	update := &scopeNote{ID: "n1", Title: "shopping", Tenant: "other", Subject: "eve", Visible: "shared"}
	require.NoError(t, store.Update(ctx, update))
	require.NoError(t, store.One(ctx, "ID", "n1", &loaded))
	require.Equal(t, "acme", loaded.Tenant)
	require.Equal(t, "bob", loaded.Subject)
	require.Equal(t, "private", loaded.Visible)
}

func TestScopeIsolationRecord(t *testing.T) {
	store := openScopeStore(t)
	ctx := context.Background()

	require.NoError(t, store.Save(aliceCtx(ctx), &scopeNote{ID: "a1", Title: "alpha", Score: 1}))
	// Visibility is part of the writing scope, so a caller cannot widen it by
	// filling the field itself.
	require.NoError(t, store.Save(WithScope(ctx, Scope{Tenant: "acme", Subject: "alice", Visible: VisibilityShared}), &scopeNote{ID: "a2", Title: "shared-plan", Score: 2}))
	require.NoError(t, store.Save(WithScope(ctx, Scope{Tenant: "acme", Subject: "alice", Visible: VisibilityTenant}), &scopeNote{ID: "a3", Title: "tenant-plan", Score: 3}))
	require.NoError(t, store.Save(bobCtx(ctx), &scopeNote{ID: "b1", Title: "beta", Score: 4}))
	require.NoError(t, store.Save(WithScope(ctx, Scope{Tenant: "globex", Subject: "bob"}), &scopeNote{ID: "g1", Title: "gamma", Score: 5}))

	bob := bobCtx(ctx)

	// Select never returns another subject's private rows, nor another tenant's.
	var all []scopeNote
	require.NoError(t, store.Select().Find(bob, &all))
	require.Len(t, all, 3)
	for _, note := range all {
		require.NotEqual(t, "a1", note.ID)
		require.NotEqual(t, "g1", note.ID)
	}

	// All, Count and AllPage go through the same gate.
	var listed []scopeNote
	require.NoError(t, store.All(bob, &listed))
	require.Len(t, listed, 3)

	count, err := store.Count(bob, &scopeNote{})
	require.NoError(t, err)
	require.Equal(t, 3, count)

	var page []scopeNote
	_, err = store.AllPage(bob, &page, 10, nil)
	require.NoError(t, err)
	require.Len(t, page, 3)

	// Index-backed Find, Range and Prefix skip the invisible postings. A match
	// that exists only in another scope reads as not found.
	var found []scopeNote
	require.ErrorIs(t, store.Find(bob, "Title", "alpha", &found), ErrNotFound)
	require.NoError(t, store.Find(bob, "Title", "shared-plan", &found))
	require.Len(t, found, 1)
	require.NoError(t, store.Find(bob, "Title", "beta", &found))
	require.Len(t, found, 1)

	// One by index must not reveal that alice's record exists.
	var one scopeNote
	require.ErrorIs(t, store.One(bob, "Title", "alpha", &one), ErrNotFound)
	require.NoError(t, store.One(bob, "Title", "beta", &one))

	require.NoError(t, store.Range(bob, "Score", 0, 10, &found))
	require.Len(t, found, 3)

	require.ErrorIs(t, store.Prefix(bob, "Title", "alpha", &found), ErrNotFound)
	require.NoError(t, store.Prefix(bob, "Title", "", &found))
	require.Len(t, found, 3)

	// GetMany reports another scope's record as missing.
	var many []scopeNote
	missing, err := store.GetMany(bob, []any{"a1", "b1"}, &many)
	require.NoError(t, err)
	require.Equal(t, []any{"a1"}, missing)
	require.Len(t, many, 1)

	// Iter streams only visible records.
	it, err := store.Select().Iter(bob, &scopeNote{})
	require.NoError(t, err)
	seen := 0
	for it.Next() {
		seen++
	}
	require.NoError(t, it.Err())
	require.NoError(t, it.Close())
	require.Equal(t, 3, seen)

	// A tenant-level reader sees only tenant-visible records.
	var tenantView []scopeNote
	require.NoError(t, store.All(tenantCtx(ctx), &tenantView))
	require.Len(t, tenantView, 1)
	require.Equal(t, "a3", tenantView[0].ID)

	// A different tenant sees nothing, through any path.
	other := WithScope(ctx, Scope{Tenant: "globex", Subject: "bob"})
	var globex []scopeNote
	require.NoError(t, store.All(other, &globex))
	require.Len(t, globex, 1)
	require.Equal(t, "g1", globex[0].ID)

	// A caller cannot overwrite or delete a record it cannot read.
	err = store.Save(bob, &scopeNote{ID: "a1", Title: "hijacked"})
	require.ErrorIs(t, err, ErrScopeDenied)
	require.ErrorIs(t, store.Update(bob, &scopeNote{ID: "a1", Title: "hijacked"}), ErrNotFound)
	require.ErrorIs(t, store.DeleteStruct(bob, &scopeNote{ID: "a1"}), ErrNotFound)
	require.NoError(t, store.One(aliceCtx(ctx), "ID", "a1", &one))
	require.Equal(t, "alpha", one.Title)
}

func TestScopeMissingFailsClosed(t *testing.T) {
	store := openScopeStore(t)
	ctx := context.Background()

	require.ErrorIs(t, store.Save(ctx, &scopeNote{ID: "n1", Title: "x"}), ErrNoScope)
	require.ErrorIs(t, store.Save(WithScope(ctx, Scope{Subject: "bob"}), &scopeNote{ID: "n1", Title: "x"}), ErrNoScope)

	require.NoError(t, store.Save(bobCtx(ctx), &scopeNote{ID: "n1", Title: "x"}))

	var notes []scopeNote
	require.ErrorIs(t, store.Select().Find(ctx, &notes), ErrNoScope)
	require.ErrorIs(t, store.All(ctx, &notes), ErrNoScope)
	_, err := store.Count(ctx, &scopeNote{})
	require.ErrorIs(t, err, ErrNoScope)
	_, err = store.GetMany(ctx, []any{"n1"}, &notes)
	require.ErrorIs(t, err, ErrNoScope)
	_, err = store.Select().Raw(ctx, nil)
	require.ErrorIs(t, err, ErrSampleRequired)
}

func TestScopeZeroValueIdentical(t *testing.T) {
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "plain.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })
	store, err := Open(context.Background(), bdb, Config{})
	require.NoError(t, err)

	require.False(t, store.scoped)

	note := &scopeNote{ID: "n1", Title: "x"}
	require.NoError(t, store.Save(context.Background(), note))
	// Nothing is stamped and no capability record is written.
	require.Empty(t, note.Tenant)
	require.Empty(t, note.Subject)
	require.Empty(t, note.Visible)
	require.Zero(t, store.caps)

	var caps []byte
	require.NoError(t, bdb.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(databaseInfo))
		if b == nil {
			return nil
		}
		caps = append(caps, b.Get([]byte(capabilitiesKey))...)
		return nil
	}))
	require.Empty(t, caps)
}

func TestScopeStoresFailClosedOnReopen(t *testing.T) {
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "caps.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })

	ctx := context.Background()
	store, err := Open(ctx, bdb, Config{
		ScopeFields: ScopeFields{Tenant: "Tenant", Subject: "Subject", Visible: "Visible"},
	})
	require.NoError(t, err)
	require.NoError(t, store.Save(bobCtx(ctx), &scopeNote{ID: "n1", Title: "x"}))

	// A build that opens the store without the field names cannot filter reads,
	// so it refuses to open instead of serving every tenant's rows.
	_, err = Open(ctx, bdb, Config{})
	require.ErrorIs(t, err, ErrScopeRequired)

	// A bit this build does not implement is refused as well.
	require.NoError(t, bdb.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(databaseInfo))
		raw := b.Get([]byte(capabilitiesKey))
		require.Len(t, raw, 8)
		return b.Put([]byte(capabilitiesKey), []byte{0x80, 0, 0, 0, 0, 0, 0, 1})
	}))
	_, err = Open(ctx, bdb, Config{
		ScopeFields: ScopeFields{Tenant: "Tenant", Subject: "Subject", Visible: "Visible"},
	})
	require.ErrorIs(t, err, ErrIncompatibleVersion)
}

func TestScopeConcurrentIsolation(t *testing.T) {
	store := openScopeStore(t)
	ctx := context.Background()

	const writers = 4
	const rounds = 25
	done := make(chan error, writers)
	for i := 0; i < writers; i++ {
		subject := []string{"alice", "bob", "carol", "dave"}[i]
		go func(subject string) {
			scope := WithScope(ctx, Scope{Tenant: "acme", Subject: subject})
			for j := 0; j < rounds; j++ {
				note := &scopeNote{ID: subject + "-" + string(rune('a'+j%26)), Title: "note", Score: j}
				if err := store.Save(scope, note); err != nil {
					done <- err
					return
				}
				var mine []scopeNote
				if err := store.All(scope, &mine); err != nil {
					done <- err
					return
				}
				for _, note := range mine {
					if note.Subject != subject {
						done <- errors.New("scope leak: " + note.Subject + " read by " + subject)
						return
					}
				}
			}
			done <- nil
		}(subject)
	}
	for i := 0; i < writers; i++ {
		require.NoError(t, <-done)
	}
}

func TestScopeSurvivesRotation(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "scope-rotate.db"), 0o600, &bolt.Options{Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = bdb.Close() })
	store, err := Open(context.Background(), bdb, Config{
		Secret:        key,
		EncryptValues: true,
		ScopeFields:   ScopeFields{Tenant: "Tenant", Subject: "Subject", Visible: "Visible"},
	})
	require.NoError(t, err)
	ctx := context.Background()

	require.NoError(t, store.Save(bobCtx(ctx), &scopeNote{ID: "n1", Title: "x"}))

	// The ownership lives in the sealed record value, so rotation and
	// verification cover it without an extra walker.
	next := make([]byte, 32)
	for i := range next {
		next[i] = byte(i + 100)
	}
	require.NoError(t, store.RotateAll(ctx, next))
	require.NoError(t, store.VerifyAll(ctx))

	var loaded scopeNote
	require.NoError(t, store.One(bobCtx(ctx), "ID", "n1", &loaded))
	require.Equal(t, "bob", loaded.Subject)
	var aliceView []scopeNote
	require.NoError(t, store.All(aliceCtx(ctx), &aliceView))
	require.Empty(t, aliceView)
}
