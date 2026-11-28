package search

import (
	"context"
	"errors"
	"testing"

	"github.com/malivvan/tempest/internal"
	bolt "go.etcd.io/bbolt"
)

// openPositionsIndex opens name with positions and retained text, which is what
// phrase and snippet queries need.
func openPositionsIndex(t *testing.T, s *Store, name string, cfg Config) *Index {
	t.Helper()
	cfg.Positions = true
	cfg.StoreText = true
	idx, err := s.Open(name, cfg)
	if err != nil {
		t.Fatalf("Open index: %v", err)
	}
	return idx
}

// seedPhraseDocs indexes documents where the phrase terms either sit adjacent
// or merely appear somewhere in the document.
func seedPhraseDocs(t *testing.T, idx *Index) {
	t.Helper()
	ctx := context.Background()
	for id, text := range map[string]string{
		"adjacent":    "the quick brown fox jumps",
		"separated":   "the quick agile brown fox",
		"reversed":    "brown quick the fox",
		"single_only": "quick fox",
	} {
		if err := idx.Upsert(ctx, id, text); err != nil {
			t.Fatalf("Upsert(%s): %v", id, err)
		}
	}
}

// TestSearchPhrase pins phrase adjacency: only the document where the terms are
// consecutive and in order is a hit, not every document that holds both terms.
func TestSearchPhrase(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})
	idx := openPositionsIndex(t, s, "docs", Config{})
	seedPhraseDocs(t, idx)

	hits, err := idx.SearchQuery(ctx, Query{Phrases: [][]string{{"quick", "brown"}}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if got := idsOf(hits); len(got) != 1 || !got["adjacent"] {
		t.Fatalf("phrase hits = %v, want only adjacent", got)
	}

	// The same two terms without phrase semantics match three documents, which
	// is what makes the adjacency check meaningful.
	terms, err := idx.SearchQuery(ctx, Query{Terms: []string{"quick", "brown"}, Require: true}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if got := idsOf(terms); len(got) != 3 {
		t.Fatalf("AND hits = %v, want adjacent, separated and reversed", got)
	}

	// A required phrase keeps its neighbours: the document with both terms but a
	// different word order is excluded.
	combined, err := idx.SearchQuery(ctx, Query{
		Terms:   []string{"fox"},
		Phrases: [][]string{{"quick", "brown"}},
		Require: true,
	}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if got := idsOf(combined); len(got) != 1 || !got["adjacent"] {
		t.Fatalf("required phrase hits = %v, want only adjacent", got)
	}

	// A phrase the index cannot locate matches nothing, and an empty phrase is
	// rejected rather than treated as "any document".
	if hits, err := idx.SearchQuery(ctx, Query{Phrases: [][]string{{"quick", "missing"}}}, 0); err != nil || len(hits) != 0 {
		t.Fatalf("missing phrase = %v, %v", hits, err)
	}
	if _, err := idx.SearchQuery(ctx, Query{Phrases: [][]string{{"quick", ""}}}, 0); !errors.Is(err, ErrQuerySyntax) {
		t.Fatalf("empty phrase term error = %v, want ErrQuerySyntax", err)
	}
}

// TestSearchPhraseNeedsPositions pins the fail-closed path: an index written
// without positions refuses a phrase query instead of matching on terms alone.
func TestSearchPhraseNeedsPositions(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})
	idx := openIndex(t, s)
	seedPhraseDocs(t, idx)

	if _, err := idx.SearchQuery(ctx, Query{Phrases: [][]string{{"quick", "brown"}}}, 0); !errors.Is(err, ErrPositionsUnavailable) {
		t.Fatalf("phrase error = %v, want ErrPositionsUnavailable", err)
	}
}

// TestSearchPositionsFormatVersion pins the format revision: an index without
// positions keeps writing format 1, and the first positioned document raises
// the index to format 5.
func TestSearchPositionsFormatVersion(t *testing.T) {
	ctx := context.Background()
	s, bdb := testStore(t, Config{})

	plain := openIndex(t, s)
	if err := plain.Upsert(ctx, "a", "red apple"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if v := indexVersion(t, bdb, "docs"); v != FormatVersion {
		t.Fatalf("version = %d, want %d", v, FormatVersion)
	}

	positioned := openPositionsIndex(t, s, "positioned", Config{})
	if err := positioned.Upsert(ctx, "b", "green apple"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if v := indexVersion(t, bdb, "positioned"); v != FormatVersionPositions {
		t.Fatalf("version = %d, want %d", v, FormatVersionPositions)
	}

	// Positions survive a reopen, and the meta reports them.
	again, err := s.Open("positioned", Config{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	meta, err := again.Meta(ctx)
	if err != nil {
		t.Fatalf("Meta: %v", err)
	}
	if !meta.Positions || !meta.StoreText {
		t.Fatalf("meta = %+v, want Positions and StoreText", meta)
	}
	hits, err := again.SearchQuery(ctx, Query{Phrases: [][]string{{"green", "apple"}}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery after reopen: %v", err)
	}
	if got := idsOf(hits); len(got) != 1 || !got["b"] {
		t.Fatalf("phrase hits after reopen = %v, want only b", got)
	}
}

// indexVersion reads the persisted format revision of one index.
func indexVersion(t *testing.T, bdb *bolt.DB, name string) uint64 {
	t.Helper()
	var version uint64
	if err := bdb.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(internal.SEARCH)).Bucket([]byte(name))
		if b == nil {
			return nil
		}
		raw := b.Get([]byte(versionKey))
		if len(raw) != 8 {
			return nil
		}
		for i := len(raw) - 1; i >= 0; i-- {
			version = version<<8 | uint64(raw[i])
		}
		return nil
	}); err != nil {
		t.Fatalf("read version: %v", err)
	}
	return version
}

// TestReindexBackfillsPositions pins the migration path: an index written
// without positions gains them from Reindex, which is the only way to backfill
// existing documents.
func TestReindexBackfillsPositions(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})

	idx, err := s.Open("docs", Config{StoreText: true})
	if err != nil {
		t.Fatalf("Open index: %v", err)
	}
	seedPhraseDocs(t, idx)
	if _, err := idx.SearchQuery(ctx, Query{Phrases: [][]string{{"quick", "brown"}}}, 0); !errors.Is(err, ErrPositionsUnavailable) {
		t.Fatalf("phrase error = %v, want ErrPositionsUnavailable", err)
	}

	// Reopening with Positions requests them for the rebuild.
	withPositions, err := s.Open("docs", Config{StoreText: true, Positions: true})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if n, err := withPositions.Reindex(ctx); err != nil || n != 4 {
		t.Fatalf("Reindex = %d, %v; want 4 documents", n, err)
	}
	hits, err := withPositions.SearchQuery(ctx, Query{Phrases: [][]string{{"quick", "brown"}}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if got := idsOf(hits); len(got) != 1 || !got["adjacent"] {
		t.Fatalf("phrase hits = %v, want only adjacent", got)
	}
}

// TestSearchFuzzy pins bounded edit-distance expansion and the refusal on an
// index whose vocabulary is encrypted.
func TestSearchFuzzy(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})
	idx := openIndex(t, s)
	// "search" is the query; "searches" is two edits away and "searching" three.
	for id, text := range map[string]string{
		"d1": "search index",
		"d2": "searches index",
		"d3": "searching index",
		"d4": "unrelated preamble",
	} {
		if err := idx.Upsert(ctx, id, text); err != nil {
			t.Fatalf("Upsert(%s): %v", id, err)
		}
	}

	one, err := idx.SearchQuery(ctx, Query{Fuzzy: []Fuzzy{{Term: "search"}}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if got := idsOf(one); len(got) != 1 || !got["d1"] {
		t.Fatalf("distance-1 hits = %v, want only d1", got)
	}
	two, err := idx.SearchQuery(ctx, Query{Fuzzy: []Fuzzy{{Term: "search", MaxDistance: 2}}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if got := idsOf(two); len(got) != 2 || !got["d1"] || !got["d2"] {
		t.Fatalf("distance-2 hits = %v, want d1 and d2", got)
	}
	three, err := idx.SearchQuery(ctx, Query{Fuzzy: []Fuzzy{{Term: "search", MaxDistance: 3}}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if got := idsOf(three); len(got) != 3 || !got["d1"] || !got["d2"] || !got["d3"] {
		t.Fatalf("distance-3 hits = %v, want d1, d2 and d3", got)
	}

	// A required fuzzy constraint with no expansion matches nothing, and an
	// out-of-range distance is rejected instead of scanning the whole
	// vocabulary.
	if hits, err := idx.SearchQuery(ctx, Query{Fuzzy: []Fuzzy{{Term: "zzz"}}, Require: true}, 0); err != nil || len(hits) != 0 {
		t.Fatalf("no-expansion fuzzy = %v, %v; want no hits", hits, err)
	}
	if _, err := idx.SearchQuery(ctx, Query{Fuzzy: []Fuzzy{{Term: "search", MaxDistance: maxFuzzyDistance + 1}}}, 0); !errors.Is(err, ErrQuerySyntax) {
		t.Fatalf("wide fuzzy error = %v, want ErrQuerySyntax", err)
	}

	// Fuzzy matching scans the term keys, so an index that encrypts them cannot
	// answer it.
	secret := []byte("0123456789abcdef0123456789abcdef")
	encrypted, err := Open(ctx, s.db, Config{Root: [][]byte{[]byte(internal.SEARCH)}, Secret: secret, EncryptTokens: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	encIdx, err := encrypted.Open("secrets", Config{})
	if err != nil {
		t.Fatalf("Open index: %v", err)
	}
	if err := encIdx.Upsert(ctx, "e1", "hidden terms"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if _, err := encIdx.SearchQuery(ctx, Query{Fuzzy: []Fuzzy{{Term: "hidden"}}}, 0); !errors.Is(err, ErrFuzzyUnavailable) {
		t.Fatalf("encrypted fuzzy error = %v, want ErrFuzzyUnavailable", err)
	}
}

// TestSearchSnippetsAddressOriginal pins the snippet contract: every excerpt is
// a byte range of the indexed text, and an index without retained text refuses
// to invent one.
func TestSearchSnippetsAddressOriginal(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})
	idx := openPositionsIndex(t, s, "docs", Config{})

	const long = "Tempest keeps the tail of the record on disk and reads it back " +
		"without loading the whole bucket into memory, which is what makes the " +
		"store usable on a machine that cannot hold the data set."
	for id, text := range map[string]string{
		"long":  long,
		"short": "the store is small",
	} {
		if err := idx.Upsert(ctx, id, text); err != nil {
			t.Fatalf("Upsert(%s): %v", id, err)
		}
	}

	hits, err := idx.SearchQuery(ctx, Query{Terms: []string{"bucket"}, Snippets: &SnippetOptions{}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "long" {
		t.Fatalf("hits = %+v, want only long", hits)
	}
	if len(hits[0].Snippets) == 0 {
		t.Fatalf("no snippets for %+v", hits[0])
	}
	for _, snippet := range hits[0].Snippets {
		if long[snippet.Start:snippet.End] != snippet.Text {
			t.Fatalf("snippet %+v does not address the original text", snippet)
		}
		if !contains(snippet.Text, "bucket") {
			t.Fatalf("snippet %q does not contain the term", snippet.Text)
		}
	}

	// The limit is honoured.
	many, err := idx.SearchQuery(ctx, Query{Terms: []string{"the"}, Snippets: &SnippetOptions{Limit: 1, Width: 8}}, 0)
	if err != nil {
		t.Fatalf("SearchQuery: %v", err)
	}
	for _, hit := range many {
		if len(hit.Snippets) > 1 {
			t.Fatalf("hit %s has %d snippets, want at most 1", hit.ID, len(hit.Snippets))
		}
	}

	// An index that kept no text cannot produce an excerpt.
	bare, err := s.Open("bare", Config{})
	if err != nil {
		t.Fatalf("Open index: %v", err)
	}
	if err := bare.Upsert(ctx, "b", "no text retained here"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if _, err := bare.SearchQuery(ctx, Query{Terms: []string{"retained"}, Snippets: &SnippetOptions{}}, 0); !errors.Is(err, ErrTextUnavailable) {
		t.Fatalf("error = %v, want ErrTextUnavailable", err)
	}
}

// contains is a small helper so the test reads as a substring check.
func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}

// TestSearchQueryCursorStable pins the cursor contract: pages do not duplicate
// or skip a hit, and a cursor from another query is refused.
func TestSearchQueryCursorStable(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})
	idx := openIndex(t, s)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		if err := idx.Upsert(ctx, id, "shared term"); err != nil {
			t.Fatalf("Upsert(%s): %v", id, err)
		}
	}

	q := Query{Terms: []string{"shared"}}
	var (
		seen   []string
		cursor *QueryCursor
	)
	for page := 0; page < 10; page++ {
		hits, next, err := idx.SearchQueryPage(ctx, q, 2, cursor)
		if err != nil {
			t.Fatalf("SearchQueryPage: %v", err)
		}
		for _, hit := range hits {
			seen = append(seen, hit.ID)
		}
		if next == nil {
			break
		}
		cursor = next
	}
	if len(seen) != 5 {
		t.Fatalf("paged ids = %v, want 5 distinct", seen)
	}
	unique := map[string]bool{}
	for _, id := range seen {
		if unique[id] {
			t.Fatalf("id %q appeared twice in %v", id, seen)
		}
		unique[id] = true
	}

	// A cursor from a different query is refused rather than resuming at an
	// unrelated position.
	_, cursor, err := idx.SearchQueryPage(ctx, q, 1, nil)
	if err != nil || cursor == nil {
		t.Fatalf("first page = %v, %v", cursor, err)
	}
	other := Query{Terms: []string{"shared"}, Require: true}
	if _, _, err := idx.SearchQueryPage(ctx, other, 1, cursor); !errors.Is(err, ErrCursorMismatch) {
		t.Fatalf("mismatched cursor error = %v, want ErrCursorMismatch", err)
	}
}

// TestSearchQueryUnsupportedSyntax pins the typed rejection of queries the
// index cannot interpret: none of them silently degrades to a broader search.
func TestSearchQueryUnsupportedSyntax(t *testing.T) {
	ctx := context.Background()
	s, _ := testStore(t, Config{})
	idx := openPositionsIndex(t, s, "docs", Config{})
	if err := idx.Upsert(ctx, "a", "red apple"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}

	cases := map[string]Query{
		"empty":            {},
		"empty term":       {Terms: []string{""}},
		"empty prefix":     {Prefixes: []string{""}},
		"negative boost":   {Terms: []string{"red"}, Boost: map[string]float64{"red": -1}},
		"empty phrase":     {Phrases: [][]string{{}}},
		"empty fuzzy term": {Fuzzy: []Fuzzy{{Term: ""}}},
	}
	for name, q := range cases {
		if _, err := idx.SearchQuery(ctx, q, 0); !errors.Is(err, ErrQuerySyntax) {
			t.Fatalf("%s: error = %v, want ErrQuerySyntax", name, err)
		}
	}
	if _, err := idx.SearchQuery(ctx, Query{Terms: []string{"red"}}, 0); err != nil {
		t.Fatalf("valid query: %v", err)
	}
}
