package object

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/malivvan/tempest/internal/bucket"
	"github.com/malivvan/tempest/internal/scope"
	bolt "go.etcd.io/bbolt"
)

func openScopeStore(t *testing.T, cfg Config) *Store {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "scope.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = bdb.Close() })
	cfg.Root = [][]byte{[]byte(bucket.OBJECT)}
	s, err := Open(context.Background(), bdb, cfg)
	if err != nil {
		t.Fatalf("object.Open: %v", err)
	}
	return s
}

func scopeCtx(subject string) context.Context {
	return scope.With(context.Background(), scope.Scope{Tenant: "acme", Subject: subject})
}

func TestScopeIsolationObject(t *testing.T) {
	s := openScopeStore(t, Config{Scope: true})
	ctx := context.Background()

	if _, err := s.Put(scopeCtx("alice"), "docs", "a.txt", bytes.NewReader([]byte("alpha")), 5, "text/plain"); err != nil {
		t.Fatalf("Put alice: %v", err)
	}
	if _, err := s.Put(scopeCtx("bob"), "docs", "b.txt", bytes.NewReader([]byte("beta")), 4, "text/plain"); err != nil {
		t.Fatalf("Put bob: %v", err)
	}

	bob := scopeCtx("bob")
	if _, _, err := s.Get(bob, "docs", "a.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Get foreign object = %v, want ErrNotExist", err)
	}
	if _, ok, err := s.Stat(bob, "docs", "a.txt"); err != nil || ok {
		t.Fatalf("Stat foreign object = %v, %v, want missing", ok, err)
	}
	if s.Exists(bob, "docs", "a.txt") {
		t.Fatal("Exists reported a foreign object")
	}
	infos, err := s.List(bob, "docs", "")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(infos) != 1 || infos[0].Key != "b.txt" {
		t.Fatalf("List = %v, want only b.txt", infos)
	}
	if err := s.Delete(bob, "docs", "a.txt"); err != nil {
		t.Fatalf("Delete foreign object: %v", err)
	}
	if _, _, err := s.Get(scopeCtx("alice"), "docs", "a.txt"); err != nil {
		t.Fatalf("alice lost her object: %v", err)
	}

	// Without a scope the store fails closed.
	if _, err := s.Put(ctx, "docs", "x.txt", bytes.NewReader([]byte("x")), 1, ""); !errors.Is(err, scope.ErrMissing) {
		t.Fatalf("Put without scope = %v, want ErrMissing", err)
	}
	if _, _, err := s.Get(ctx, "docs", "b.txt"); !errors.Is(err, scope.ErrMissing) {
		t.Fatalf("Get without scope = %v, want ErrMissing", err)
	}

	// Another tenant sees nothing.
	other := scope.With(ctx, scope.Scope{Tenant: "globex", Subject: "bob"})
	if infos, err := s.List(other, "docs", ""); err != nil || len(infos) != 0 {
		t.Fatalf("List for another tenant = %v, %v", infos, err)
	}
}

func TestScopeZeroValueObject(t *testing.T) {
	s := openScopeStore(t, Config{})
	if _, err := s.Put(context.Background(), "docs", "a.txt", bytes.NewReader([]byte("alpha")), 5, ""); err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, _, err := s.Get(context.Background(), "docs", "a.txt"); err != nil {
		t.Fatalf("Get: %v", err)
	}
}

func TestScopeSurvivesRotation(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	s := openScopeStore(t, Config{Secret: key, EncryptValues: true, Scope: true})
	ctx := context.Background()

	if _, err := s.Put(scopeCtx("alice"), "docs", "a.txt", bytes.NewReader([]byte("alpha")), 5, ""); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// The ownership lives in the sealed object record, so rotation and
	// verification cover it without an extra walker.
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
	if _, _, err := s.Get(scopeCtx("alice"), "docs", "a.txt"); err != nil {
		t.Fatalf("alice lost her object after rotation: %v", err)
	}
	if _, _, err := s.Get(scopeCtx("bob"), "docs", "a.txt"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rotation lost the scope filter: %v", err)
	}
}
