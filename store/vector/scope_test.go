package vector

import (
	"context"
	"errors"
	"github.com/malivvan/tempest/internal"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func scopeCollection(t *testing.T, scoped bool) (*Store, *Collection, *bolt.DB) {
	t.Helper()
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "scope.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = bdb.Close() })
	store, err := Open(context.Background(), bdb, Config{SharedDB: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	col, err := store.NewCollectionWithOptions(CollectionOptions{Name: "c", VectorLen: 2, Metric: Cosine, Scope: scoped})
	if err != nil {
		t.Fatalf("NewCollection: %v", err)
	}
	return store, col, bdb
}

func vectorScopeCtx(subject string) context.Context {
	return internal.With(context.Background(), internal.Scope{Tenant: "acme", Subject: subject})
}

func TestScopeIsolationVector(t *testing.T) {
	store, col, _ := scopeCollection(t, true)

	alice := vectorScopeCtx("alice")
	bob := vectorScopeCtx("bob")
	if err := col.UpsertContext(alice, []PointStruct{{ID: "a1", Vector: []float32{1, 0}, Payload: Payload{"tag": "alpha"}}}); err != nil {
		t.Fatalf("UpsertContext alice: %v", err)
	}
	if err := col.UpsertContext(bob, []PointStruct{{ID: "b1", Vector: []float32{1, 0}}}); err != nil {
		t.Fatalf("UpsertContext bob: %v", err)
	}

	// The ownership is stamped in the payload.
	point, err := col.GetContext(alice, "a1")
	if err != nil {
		t.Fatalf("GetContext: %v", err)
	}
	if got := payloadString(point.Payload, ScopeTenantPayloadKey); got != "acme" {
		t.Fatalf("tenant payload = %q, want acme", got)
	}
	if got := payloadString(point.Payload, ScopeSubjectPayloadKey); got != "alice" {
		t.Fatalf("subject payload = %q, want alice", got)
	}

	// Bob does not see alice's point through any read.
	hits, err := col.SearchContext(bob, []float32{1, 0}, nil, 10)
	if err != nil {
		t.Fatalf("SearchContext: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "b1" {
		t.Fatalf("SearchContext = %v, want only b1", hits)
	}
	if _, err := col.GetContext(bob, "a1"); !errors.Is(err, ErrPointNotFound) {
		t.Fatalf("GetContext foreign point = %v, want ErrPointNotFound", err)
	}
	points, err := col.GetPointsByFilterContext(bob, nil)
	if err != nil {
		t.Fatalf("GetPointsByFilterContext: %v", err)
	}
	if len(points) != 1 || points[0].ID != "b1" {
		t.Fatalf("GetPointsByFilterContext = %v, want only b1", points)
	}

	// Bob cannot take over alice's point.
	err = col.UpsertContext(bob, []PointStruct{{ID: "a1", Vector: []float32{0, 1}}})
	if !errors.Is(err, internal.ErrDenied) {
		t.Fatalf("UpsertContext over a foreign point = %v, want ErrDenied", err)
	}

	// A shared point from alice is visible to bob and to a tenant reader.
	shared := internal.With(context.Background(), internal.Scope{Tenant: "acme", Subject: "alice", Visible: internal.Shared})
	if err := col.UpsertContext(shared, []PointStruct{{ID: "a2", Vector: []float32{0, 1}}}); err != nil {
		t.Fatalf("UpsertContext shared: %v", err)
	}
	hits, err = col.SearchContext(bob, []float32{0, 1}, nil, 10)
	if err != nil {
		t.Fatalf("SearchContext shared: %v", err)
	}
	var sawShared bool
	for _, hit := range hits {
		if hit.ID == "a2" {
			sawShared = true
		}
		if hit.ID == "a1" {
			t.Fatalf("SearchContext returned a private point: %v", hits)
		}
	}
	if !sawShared {
		t.Fatalf("SearchContext missed the shared point: %v", hits)
	}
	tenant := internal.With(context.Background(), internal.Scope{Tenant: "acme"})
	if hits, err = col.SearchContext(tenant, []float32{1, 0}, nil, 10); err != nil || len(hits) != 0 {
		t.Fatalf("tenant reader saw private points: %v, %v", hits, err)
	}

	// Another tenant sees nothing.
	other := internal.With(context.Background(), internal.Scope{Tenant: "globex", Subject: "bob"})
	if hits, err = col.SearchContext(other, []float32{1, 0}, nil, 10); err != nil || len(hits) != 0 {
		t.Fatalf("SearchContext for another tenant = %v, %v", hits, err)
	}

	// The context-less entry points fail closed on a scoped collection.
	if err := col.Upsert([]PointStruct{{ID: "x", Vector: []float32{1, 1}}}); !errors.Is(err, ErrScopeRequired) {
		t.Fatalf("Upsert = %v, want ErrScopeRequired", err)
	}
	if _, err := col.Search([]float32{1, 0}, nil, 10); !errors.Is(err, ErrScopeRequired) {
		t.Fatalf("Search = %v, want ErrScopeRequired", err)
	}
	if _, err := col.GetPointsByFilter(nil); !errors.Is(err, ErrScopeRequired) {
		t.Fatalf("GetPointsByFilter = %v, want ErrScopeRequired", err)
	}
	if _, err := col.Get("a1"); !errors.Is(err, ErrScopeRequired) {
		t.Fatalf("Get = %v, want ErrScopeRequired", err)
	}

	// Missing scope fails closed.
	if err := col.UpsertContext(context.Background(), []PointStruct{{ID: "y", Vector: []float32{1, 1}}}); !errors.Is(err, internal.ErrMissing) {
		t.Fatalf("UpsertContext without scope = %v, want ErrMissing", err)
	}

	// The reserved payload keys are owned by the store.
	err = col.UpsertContext(alice, []PointStruct{{ID: "z", Vector: []float32{1, 1}, Payload: Payload{ScopeSubjectPayloadKey: "bob"}}})
	if err == nil {
		t.Fatal("UpsertContext accepted a reserved scope payload key")
	}

	// Reopening with the other mode fails closed.
	_, err = store.NewCollectionWithOptions(CollectionOptions{Name: "c", VectorLen: 2, Metric: Cosine})
	if !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("reopen without Scope = %v, want ErrInvalidConfig", err)
	}
}

func TestScopeZeroValueVector(t *testing.T) {
	_, col, _ := scopeCollection(t, false)
	if err := col.Upsert([]PointStruct{{ID: "p1", Vector: []float32{1, 0}}}); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	hits, err := col.Search([]float32{1, 0}, nil, 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("Search = %v, %v", hits, err)
	}
	point, err := col.Get("p1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if payloadString(point.Payload, ScopeTenantPayloadKey) != "" {
		t.Fatalf("unscoped point carries a tenant stamp: %v", point.Payload)
	}
}

func TestScopeSurvivesRotation(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	bdb, err := bolt.Open(filepath.Join(t.TempDir(), "scope-rotate.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = bdb.Close() })
	store, err := Open(context.Background(), bdb, Config{SharedDB: true, Secret: key, EncryptPoints: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	col, err := store.NewCollectionWithOptions(CollectionOptions{Name: "c", VectorLen: 2, Metric: Cosine, Scope: true})
	if err != nil {
		t.Fatalf("NewCollection: %v", err)
	}
	ctx := context.Background()
	if err := col.UpsertContext(vectorScopeCtx("alice"), []PointStruct{{ID: "a1", Vector: []float32{1, 0}}}); err != nil {
		t.Fatalf("UpsertContext: %v", err)
	}

	next := make([]byte, 32)
	for i := range next {
		next[i] = byte(i + 100)
	}
	if err := store.RotateAll(ctx, next); err != nil {
		t.Fatalf("RotateAll: %v", err)
	}
	if err := store.VerifyAll(ctx); err != nil {
		t.Fatalf("VerifyAll: %v", err)
	}
	if hits, err := col.SearchContext(vectorScopeCtx("alice"), []float32{1, 0}, nil, 10); err != nil || len(hits) != 1 {
		t.Fatalf("alice lost her point after rotation: %v, %v", hits, err)
	}
	if hits, err := col.SearchContext(vectorScopeCtx("bob"), []float32{1, 0}, nil, 10); err != nil || len(hits) != 0 {
		t.Fatalf("rotation lost the scope filter: %v, %v", hits, err)
	}
}
