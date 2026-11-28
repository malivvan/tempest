# search

`search` is a full-text index for tempest: one document per id, BM25 ranking, and
tokenizers for word text and CJK scripts. The package was historically named
`fts`; its key label (`tempest/fts/v1`) keeps that name, so existing indexes stay
readable. It lives under the `search` root bucket (`bucket.SEARCH`) in the same
bbolt file and
participates in [cross-store transactions](../../README.md#cross-store-transactions).

```go
idx, err := store.Search().Open("articles", search.Config{})
if err != nil {
    log.Fatal(err)
}

err = idx.Upsert(ctx, "article-42", "tempest keeps records, files, series and vectors")
hits, err := idx.Search(ctx, "vectors", 10) // []search.Hit, best first
```

## How it works

- Text is tokenized into terms. The index stores a posting list per term
  (`terms/`) and a record per document (`docs/`) holding its length and term
  frequencies.
- `Upsert` replaces any previous version of the document atomically: old
  postings are removed before new ones are written, and the corpus count and
  total length are adjusted in the same transaction.
- `Delete` removes the postings and the document, and updates the statistics.
  Deleting an unknown id is a no-op.
- `Search` scores candidates with BM25 (`DefaultK1` 1.2, `DefaultB` 0.75),
  orders by score descending and then id, and returns at most `limit` hits. A
  non-positive limit returns every match.
- `Count` reads the persisted document count.

## Tokenizers

| Tokenizer | Behaviour |
|---|---|
| `search.Words()` (default) | Maximal runs of Unicode letters and digits, lowercased. |
| `search.WordsWithCJK()` | `Words` plus overlapping trigrams for runs of Han, Hiragana, Katakana and Hangul; a run shorter than three characters contributes the run itself. |

The tokenizer, the analyzer chain and the BM25 parameters are recorded in the
index metadata and checked on reopen: opening an index with a different
tokenizer or analyzer, or with a non-zero `K1`/`B` that differs, returns
`search.ErrInvalidConfig`. A custom `Tokenizer` (or a custom filter) has no
persisted identity; the caller is responsible for using the same one.

## Analyzers

An `Analyzer` is a tokenizer plus an ordered chain of `TokenFilter`s. The chain
runs on the indexed text and on the query, so both sides agree on the terms.

```go
idx, err := store.Search().Open("articles", search.Config{
    Analyzer:  search.NewAnalyzer(search.Words(), search.Stopwords("en"), search.Stemmer("en")),
    StoreText: true, // keep the text so the index can be rebuilt after a change
})
```

| Filter | Behaviour | Reconstructible |
|---|---|---|
| `search.Stopwords(lang)` | Drops common English stopwords (`Stopwords("")` is `"en"`). | Yes |
| `search.Stemmer(lang)` | Small English suffix stemmer: plurals, `-ed`, `-ing`, `-ies` and a few irregular verbs; not a full Porter implementation. | Yes |
| `search.Synonyms(map)` | Keeps each token and appends its configured expansions. | No (`"custom"`) |

- `Analyzer.Name()` is the canonical name used in the metadata, e.g.
  `words+stopwords:en+stemmer:en`. A chain with a custom tokenizer or a
  `Synonyms` filter is `"custom"` and cannot be rebuilt from its name.
- Opening an existing index with a different analyzer returns
  `search.ErrInvalidConfig` instead of scoring old terms with the wrong chain.
  Pass `Config.AllowAnalyzerChange` to open it anyway and run
  `Index.Reindex`, which re-analyzes every document and rewrites the posting
  lists in one write transaction. Results are wrong between those two steps.
- `Reindex` needs the document text. Set `Config.StoreText` when the index is
  created: the text is then stored with the document (sealed like any other
  value when value encryption is enabled) and exported. An index without it
  returns `search.ErrTextUnavailable` from `Reindex` and writes nothing; an index
  created with it keeps retaining text.
- A non-default analyzer or retained text writes format 3, so an older build
  refuses the index instead of returning wrong results. A default (zero)
  `Config` still writes format 1 and byte-identical metadata.

## Structured queries

`Search` takes one string and treats its terms as OR. `SearchQuery` takes a
structured query when the caller needs more control:

```go
hits, err := idx.SearchQuery(ctx, search.Query{
    Text:     "apple pie",              // analysed like an indexed document
    Terms:    []string{"cider"},        // used as written
    Phrases:  [][]string{{"apple", "pie"}}, // adjacent and in order
    Prefixes: []string{"crum"},         // a document must hold a term starting with it
    Fuzzy:    []search.Fuzzy{{Term: "juice", MaxDistance: 2}},
    Boost:    map[string]float64{"pie": 3},
    Require:  true,                     // AND instead of the default OR
    Snippets: &search.SnippetOptions{Limit: 2, Width: 48},
}, 10)
```

- `Require` turns the query into an AND: a document must satisfy every term,
  every prefix, every phrase *and* every fuzzy constraint. Without it, any match
  is a hit. A constraint counts once per document however many terms it expanded
  to, and a required constraint that expands to nothing matches nothing.
- A prefix expands to the terms the index actually holds, so the scan is bounded
  by the vocabulary. On an index with `EncryptTokens` the term keys are
  unreadable, so a prefix query returns `ErrPrefixUnavailable` instead of
  matching nothing.
- A phrase matches only where its terms occupy consecutive token positions in
  order, which needs the positions an index stores with `Config.Positions`. An
  index without them returns `ErrPositionsUnavailable`: returning every document
  that merely holds the phrase's terms would be wrong. Enabling `Positions` on an
  existing index covers the documents written afterwards; run `Reindex` to
  backfill the rest (it needs `StoreText`).
- `Fuzzy` matches every indexed term within `MaxDistance` single-character edits
  (1 when zero, at most 3). It scans the vocabulary like a prefix does, so an
  index with `EncryptTokens` returns `ErrFuzzyUnavailable`.
- `Snippets` fills `Hit.Snippets` with excerpts of the stored text around the
  matched terms. Every `Snippet` is a byte range of the text that was indexed
  (`text[snippet.Start:snippet.End] == snippet.Text`), so a caller can highlight
  the original document rather than a re-rendered copy. It needs
  `Config.StoreText` (`ErrTextUnavailable` otherwise) and an analyzer whose
  tokenizer reports byte offsets (`ErrSnippetsUnavailable` otherwise); the
  built-in tokenizers do.
- An empty query, an empty term, prefix or phrase, a negative boost or a fuzzy
  distance above 3 returns `ErrQuerySyntax`; the query is never silently
  broadened or narrowed.
- Expiry and ownership scope apply exactly as they do for `Search`.

## Paging a structured query

`SearchQueryPage` returns one page and a cursor:

```go
hits, cursor, err := idx.SearchQueryPage(ctx, q, 10, nil)
for cursor != nil {
    hits, cursor, err = idx.SearchQueryPage(ctx, q, 10, cursor)
}
```

The cursor carries the last `(score, id)` pair and a fingerprint of the query, so
a page neither duplicates nor skips a document when writes land between calls,
and a cursor from a different query is refused with `ErrCursorMismatch` instead
of resuming at an unrelated position. Like `SearchPage`, it materializes the
full hit list before slicing it; the cursor contract is what stays stable.

## Export, restore and rotation

- `Index.Meta`, `Index.Docs` and `Index.Terms` read the persisted index as data:
  the corpus statistics, one record per document (id, length, term frequencies)
  and one posting list per term. The document text is only present when the
  index was created with `Config.StoreText`; otherwise it is not stored and not
  recoverable.
- `Store.RestoreIndex` creates or replaces an index from those three pieces in
  one write transaction, under the destination store's own encryption. Built-in
  analyzers and tokenizers round-trip by name; an index created with a custom
  analyzer or tokenizer needs the caller to supply it
  (`ImportOptions.SearchTokenizer` in the root package) and fails with
  `ErrInvalidConfig` otherwise. Retained text and the analyzer name round-trip,
  so a restored index stays reindexable.
- `Store.Drop` removes an index and all its data; a missing index is a no-op.
- `Store.RotateAll` re-encrypts the metadata, every document, every posting list
  and any SIV-encrypted term key under a new 32-byte key, then adopts it.
  `Store.VerifyAll` re-reads them and reports `crypto.ErrAuthFailed` on any value
  that does not authenticate. `Store.ReEncryptIndex` rotates one index and keeps
  the previous key as a fallback, but it is rejected when `EncryptTokens` is
  enabled: the deterministic term keys are derived from one master key, so the
  indexes that were not rewritten could no longer be found.
- `Config.Trace` receives one event per committed index write (`create_index`,
  `upsert`, `delete`, `drop_index`) under the `search` store identifier.
- Opening an index without supplying a tokenizer adopts the persisted built-in
  tokenizer, so export and verification do not need to know how the index was
  created.

## Ownership scope

`Config.Scope` opts an index into store-enforced ownership:

```go
idx, err := store.Search().Open("docs", search.Config{Scope: true})

alice := scope.With(ctx, scope.Scope{Tenant: "acme", Subject: "alice"})
err = idx.Upsert(alice, "doc-1", "quarterly plan")

hits, err := idx.Search(bob, "plan", 10) // only bob's own and shared documents
```

- `Upsert` stamps the tenant, subject and visibility on the document record and
  `Search`, `SearchPage` and `SearchExplain` return only the documents the
  reading scope may see; `Delete` skips a document the caller cannot read.
- Visibility comes from the scope: private (the writing subject), shared (any
  subject of the tenant) and tenant (any reader of the tenant).
- A scoped index used without a context scope fails closed with `ErrNoScope`.
  So does opening it without `Config.Scope`, or opening an unscoped index with
  it (`ErrInvalidConfig`): the documents of one mode carry no scope for the
  other to filter on.
- A scoped index is format 4 (`FormatVersionScope`), so an older build refuses
  it. `IndexMeta`/`DocEntry` carry the ownership and the mode, so an export or a
  `RestoreIndex` round trip keeps the index scoped.

## Expiry

`Index.UpsertWithExpiry` and `Index.SetExpiry` attach a TTL to a document.
`Search` excludes expired documents, `Expiry` reads the stored time, and
`SweepExpired` deletes them. Documents and their expiry are exported and
restored through `Docs`/`RestoreIndex`, because `DocEntry` carries
`ExpiresAt`.

The first expiry write upgrades the index to format 2 and creates the
`__expiry__` indexes. Version 1 indexes still open; an older build refuses
version 2, so it cannot serve expired documents with no filter. `Count` and
`Meta` keep counting expired documents until a sweep, because only the sweep
decodes every document.

```go
err := idx.UpsertWithExpiry(ctx, "doc", text, time.Now().Add(24*time.Hour))
removed, err := idx.SweepExpired(ctx, time.Now())
```

## Pagination

`SearchPage` returns a page of hits plus a cursor that encodes the last
(score, id) pair and a fingerprint of the query. A cursor from another query is
refused with `ErrCursorMismatch`, and writes between pages do not duplicate or
skip a hit. The implementation materializes the full hit list before slicing,
so for very large indexes prefer `Search` and pagination in the caller.

```go
page, cursor, err := idx.SearchPage(ctx, "quiet evenings", 20, nil)
page, cursor, err = idx.SearchPage(ctx, "quiet evenings", 20, cursor)
```

## Explain

`Index.SearchExplain` returns the same hits as `Search` with the BM25 terms
that produced each score. Each `TermContribution` carries the term, IDF, term
frequency and its contribution; the contributions sum to `Hit.Score`, so a
caller can present or log a breakdown without a second scoring implementation.

```go
hits, err := idx.SearchExplain(ctx, "quiet evenings", 10)
for _, hit := range hits {
	for _, term := range hit.Terms {
		log.Printf("%s: %s contributes %.4f", hit.ID, term.Term, term.Contribution)
	}
}
```

## Compression

`Config.Compress` Zstd-compresses documents, posting lists and index metadata
before sealing; `CompressLevel` and `MinCompress` tune it. Term keys (plaintext
or deterministic SIV) are never compressed. Reads auto-detect the envelope, so a
compressed index stays readable with `Compress` disabled, and import/rotation
preserve the setting.

## Errors and format

- The format version is `search.FormatVersion` (1). Expiry metadata upgrades an
  index to `search.FormatVersionExpiry` (2), a non-default analyzer or retained
  text to `search.FormatVersionAnalyzer` (3), ownership scope to
  `search.FormatVersionScope` (4) and term positions to
  `search.FormatVersionPositions` (5). Each marker only ever raises the revision,
  so a feature can never lower the one another feature wrote. Older indexes keep
  opening; an index written by another, newer version fails with
  `search.ErrIncompatibleVersion` instead of being reinterpreted.
- Values are sealed when `Config.EncryptValues` is set; the root store enables
  it with the `EncryptRecordValues` flag. `Config.EncryptTokens` additionally
  encrypts term keys deterministically, hiding the vocabulary while still
  leaking term equality and result sizes. It is off by default.
- The encryption mode is a plaintext record, so opening an index with the wrong
  mode fails with `search.ErrWrongMode` instead of returning decoding errors.

## Layout

```text
fts/                          root configured by the root package
  <index>/
    __version__               8-byte format revision
    __mode__                  plaintext encryption-mode bits
    __meta__                  document count, total length, K1/B, tokenizer,
                              analyzer name, text retention (format 3) and
                              position storage (format 5)
    docs/<id>                 length and term frequencies (plus term positions
                              with Config.Positions, plus the text with
                              Config.StoreText)
    terms/<term>              posting list (term keys may be encrypted)
```

`Store.Indexes` lists the index names. `Store.Close` marks a standalone store
closed and never closes the shared bbolt handle.
