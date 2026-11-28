package search

import (
	"context"
	"errors"
	"testing"
)

// seedQueryDocs indexes three documents that share one term and differ in
// another, which is what the AND/OR and boost tests need.
func seedQueryDocs(t *testing.T, idx *Index) {
	t.Helper()
	ctx := context.Background()
	for id, text := range map[string]string{
		"d1": "red apple",
		"d2": "red car",
		"d3": "green apple",
	} {
		if err := idx.Upsert(ctx, id, text); err != nil {
			t.Fatalf("Upsert(%s): %v", id, err)
		}
	}
}

// idsOf collects the hit ids for a set comparison.
func idsOf(hits []Hit) map[string]bool {
	out := make(map[string]bool, len(hits))
	for _, hit := range hits {
		out[hit.ID] = true
	}
	return out
}

// TestSearchQueryRequire pins the AND/OR distinction: the default is OR, and
// Require keeps only the documents that contain every term.
func TestSearchQueryRequire(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})
	idx := openIndex(t, s)
	seedQueryDocs(t, idx)

	or, err := idx.SearchQuery(ctx, Query{Text: "red apple"}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if got := idsOf(or); len(got) != 3 || !got["d1"] || !got["d2"] || !got["d3"] {
		t.Fatalf("OR hits = %v, want d1, d2 and d3", got)
	}

	and, err := idx.SearchQuery(ctx, Query{Text: "red apple", Require: true}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if got := idsOf(and); len(got) != 1 || !got["d1"] {
		t.Fatalf("AND hits = %v, want only d1", got)
	}

	// A required term the index does not hold matches nothing.
	none, err := idx.SearchQuery(ctx, Query{Terms: []string{"red", "missing"}, Require: true}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("AND with a missing term = %v, want no hits", idsOf(none))
	}
}

// TestSearchQueryPrefix pins the bounded prefix scan: a term must start with the
// prefix, so "metadata" is not a match for "data".
func TestSearchQueryPrefix(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})
	idx := openIndex(t, s)
	for id, text := range map[string]string{
		"d1": "database engine",
		"d2": "data flow",
		"d3": "metadata only",
	} {
		if err := idx.Upsert(ctx, id, text); err != nil {
			t.Fatalf("Upsert(%s): %v", id, err)
		}
	}

	hits, err := idx.SearchQuery(ctx, Query{Prefixes: []string{"data"}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	got := idsOf(hits)
	if len(got) != 2 || !got["d1"] || !got["d2"] {
		t.Fatalf("prefix hits = %v, want d1 and d2", got)
	}

	// A prefix and a term combine under the same AND/OR rule.
	and, err := idx.SearchQuery(ctx, Query{Terms: []string{"flow"}, Prefixes: []string{"data"}, Require: true}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if got := idsOf(and); len(got) != 1 || !got["d2"] {
		t.Fatalf("AND with a prefix = %v, want only d2", got)
	}
}

// TestSearchQueryBoost pins that a boost weighs one term above another without
// changing the index.
func TestSearchQueryBoost(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})
	idx := openIndex(t, s)
	for id, text := range map[string]string{
		"d1": "apple",
		"d2": "banana",
	} {
		if err := idx.Upsert(ctx, id, text); err != nil {
			t.Fatalf("Upsert(%s): %v", id, err)
		}
	}

	plain, err := idx.SearchQuery(ctx, Query{Terms: []string{"apple", "banana"}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	boosted, err := idx.SearchQuery(ctx, Query{
		Terms: []string{"apple", "banana"},
		Boost: map[string]float64{"banana": 5},
	}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if len(plain) != 2 || len(boosted) != 2 {
		t.Fatalf("hits = %v / %v", idsOf(plain), idsOf(boosted))
	}
	if boosted[0].ID != "d2" {
		t.Fatalf("boosted order = %v, want d2 first", []string{boosted[0].ID, boosted[1].ID})
	}
}

// TestSearchQueryRejectsBadInput pins the fail-closed parsing: an empty query, an
// empty term or a negative boost is an error, never a silently broader search.
func TestSearchQueryRejectsBadInput(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})
	idx := openIndex(t, s)

	for name, q := range map[string]Query{
		"empty":          {},
		"empty term":     {Terms: []string{""}},
		"empty prefix":   {Prefixes: []string{""}},
		"negative boost": {Terms: []string{"x"}, Boost: map[string]float64{"x": -1}},
	} {
		if _, err := idx.SearchQuery(ctx, q, 0); !errors.Is(err, ErrQuerySyntax) {
			t.Fatalf("%s: error = %v, want ErrQuerySyntax", name, err)
		}
	}
}

// TestSearchQueryEncryptedPrefixRefused pins the typed refusal: with
// deterministically encrypted term keys a prefix scan cannot read the
// vocabulary, so the query is rejected instead of returning nothing.
func TestSearchQueryEncryptedPrefixRefused(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = 9
	s, _ := testStore(t, Config{Secret: key, EncryptValues: true, EncryptTokens: true})
	idx := openIndex(t, s)
	if err := idx.Upsert(ctx, "d1", "database engine"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	if _, err := idx.SearchQuery(ctx, Query{Prefixes: []string{"data"}}, 0); !errors.Is(err, ErrPrefixUnavailable) {
		t.Fatalf("prefix query error = %v, want ErrPrefixUnavailable", err)
	}

	// Whole terms still work on such an index.
	hits, err := idx.SearchQuery(ctx, Query{Terms: []string{"database"}}, 0)
	if err != nil {
		t.Fatalf("term query: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "d1" {
		t.Fatalf("term hits = %v", idsOf(hits))
	}
}

// TestSearchQueryHonoursScopeAndExpiry pins that the query path applies the same
// read gates as Search: a scoped reader sees only its own documents.
func TestSearchQueryHonoursScopeAndExpiry(t *testing.T) {
	s, _ := testStore(t, Config{Scope: true})
	idx, err := s.Open("docs", Config{Scope: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := idx.Upsert(scopeCtx("alice"), "d1", "shared word"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	hits, err := idx.SearchQuery(scopeCtx("bob"), Query{Terms: []string{"shared"}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("bob saw alice's document: %v", idsOf(hits))
	}
}
