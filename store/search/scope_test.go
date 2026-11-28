package search

import (
	"context"
	"errors"
	"testing"

	"github.com/malivvan/tempest/internal/bucket"
	"github.com/malivvan/tempest/internal/scope"
	bolt "go.etcd.io/bbolt"
)

func scopeCtx(subject string) context.Context {
	return scope.With(context.Background(), scope.Scope{Tenant: "acme", Subject: subject})
}

func TestScopeIsolationSearch(t *testing.T) {
	s, bdb := testStore(t, Config{})
	ctx := context.Background()

	idx, err := s.Open("docs", Config{Scope: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := idx.Upsert(scopeCtx("alice"), "a1", "alpha secret"); err != nil {
		t.Fatalf("Upsert alice: %v", err)
	}
	if err := idx.Upsert(scopeCtx("bob"), "b1", "beta secret"); err != nil {
		t.Fatalf("Upsert bob: %v", err)
	}

	bob := scopeCtx("bob")
	hits, err := idx.Search(bob, "secret", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "b1" {
		t.Fatalf("Search(secret) = %v, want only b1", hits)
	}

	// A shared document from alice is visible to bob; a tenant one needs a
	// tenant-level reader.
	shared := scope.With(ctx, scope.Scope{Tenant: "acme", Subject: "alice", Visible: scope.Shared})
	if err := idx.Upsert(shared, "a2", "alpha shared"); err != nil {
		t.Fatalf("Upsert shared: %v", err)
	}
	if hits, err = idx.Search(bob, "shared", 10); err != nil || len(hits) != 1 {
		t.Fatalf("Search(shared) = %v, %v, want a2", hits, err)
	}

	// Another tenant sees nothing.
	other := scope.With(ctx, scope.Scope{Tenant: "globex", Subject: "bob"})
	if hits, err = idx.Search(other, "secret", 10); err != nil || len(hits) != 0 {
		t.Fatalf("Search for another tenant = %v, %v, want no hits", hits, err)
	}

	// Without a scope the index fails closed on both write and read.
	if err := idx.Upsert(ctx, "x", "alpha"); !errors.Is(err, ErrNoScope) {
		t.Fatalf("Upsert without scope = %v, want ErrNoScope", err)
	}
	if _, err := idx.Search(ctx, "secret", 10); !errors.Is(err, ErrNoScope) {
		t.Fatalf("Search without scope = %v, want ErrNoScope", err)
	}

	// Bob cannot delete alice's document.
	if err := idx.Delete(bob, "a1"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if hits, err = idx.Search(scopeCtx("alice"), "secret", 10); err != nil || len(hits) != 1 {
		t.Fatalf("alice lost her document: %v, %v", hits, err)
	}

	// The scope mode is persisted and fail-closed: reopening without it, or
	// with it against an unscoped index, is refused.
	if _, err := s.Open("docs", Config{}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Open without Scope = %v, want ErrInvalidConfig", err)
	}
	plain, err := s.Open("plain", Config{})
	if err != nil {
		t.Fatalf("Open plain: %v", err)
	}
	if err := plain.Upsert(ctx, "d1", "text"); err != nil {
		t.Fatalf("Upsert plain: %v", err)
	}
	if _, err := s.Open("plain", Config{Scope: true}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Open scoped over plain index = %v, want ErrInvalidConfig", err)
	}

	// A scoped index is format 4, which an older build refuses.
	if err := bdb.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(bucket.SEARCH)).Bucket([]byte("docs"))
		raw := b.Get([]byte(versionKey))
		var version uint64
		for i := len(raw) - 1; i >= 0; i-- {
			version = version<<8 | uint64(raw[i])
		}
		if version != FormatVersionScope {
			t.Fatalf("version = %d, want %d", version, FormatVersionScope)
		}
		return nil
	}); err != nil {
		t.Fatalf("read version: %v", err)
	}
}

func TestScopeZeroValueSearch(b *testing.T) {
	s, _ := testStore(b, Config{})
	idx, err := s.Open("docs", Config{})
	if err != nil {
		b.Fatalf("Open: %v", err)
	}
	if idx.scope {
		b.Fatal("index is scoped without opting in")
	}
	if err := idx.Upsert(context.Background(), "d1", "plain text"); err != nil {
		b.Fatalf("Upsert: %v", err)
	}
	if hits, err := idx.Search(context.Background(), "plain", 10); err != nil || len(hits) != 1 {
		b.Fatalf("Search = %v, %v", hits, err)
	}
}

func TestScopeSurvivesRotationAndExport(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	s, _ := testStore(t, Config{Secret: key, EncryptValues: true})
	ctx := context.Background()

	idx, err := s.Open("docs", Config{Scope: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := idx.Upsert(scopeCtx("alice"), "a1", "alpha secret"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	// The scope fields live in the sealed document record, so rotation and
	// verification must cover them without an extra walker.
	next := make([]byte, 32)
	for i := range next {
		next[i] = byte(i + 100)
	}
	if err := s.RotateAll(ctx, next); err != nil {
		t.Fatalf("RotateAll: %v", err)
	}
	if err := s.VerifyAll(ctx); err != nil {
		t.Fatalf("VerifyAll: %v", err)
	}
	rotated, err := s.Open("docs", Config{Scope: true})
	if err != nil {
		t.Fatalf("reopen after rotation: %v", err)
	}
	if hits, err := rotated.Search(scopeCtx("alice"), "secret", 10); err != nil || len(hits) != 1 {
		t.Fatalf("Search after rotation = %v, %v", hits, err)
	}
	if hits, err := rotated.Search(scopeCtx("bob"), "secret", 10); err != nil || len(hits) != 0 {
		t.Fatalf("Search after rotation leaked to bob: %v, %v", hits, err)
	}

	// The exported snapshot carries the ownership and the scope mode.
	meta, err := rotated.Meta(ctx)
	if err != nil {
		t.Fatalf("Meta: %v", err)
	}
	docs, err := rotated.Docs(ctx)
	if err != nil {
		t.Fatalf("Docs: %v", err)
	}
	if !meta.Scope || len(docs) != 1 || docs[0].Tenant != "acme" || docs[0].Subject != "alice" {
		t.Fatalf("export snapshot lost ownership: %+v %+v", meta, docs)
	}
	terms, err := rotated.Terms(ctx)
	if err != nil {
		t.Fatalf("Terms: %v", err)
	}
	restored, _ := testStore(t, Config{Secret: key, EncryptValues: true})
	if err := restored.RestoreIndex(ctx, "docs", Config{}, meta, docs, terms); err != nil {
		t.Fatalf("RestoreIndex: %v", err)
	}
	back, err := restored.Open("docs", Config{Scope: true})
	if err != nil {
		t.Fatalf("reopen restored: %v", err)
	}
	if hits, err := back.Search(scopeCtx("alice"), "secret", 10); err != nil || len(hits) != 1 {
		t.Fatalf("Search after restore = %v, %v", hits, err)
	}
}
