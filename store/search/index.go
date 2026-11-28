package search

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"github.com/malivvan/tempest/internal"
	"math"
	"sort"

	bolt "go.etcd.io/bbolt"
)

// Reserved record and bucket names inside one index bucket.
const (
	metaKey     = "__meta__"
	versionKey  = "__version__"
	modeKey     = "__mode__"
	docsBucket  = "docs"
	termsBucket = "terms"

	// Mode bits stored in modeKey. They are plaintext so an open with the wrong
	// encryption configuration fails closed before any value is decoded.
	modeValues byte = 1 << 0
	modeTokens byte = 1 << 1
)

// indexMeta is the persisted index metadata.
type indexMeta struct {
	DocCount  int64   `json:"docs"`
	TotalLen  int64   `json:"total_len"`
	K1        float64 `json:"k1"`
	B         float64 `json:"b"`
	Tokenizer string  `json:"tokenizer"`
	Analyzer  string  `json:"analyzer,omitempty"`
	StoreText bool    `json:"store_text,omitempty"`
	Positions bool    `json:"positions,omitempty"`
	Scope     bool    `json:"scope,omitempty"`
}

// docRecord is one indexed document. The scope fields are present only when the
// index is scoped.
type docRecord struct {
	Length int            `json:"len"`
	TF     map[string]int `json:"tf"`
	// Pos holds the token ordinals of every occurrence of a term. It is present
	// only when the index stores positions (format 5), which is what phrase
	// queries read.
	Pos       map[string][]int `json:"pos,omitempty"`
	Text      string           `json:"text,omitempty"`
	Tenant    string           `json:"tenant,omitempty"`
	Subject   string           `json:"subject,omitempty"`
	Visible   string           `json:"visible,omitempty"`
	ExpiresAt int64            `json:"expires_at,omitempty"`
}

// termRecord is one posting list.
type termRecord struct {
	Docs []string `json:"docs"`
}

// Index is one named full-text index.
type Index struct {
	store     *Store
	name      string
	tokenizer Tokenizer
	analyzer  Analyzer
	storeText bool
	positions bool
	scope     bool
	k1        float64
	b         float64
}

// Open opens or creates the named index. Settings not supplied (a nil
// Tokenizer, zero K1/B) take the defaults for a new index and the persisted
// values for an existing one. A non-zero setting that differs from what the
// index was created with returns ErrInvalidConfig: the tokenizer and BM25
// parameters are part of the on-disk format.
func (s *Store) Open(name string, cfg Config) (*Index, error) {
	if s == nil {
		return nil, ErrNilParam
	}
	if name == "" {
		return nil, fmt.Errorf("%w: empty", ErrInvalidName)
	}
	if err := validateName(name); err != nil {
		return nil, err
	}
	if err := validateBM25(cfg.K1, cfg.B); err != nil {
		return nil, err
	}

	idx := &Index{
		store:     s,
		name:      name,
		analyzer:  cfg.Analyzer,
		storeText: cfg.StoreText,
		positions: cfg.Positions,
		scope:     cfg.Scope,
		k1:        cfg.K1,
		b:         cfg.B,
	}
	if idx.analyzer.Tokenizer == nil {
		idx.analyzer = NewAnalyzer(resolveTokenizer(cfg.Tokenizer), idx.analyzer.Filters...)
	}
	idx.tokenizer = idx.analyzer.Tokenizer
	if idx.k1 == 0 {
		idx.k1 = DefaultK1
	}
	if idx.b == 0 {
		idx.b = DefaultB
	}

	readOnly := s.readOnly || (s.tx != nil && !s.tx.Writable())
	run := s.update
	if readOnly {
		run = s.view
	}
	created := false
	err := run(func(tx *bolt.Tx) error {
		var b *bolt.Bucket
		var err error
		if readOnly {
			b, err = s.indexBucket(tx, name)
		} else {
			b, err = s.createIndexBucket(tx, name)
		}
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("%w: %q", ErrIndexNotFound, name)
		}
		if !readOnly {
			if _, err := b.CreateBucketIfNotExists([]byte(docsBucket)); err != nil {
				return err
			}
			if _, err := b.CreateBucketIfNotExists([]byte(termsBucket)); err != nil {
				return err
			}
		} else if b.Bucket([]byte(docsBucket)) == nil || b.Bucket([]byte(termsBucket)) == nil {
			return fmt.Errorf("%w: %q", ErrIndexNotFound, name)
		}
		if err := s.checkVersion(b, readOnly); err != nil {
			return err
		}
		if err := s.checkMode(b, readOnly); err != nil {
			return err
		}
		meta, found, err := s.loadMeta(b)
		if err != nil {
			return err
		}
		if !found {
			if readOnly {
				return fmt.Errorf("%w: %q", ErrIndexNotFound, name)
			}
			meta = indexMeta{
				K1:        idx.k1,
				B:         idx.b,
				Tokenizer: tokenizerName(idx.analyzer.Tokenizer),
				StoreText: idx.storeText,
				Positions: idx.positions,
				Scope:     idx.scope,
			}
			if name := idx.analyzer.Name(); name != analyzerDefault {
				meta.Analyzer = name
			}
			created = true
			if err := s.saveMeta(b, meta); err != nil {
				return err
			}
			return idx.upgradeFormatVersion(b, meta)
		}
		persisted := meta.Analyzer
		if persisted == "" {
			persisted = meta.Tokenizer
		}
		requested := cfg.Analyzer.Tokenizer != nil || len(cfg.Analyzer.Filters) > 0 || cfg.Tokenizer != nil
		if requested {
			if persisted != "" && persisted != analyzerCustom && idx.analyzer.Name() != persisted && !cfg.AllowAnalyzerChange {
				return fmt.Errorf("%w: index %q uses analyzer %q, not %q", ErrInvalidConfig, name, persisted, idx.analyzer.Name())
			}
		} else {
			// A caller that did not ask for an analyzer gets the persisted
			// built-in one, so opening an index for export or verification does
			// not need to know how it was created.
			if analyzer, ok := analyzerByName(persisted); ok {
				idx.analyzer = analyzer
				idx.tokenizer = analyzer.Tokenizer
			}
		}
		if meta.Scope != idx.scope {
			// Documents written under the other mode carry no scope (or carry
			// one the caller is not filtering with), so serving them would leak
			// or hide rows. The caller must export and re-import instead.
			return fmt.Errorf("%w: index %q was created with Scope=%t", ErrInvalidConfig, name, meta.Scope)
		}
		// An index that retained document text keeps doing so: dropping it
		// would make an already stored document unreindexable. Positions work
		// the same way: a document written without them can never answer a
		// phrase query, so a caller asking for them cannot silently drop the
		// ones already stored.
		idx.storeText = idx.storeText || meta.StoreText
		idx.positions = idx.positions || meta.Positions
		if err := idx.adoptMeta(meta, cfg.AllowAnalyzerChange); err != nil {
			return err
		}
		return idx.upgradeFormatVersion(b, meta)
	})
	if err != nil {
		return nil, err
	}
	if created {
		if err := s.traceEntry("create_index", name, nil); err != nil {
			return nil, err
		}
	}
	return idx, nil
}

// adoptMeta validates persisted settings against the requested ones.
func (idx *Index) adoptMeta(meta indexMeta, allowAnalyzerChange bool) error {
	if meta.K1 > 0 {
		idx.k1 = meta.K1
	}
	if meta.B > 0 {
		idx.b = meta.B
	}
	if meta.Tokenizer != "" && meta.Tokenizer != analyzerCustom {
		if got := tokenizerName(idx.tokenizer); got != analyzerCustom && got != meta.Tokenizer {
			return fmt.Errorf("%w: index %q uses tokenizer %q, not %q",
				ErrInvalidConfig, idx.name, meta.Tokenizer, got)
		}
	}
	if !allowAnalyzerChange && meta.Analyzer != "" && meta.Analyzer != analyzerCustom {
		if got := idx.analyzer.Name(); got != analyzerCustom && got != meta.Analyzer {
			return fmt.Errorf("%w: index %q uses analyzer %q, not %q",
				ErrInvalidConfig, idx.name, meta.Analyzer, got)
		}
	}
	return nil
}

// upgradeFormatVersion writes the format revision the index's persisted
// features require. Each feature is refused by an older build that does not
// implement it, so a feature added after open must raise the revision in the
// same transaction as the data that uses it:
//
//	5  positions (phrase queries)
//	4  ownership scope
//	3  non-default analyzer or retained document text
//
// Compression is self-describing and needs no revision.
func (idx *Index) upgradeFormatVersion(b *bolt.Bucket, meta indexMeta) error {
	version := uint64(0)
	switch {
	case meta.Positions:
		version = FormatVersionPositions
	case meta.Scope:
		version = FormatVersionScope
	case meta.Analyzer != "" || meta.StoreText:
		version = FormatVersionAnalyzer
	default:
		return nil
	}
	if idx.store.readOnly || (idx.store.tx != nil && !idx.store.tx.Writable()) {
		return nil
	}
	return idx.store.raiseVersion(b, version)
}

// validateBM25 checks the BM25 parameter range.
func validateBM25(k1, b float64) error {
	if k1 < 0 {
		return fmt.Errorf("%w: K1 must not be negative", ErrInvalidConfig)
	}
	if b < 0 || b > 1 {
		return fmt.Errorf("%w: B must be between 0 and 1", ErrInvalidConfig)
	}
	return nil
}

// checkVersion validates the persisted format version, writing version 1 for a
// new index.
func (s *Store) checkVersion(b *bolt.Bucket, readOnly bool) error {
	raw := b.Get([]byte(versionKey))
	if raw == nil {
		if readOnly {
			return fmt.Errorf("%w: missing version record", ErrIncompatibleVersion)
		}
		var buf [8]byte
		for i := range buf {
			buf[i] = byte(FormatVersion >> (8 * i))
		}
		return b.Put([]byte(versionKey), buf[:])
	}
	if len(raw) != 8 {
		return fmt.Errorf("%w: malformed version record", ErrIncompatibleVersion)
	}
	var v uint64
	for i := len(raw) - 1; i >= 0; i-- {
		v = v<<8 | uint64(raw[i])
	}
	if v != FormatVersion && v != FormatVersionExpiry && v != FormatVersionAnalyzer &&
		v != FormatVersionScope && v != FormatVersionPositions {
		return fmt.Errorf("%w: index format %d, this build supports %d", ErrIncompatibleVersion, v, FormatVersionPositions)
	}
	return nil
}

// version returns the persisted format revision, or 0 when the record is
// absent or malformed.
func (s *Store) version(b *bolt.Bucket) uint64 {
	raw := b.Get([]byte(versionKey))
	if len(raw) != 8 {
		return 0
	}
	var v uint64
	for i := len(raw) - 1; i >= 0; i-- {
		v = v<<8 | uint64(raw[i])
	}
	return v
}

// raiseVersion writes version when it is newer than the persisted one. A
// feature must never lower the revision another feature already raised, so
// every feature marker goes through here rather than writing its own number.
func (s *Store) raiseVersion(b *bolt.Bucket, version uint64) error {
	if s.version(b) >= version {
		return nil
	}
	return s.setVersion(b, version)
}

// setVersion writes the on-disk format revision.
func (s *Store) setVersion(b *bolt.Bucket, version uint64) error {
	var buf [8]byte
	for i := range buf {
		buf[i] = byte(version >> (8 * i))
	}
	return b.Put([]byte(versionKey), buf[:])
}

// checkMode validates the plaintext encryption-mode record.
func (s *Store) checkMode(b *bolt.Bucket, readOnly bool) error {
	want := byte(0)
	if enc := s.encState(); enc != nil {
		if enc.encValues {
			want |= modeValues
		}
		if enc.encTokens {
			want |= modeTokens
		}
	}
	raw := b.Get([]byte(modeKey))
	if raw == nil {
		if readOnly {
			return ErrWrongMode
		}
		return b.Put([]byte(modeKey), []byte{want})
	}
	if len(raw) != 1 {
		return fmt.Errorf("%w: malformed mode record (%d bytes)", ErrWrongMode, len(raw))
	}
	if raw[0] != want {
		return fmt.Errorf("%w: stored mode %#x, configured %#x", ErrWrongMode, raw[0], want)
	}
	return nil
}

// loadMeta reads the index metadata. found is false when the record is absent.
func (s *Store) loadMeta(b *bolt.Bucket) (indexMeta, bool, error) {
	var meta indexMeta
	raw := b.Get([]byte(metaKey))
	if raw == nil {
		return meta, false, nil
	}
	plain, err := s.openValue(raw)
	if err != nil {
		return meta, false, err
	}
	if err := json.Unmarshal(plain, &meta); err != nil {
		return meta, false, fmt.Errorf("search: decode metadata: %w", err)
	}
	return meta, true, nil
}

// saveMeta writes the index metadata.
func (s *Store) saveMeta(b *bolt.Bucket, meta indexMeta) error {
	raw, err := json.Marshal(meta)
	if err != nil {
		return fmt.Errorf("search: encode metadata: %w", err)
	}
	sealed, err := s.seal(raw)
	if err != nil {
		return err
	}
	return b.Put([]byte(metaKey), sealed)
}

// bucket returns the index bucket and its sub-buckets.
func (idx *Index) bucket(tx *bolt.Tx) (*bolt.Bucket, *bolt.Bucket, *bolt.Bucket, error) {
	b, err := idx.store.indexBucket(tx, idx.name)
	if err != nil {
		return nil, nil, nil, err
	}
	if b == nil {
		return nil, nil, nil, fmt.Errorf("%w: %q", ErrIndexNotFound, idx.name)
	}
	docs := b.Bucket([]byte(docsBucket))
	terms := b.Bucket([]byte(termsBucket))
	if docs == nil || terms == nil {
		return nil, nil, nil, fmt.Errorf("%w: %q", ErrIndexNotFound, idx.name)
	}
	return b, docs, terms, nil
}

// loadDoc reads a document record. found is false when the id is absent.
func (idx *Index) loadDoc(docs *bolt.Bucket, id string) (docRecord, bool, error) {
	var doc docRecord
	raw := docs.Get([]byte(id))
	if raw == nil {
		return doc, false, nil
	}
	plain, err := idx.store.openValue(raw)
	if err != nil {
		return doc, false, err
	}
	if err := json.Unmarshal(plain, &doc); err != nil {
		return doc, false, fmt.Errorf("search: decode document %q: %w", id, err)
	}
	if doc.TF == nil {
		doc.TF = map[string]int{}
	}
	return doc, true, nil
}

// saveDoc writes a document record.
func (idx *Index) saveDoc(docs *bolt.Bucket, id string, doc docRecord) error {
	raw, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("search: encode document %q: %w", id, err)
	}
	sealed, err := idx.store.seal(raw)
	if err != nil {
		return err
	}
	return docs.Put([]byte(id), sealed)
}

// loadTerm reads a posting list. found is false when the term is absent.
func (idx *Index) loadTerm(terms *bolt.Bucket, term string) (termRecord, bool, error) {
	var rec termRecord
	key, err := idx.store.termKey(term)
	if err != nil {
		return rec, false, err
	}
	raw := terms.Get(key)
	if raw == nil {
		return rec, false, nil
	}
	plain, err := idx.store.openValue(raw)
	if err != nil {
		return rec, false, err
	}
	if err := json.Unmarshal(plain, &rec); err != nil {
		return rec, false, fmt.Errorf("search: decode posting list: %w", err)
	}
	return rec, true, nil
}

// saveTerm writes a posting list, deleting the record when it becomes empty.
func (idx *Index) saveTerm(terms *bolt.Bucket, term string, rec termRecord) error {
	key, err := idx.store.termKey(term)
	if err != nil {
		return err
	}
	if len(rec.Docs) == 0 {
		return terms.Delete(key)
	}
	sort.Strings(rec.Docs)
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("search: encode posting list: %w", err)
	}
	sealed, err := idx.store.seal(raw)
	if err != nil {
		return err
	}
	return terms.Put(key, sealed)
}

// addPosting inserts id into the term's posting list.
func (idx *Index) addPosting(terms *bolt.Bucket, term, id string) error {
	rec, found, err := idx.loadTerm(terms, term)
	if err != nil {
		return err
	}
	if !found {
		rec = termRecord{}
	}
	if !containsID(rec.Docs, id) {
		rec.Docs = append(rec.Docs, id)
	}
	return idx.saveTerm(terms, term, rec)
}

// removePosting deletes id from the term's posting list.
func (idx *Index) removePosting(terms *bolt.Bucket, term, id string) error {
	rec, found, err := idx.loadTerm(terms, term)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	out := rec.Docs[:0]
	for _, d := range rec.Docs {
		if d != id {
			out = append(out, d)
		}
	}
	rec.Docs = out
	return idx.saveTerm(terms, term, rec)
}

func containsID(ids []string, id string) bool {
	for _, v := range ids {
		if v == id {
			return true
		}
	}
	return false
}

// tokenPositions records the ordinal of every occurrence of a term. It returns
// nil when the index does not store positions, which keeps the document record
// byte-identical for every index that does not ask for them.
func tokenPositions(tokens []string, enabled bool) map[string][]int {
	if !enabled || len(tokens) == 0 {
		return nil
	}
	positions := make(map[string][]int, len(tokens))
	for i, term := range tokens {
		positions[term] = append(positions[term], i)
	}
	return positions
}

// Upsert indexes text under id, replacing any previous version of the document.
// An empty text indexes an empty document: it counts toward the corpus but
// matches no query.
func (idx *Index) Upsert(ctx context.Context, id, text string) error {
	if ctx == nil {
		return ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("%w: document id is required", ErrNilParam)
	}

	var owned internal.Values
	if idx.scope {
		sc, err := internal.Require(ctx)
		if err != nil {
			return err
		}
		owned = sc.Values()
	}

	tokens := idx.analyzer.Analyze(text)
	tf := make(map[string]int, len(tokens))
	for _, term := range tokens {
		tf[term]++
	}
	positions := tokenPositions(tokens, idx.positions)

	if err := idx.store.update(func(tx *bolt.Tx) error {
		b, docs, terms, err := idx.bucket(tx)
		if err != nil {
			return err
		}
		meta, found, err := idx.store.loadMeta(b)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %q", ErrIndexNotFound, idx.name)
		}

		old, exists, err := idx.loadDoc(docs, id)
		if err != nil {
			return err
		}
		if exists {
			for term := range old.TF {
				if err := idx.removePosting(terms, term, id); err != nil {
					return err
				}
			}
			meta.DocCount--
			meta.TotalLen -= int64(old.Length)
		}

		for term := range tf {
			if err := idx.addPosting(terms, term, id); err != nil {
				return err
			}
		}
		if err := idx.clearExpiry(tx, b, id); err != nil {
			return err
		}
		rec := docRecord{Length: len(tokens), TF: tf, Pos: positions}
		if idx.storeText {
			rec.Text = text
		}
		if idx.positions && !meta.Positions {
			// Storing positions is a format feature: raise the revision in the
			// same transaction as the document that uses it.
			meta.Positions = true
		}
		if idx.scope {
			rec.Tenant, rec.Subject, rec.Visible = owned.Tenant, owned.Subject, owned.Visible
		}
		if err := idx.saveDoc(docs, id, rec); err != nil {
			return err
		}
		meta.DocCount++
		meta.TotalLen += int64(len(tokens))
		if err := idx.store.saveMeta(b, meta); err != nil {
			return err
		}
		return idx.upgradeFormatVersion(b, meta)
	}); err != nil {
		return err
	}
	return idx.store.traceEntry("upsert", idx.name+":"+id, digestEvent(id, text))
}

// Reindex rebuilds every document record and posting list from the text the
// index retained, using the index's current analyzer. It is the migration path
// after an analyzer change: open the index with Config.AllowAnalyzerChange, run
// Reindex, and search again. The whole rebuild runs in one write transaction, so
// a failure leaves the previous index intact.
//
// Reindex needs the document text. An index opened without Config.StoreText
// never kept it, so Reindex returns ErrTextUnavailable and writes nothing;
// export the postings and re-upsert the documents with StoreText instead.
func (idx *Index) Reindex(ctx context.Context) (int, error) {
	if ctx == nil {
		return 0, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	type pending struct {
		id        string
		text      string
		tenant    string
		subject   string
		visible   string
		expiresAt int64
		old       map[string]int
	}
	reindexed := 0
	if err := idx.store.update(func(tx *bolt.Tx) error {
		reindexed = 0
		b, docs, terms, err := idx.bucket(tx)
		if err != nil {
			return err
		}
		meta, found, err := idx.store.loadMeta(b)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %q", ErrIndexNotFound, idx.name)
		}
		if !meta.StoreText && !idx.storeText {
			return fmt.Errorf("%w: index %q", ErrTextUnavailable, idx.name)
		}

		// Collect first: rewriting values while iterating a bucket would move
		// the cursor.
		var work []pending
		if err := docs.ForEach(func(k, _ []byte) error {
			doc, exists, err := idx.loadDoc(docs, string(k))
			if err != nil || !exists {
				return err
			}
			if doc.Text == "" && doc.Length > 0 {
				return fmt.Errorf("%w: document %q predates text retention", ErrTextUnavailable, string(k))
			}
			work = append(work, pending{
				id:        string(k),
				text:      doc.Text,
				tenant:    doc.Tenant,
				subject:   doc.Subject,
				visible:   doc.Visible,
				expiresAt: doc.ExpiresAt,
				old:       doc.TF,
			})
			return nil
		}); err != nil {
			return err
		}

		total := int64(0)
		for i, doc := range work {
			if i%256 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			for term := range doc.old {
				if err := idx.removePosting(terms, term, doc.id); err != nil {
					return err
				}
			}
			tokens := idx.analyzer.Analyze(doc.text)
			tf := make(map[string]int, len(tokens))
			for _, term := range tokens {
				tf[term]++
			}
			for term := range tf {
				if err := idx.addPosting(terms, term, doc.id); err != nil {
					return err
				}
			}
			if err := idx.saveDoc(docs, doc.id, docRecord{
				Length:    len(tokens),
				TF:        tf,
				Pos:       tokenPositions(tokens, idx.positions),
				Text:      doc.text,
				Tenant:    doc.tenant,
				Subject:   doc.subject,
				Visible:   doc.visible,
				ExpiresAt: doc.expiresAt,
			}); err != nil {
				return err
			}
			total += int64(len(tokens))
		}

		meta.TotalLen = total
		meta.Tokenizer = tokenizerName(idx.analyzer.Tokenizer)
		meta.Analyzer = idx.analyzer.Name()
		if meta.Analyzer == analyzerDefault {
			meta.Analyzer = ""
		}
		meta.StoreText = true
		meta.Positions = meta.Positions || idx.positions
		idx.storeText = true
		idx.positions = meta.Positions
		if err := idx.store.saveMeta(b, meta); err != nil {
			return err
		}
		if err := idx.upgradeFormatVersion(b, meta); err != nil {
			return err
		}
		reindexed = len(work)
		return nil
	}); err != nil {
		return 0, err
	}
	if err := idx.store.traceEntry("reindex", idx.name, nil); err != nil {
		return reindexed, err
	}
	return reindexed, nil
}

// Delete removes documents from the index. Unknown ids are ignored.
func (idx *Index) Delete(ctx context.Context, ids ...string) error {
	if ctx == nil {
		return ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ids) == 0 {
		return nil
	}

	var reader internal.Scope
	if idx.scope {
		sc, err := internal.Require(ctx)
		if err != nil {
			return err
		}
		reader = sc
	}

	if err := idx.store.update(func(tx *bolt.Tx) error {
		b, docs, terms, err := idx.bucket(tx)
		if err != nil {
			return err
		}
		meta, found, err := idx.store.loadMeta(b)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %q", ErrIndexNotFound, idx.name)
		}
		changed := false
		for i, id := range ids {
			if i%256 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			doc, exists, err := idx.loadDoc(docs, id)
			if err != nil {
				return err
			}
			if !exists {
				continue
			}
			if idx.scope {
				if !docScope(doc).Readable(reader) {
					continue
				}
			}
			for term := range doc.TF {
				if err := idx.removePosting(terms, term, id); err != nil {
					return err
				}
			}
			if err := docs.Delete([]byte(id)); err != nil {
				return err
			}
			if err := idx.clearExpiry(tx, b, id); err != nil {
				return err
			}
			meta.DocCount--
			meta.TotalLen -= int64(doc.Length)
			changed = true
		}
		if !changed {
			return nil
		}
		return idx.store.saveMeta(b, meta)
	}); err != nil {
		return err
	}
	return idx.store.traceEntry("delete", idx.name, nil)
}

// Hit is one search result.
type Hit struct {
	// ID is the indexed document id.
	ID string
	// Score is the BM25 score; larger is more relevant.
	Score float64
	// Snippets holds excerpts of the stored document text around the query's
	// terms. It is filled only for SearchQuery with Query.Snippets set; Search
	// leaves it empty.
	Snippets []Snippet
}

// Search returns at most limit documents matching query, best first. A
// non-positive limit returns every match. Ties are ordered by id.
func (idx *Index) Search(ctx context.Context, query string, limit int) ([]Hit, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	terms := uniqueTerms(idx.analyzer.Analyze(query))
	if len(terms) == 0 {
		return nil, nil
	}

	var hits []Hit
	err := idx.store.view(func(tx *bolt.Tx) error {
		b, docs, termsBucket, err := idx.bucket(tx)
		if err != nil {
			return err
		}
		meta, found, err := idx.store.loadMeta(b)
		if err != nil {
			return err
		}
		if !found || meta.DocCount == 0 {
			return nil
		}

		n := float64(meta.DocCount)
		avgdl := float64(meta.TotalLen) / n
		nowNanos := idx.store.now().UnixNano()
		if avgdl <= 0 {
			avgdl = 1
		}

		var reader internal.Scope
		if idx.scope {
			sc, err := internal.Require(ctx)
			if err != nil {
				return err
			}
			reader = sc
		}

		scores := make(map[string]float64)
		cache := make(map[string]docRecord)
		for i, term := range terms {
			if i%64 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			posting, found, err := idx.loadTerm(termsBucket, term)
			if err != nil {
				return err
			}
			if !found || len(posting.Docs) == 0 {
				continue
			}
			df := float64(len(posting.Docs))
			idf := math.Log(1 + (n-df+0.5)/(df+0.5))
			for _, id := range posting.Docs {
				doc, ok := cache[id]
				if !ok {
					loaded, exists, err := idx.loadDoc(docs, id)
					if err != nil {
						return err
					}
					if !exists {
						continue
					}
					doc = loaded
					cache[id] = doc
				}
				if doc.ExpiresAt > 0 && doc.ExpiresAt <= nowNanos {
					continue
				}
				if idx.scope && !docScope(doc).Readable(reader) {
					continue
				}
				tf := float64(doc.TF[term])
				if tf == 0 {
					continue
				}
				denom := tf + idx.k1*(1-idx.b+idx.b*float64(doc.Length)/avgdl)
				if denom <= 0 {
					continue
				}
				scores[id] += idf * (tf * (idx.k1 + 1)) / denom
			}
		}

		hits = make([]Hit, 0, len(scores))
		for id, score := range scores {
			hits = append(hits, Hit{ID: id, Score: score})
		}
		sort.Slice(hits, func(i, j int) bool {
			if hits[i].Score != hits[j].Score {
				return hits[i].Score > hits[j].Score
			}
			return hits[i].ID < hits[j].ID
		})
		if limit > 0 && len(hits) > limit {
			hits = hits[:limit]
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return hits, nil
}

// uniqueTerms returns the distinct terms in order of first appearance.
func uniqueTerms(terms []string) []string {
	seen := make(map[string]struct{}, len(terms))
	out := make([]string, 0, len(terms))
	for _, term := range terms {
		if _, ok := seen[term]; ok {
			continue
		}
		seen[term] = struct{}{}
		out = append(out, term)
	}
	return out
}

// Count returns the number of indexed documents.
func (idx *Index) Count(ctx context.Context) (int, error) {
	if ctx == nil {
		return 0, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	var count int
	err := idx.store.view(func(tx *bolt.Tx) error {
		b, err := idx.store.indexBucket(tx, idx.name)
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("%w: %q", ErrIndexNotFound, idx.name)
		}
		meta, found, err := idx.store.loadMeta(b)
		if err != nil {
			return err
		}
		if !found {
			return nil
		}
		count = int(meta.DocCount)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

// Name returns the index name.
func (idx *Index) Name() string {
	if idx == nil {
		return ""
	}
	return idx.name
}

// Indexes lists the index names under the store's root.
func (s *Store) Indexes(ctx context.Context) ([]string, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var names []string
	err := s.view(func(tx *bolt.Tx) error {
		var parent *bolt.Bucket
		if len(s.root) > 0 {
			parent = s.rootBucket(tx)
			if parent == nil {
				return nil
			}
			names = names[:0]
			return parent.ForEach(func(k, v []byte) error {
				if v == nil {
					names = append(names, string(k))
				}
				return nil
			})
		}
		return tx.ForEach(func(k []byte, b *bolt.Bucket) error {
			if len(k) > 0 && k[0] == '_' {
				return nil
			}
			names = append(names, string(k))
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

// Close marks a standalone store closed. It never closes the shared bbolt
// handle. A bound view is never closed through this method.
func (s *Store) Close() error {
	if s == nil {
		return nil
	}
	s.closed.Store(true)
	return nil
}

// DocEntry is one indexed document's logical record: its length in tokens and
// its term frequencies. The original text is only present when the index was
// opened with Config.StoreText; otherwise it cannot be recovered from an index
// or an export.
type DocEntry struct {
	ID     string         `json:"id"`
	Length int            `json:"len"`
	TF     map[string]int `json:"tf"`
	// Positions holds the token ordinals of every term occurrence. It is
	// present only for an index that stores positions.
	Positions map[string][]int `json:"pos,omitempty"`
	Text      string           `json:"text,omitempty"`
	Tenant    string           `json:"tenant,omitempty"`
	Subject   string           `json:"subject,omitempty"`
	Visible   string           `json:"visible,omitempty"`
	ExpiresAt int64            `json:"expires_at,omitempty"`
}

// docPositionsPresent reports whether an exported document carries positions,
// so restoring a snapshot taken from a position-storing index keeps the format
// revision that index had.
func docPositionsPresent(docs []DocEntry) bool {
	for _, doc := range docs {
		if doc.Positions != nil {
			return true
		}
	}
	return false
}

// docScope is the ownership recorded on a document.
func docScope(doc docRecord) internal.Values {
	return internal.Values{Tenant: doc.Tenant, Subject: doc.Subject, Visible: doc.Visible}
}

// TermEntry is one posting list, sorted by term.
type TermEntry struct {
	Term string   `json:"term"`
	Docs []string `json:"docs"`
}

// IndexMeta is the persisted index configuration plus its corpus statistics.
type IndexMeta struct {
	K1        float64 `json:"k1"`
	B         float64 `json:"b"`
	Tokenizer string  `json:"tokenizer"`
	Analyzer  string  `json:"analyzer,omitempty"`
	DocCount  int64   `json:"docs"`
	TotalLen  int64   `json:"total_len"`
	StoreText bool    `json:"store_text,omitempty"`
	Positions bool    `json:"positions,omitempty"`
	Scope     bool    `json:"scope,omitempty"`
}

// Meta returns the persisted index metadata.
func (idx *Index) Meta(ctx context.Context) (IndexMeta, error) {
	if ctx == nil {
		return IndexMeta{}, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return IndexMeta{}, err
	}
	var out IndexMeta
	err := idx.store.view(func(tx *bolt.Tx) error {
		b, err := idx.store.indexBucket(tx, idx.name)
		if err != nil {
			return err
		}
		if b == nil {
			return fmt.Errorf("%w: %q", ErrIndexNotFound, idx.name)
		}
		meta, found, err := idx.store.loadMeta(b)
		if err != nil {
			return err
		}
		if !found {
			return fmt.Errorf("%w: %q", ErrIndexNotFound, idx.name)
		}
		out = IndexMeta{
			K1:        meta.K1,
			B:         meta.B,
			Tokenizer: meta.Tokenizer,
			Analyzer:  meta.Analyzer,
			DocCount:  meta.DocCount,
			TotalLen:  meta.TotalLen,
			StoreText: meta.StoreText,
			Positions: meta.Positions,
			Scope:     meta.Scope,
		}
		return nil
	})
	if err != nil {
		return IndexMeta{}, err
	}
	return out, nil
}

// Docs returns every indexed document, sorted by id.
func (idx *Index) Docs(ctx context.Context) ([]DocEntry, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []DocEntry
	err := idx.store.view(func(tx *bolt.Tx) error {
		_, docs, _, err := idx.bucket(tx)
		if err != nil {
			return err
		}
		return docs.ForEach(func(k, v []byte) error {
			doc, found, err := idx.loadDoc(docs, string(k))
			if err != nil {
				return err
			}
			if !found {
				return nil
			}
			out = append(out, DocEntry{
				ID:        string(k),
				Length:    doc.Length,
				TF:        doc.TF,
				Positions: doc.Pos,
				Text:      doc.Text,
				Tenant:    doc.Tenant,
				Subject:   doc.Subject,
				Visible:   doc.Visible,
				ExpiresAt: doc.ExpiresAt,
			})
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Terms returns every posting list, sorted by term. When term keys are
// encrypted they are decrypted through the store's name cipher.
func (idx *Index) Terms(ctx context.Context) ([]TermEntry, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var out []TermEntry
	err := idx.store.view(func(tx *bolt.Tx) error {
		_, _, terms, err := idx.bucket(tx)
		if err != nil {
			return err
		}
		return terms.ForEach(func(k, v []byte) error {
			if v == nil {
				return nil
			}
			term, err := idx.store.termName(k)
			if err != nil {
				return err
			}
			rec, found, err := idx.loadTerm(terms, term)
			if err != nil {
				return err
			}
			if !found || len(rec.Docs) == 0 {
				return nil
			}
			out = append(out, TermEntry{Term: term, Docs: rec.Docs})
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Term < out[j].Term })
	return out, nil
}

// RestoreIndex creates or replaces the named index from a logical snapshot in
// one write transaction: the version and mode records, the metadata, every
// document and every posting list. cfg supplies the analyzer when the snapshot
// was taken from an index with a custom analyzer; built-in analyzers and
// tokenizers are resolved by name and a conflicting custom one is rejected. K1
// and B in meta always win. Everything is written under the store's current
// encryption.
func (s *Store) RestoreIndex(ctx context.Context, name string, cfg Config, meta IndexMeta, docs []DocEntry, terms []TermEntry) error {
	if ctx == nil {
		return ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return ErrNilParam
	}
	if name == "" {
		return fmt.Errorf("%w: empty", ErrInvalidName)
	}
	if err := validateName(name); err != nil {
		return err
	}
	if err := validateBM25(meta.K1, meta.B); err != nil {
		return err
	}
	analyzer, err := restoreAnalyzer(cfg, meta)
	if err != nil {
		return err
	}
	idx := &Index{
		store:     s,
		name:      name,
		analyzer:  analyzer,
		tokenizer: analyzer.Tokenizer,
		storeText: meta.StoreText,
		k1:        meta.K1,
		b:         meta.B,
	}
	if idx.k1 == 0 {
		idx.k1 = DefaultK1
	}
	if idx.b == 0 {
		idx.b = DefaultB
	}
	return s.update(func(tx *bolt.Tx) error {
		b, err := s.createIndexBucket(tx, name)
		if err != nil {
			return err
		}
		if _, err := b.CreateBucketIfNotExists([]byte(docsBucket)); err != nil {
			return err
		}
		if _, err := b.CreateBucketIfNotExists([]byte(termsBucket)); err != nil {
			return err
		}
		if err := s.checkVersion(b, false); err != nil {
			return err
		}
		if err := s.checkMode(b, false); err != nil {
			return err
		}
		stored := indexMeta{
			DocCount:  meta.DocCount,
			TotalLen:  meta.TotalLen,
			K1:        idx.k1,
			B:         idx.b,
			Tokenizer: tokenizerName(analyzer.Tokenizer),
			StoreText: meta.StoreText,
			Positions: meta.Positions || docPositionsPresent(docs),
			Scope:     meta.Scope,
		}
		if restored := indexAnalyzerName(meta); restored != analyzerDefault {
			stored.Analyzer = restored
		}
		if err := s.saveMeta(b, stored); err != nil {
			return err
		}
		if err := idx.upgradeFormatVersion(b, stored); err != nil {
			return err
		}
		docsB := b.Bucket([]byte(docsBucket))
		termsB := b.Bucket([]byte(termsBucket))
		for _, doc := range docs {
			if doc.ID == "" {
				return fmt.Errorf("%w: document id is required", ErrNilParam)
			}
			tf := doc.TF
			if tf == nil {
				tf = map[string]int{}
			}
			if err := idx.saveDoc(docsB, doc.ID, docRecord{
				Length:    doc.Length,
				TF:        tf,
				Pos:       doc.Positions,
				Text:      doc.Text,
				Tenant:    doc.Tenant,
				Subject:   doc.Subject,
				Visible:   doc.Visible,
				ExpiresAt: doc.ExpiresAt,
			}); err != nil {
				return err
			}
			if doc.ExpiresAt != 0 {
				if err := idx.setExpiry(tx, b, doc.ID, doc.ExpiresAt); err != nil {
					return err
				}
			}
		}
		for _, term := range terms {
			if term.Term == "" {
				continue
			}
			if err := idx.saveTerm(termsB, term.Term, termRecord{Docs: term.Docs}); err != nil {
				return err
			}
		}
		return nil
	})
}

// Drop removes a named index and every document and posting list in it. A
// missing index is a no-op.
func (s *Store) Drop(ctx context.Context, name string) error {
	if ctx == nil {
		return ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil {
		return ErrNilParam
	}
	if name == "" {
		return fmt.Errorf("%w: empty", ErrInvalidName)
	}
	if err := validateName(name); err != nil {
		return err
	}
	dropped := false
	if err := s.update(func(tx *bolt.Tx) error {
		b, err := s.indexBucket(tx, name)
		if err != nil {
			return err
		}
		if b == nil {
			return nil
		}
		dropped = true
		if len(s.root) > 0 {
			root := s.rootBucket(tx)
			if root == nil {
				return nil
			}
			return root.DeleteBucket([]byte(name))
		}
		return tx.DeleteBucket([]byte(name))
	}); err != nil {
		return err
	}
	if !dropped {
		return nil
	}
	return s.traceEntry("drop_index", name, nil)
}

// digestEvent is the SHA-256 of the document as it was written. The separator
// keeps ("ab", "c") and ("a", "bc") distinct.
func digestEvent(id, text string) []byte {
	sum := sha256.Sum256([]byte(id + "\x00" + text))
	return sum[:]
}

// indexAnalyzerName is the analyzer an IndexMeta names, falling back to the
// tokenizer name for snapshots written before analyzers were persisted.
func indexAnalyzerName(meta IndexMeta) string {
	if meta.Analyzer != "" {
		return meta.Analyzer
	}
	if meta.Tokenizer == "" {
		return analyzerDefault
	}
	return meta.Tokenizer
}

// restoreAnalyzer resolves the analyzer for a restored index. A built-in
// analyzer round-trips by name; a custom one requires the caller to supply the
// analyzer or its tokenizer.
func restoreAnalyzer(cfg Config, meta IndexMeta) (Analyzer, error) {
	name := indexAnalyzerName(meta)
	requested := ""
	switch {
	case cfg.Analyzer.Tokenizer != nil || len(cfg.Analyzer.Filters) > 0:
		requested = NewAnalyzer(cfg.Analyzer.Tokenizer, cfg.Analyzer.Filters...).Name()
	case cfg.Tokenizer != nil:
		requested = tokenizerName(cfg.Tokenizer)
	}
	if name == analyzerCustom {
		// A custom analyzer or tokenizer cannot be described by name, so the
		// caller has to supply the same kind of one back.
		if requested == "" {
			return Analyzer{}, fmt.Errorf("%w: index uses a custom analyzer; supply Analyzer or Tokenizer to restore it", ErrInvalidConfig)
		}
		if requested != analyzerCustom {
			return Analyzer{}, fmt.Errorf("%w: index uses a custom analyzer, not %q", ErrInvalidConfig, requested)
		}
		if cfg.Analyzer.Tokenizer != nil {
			return NewAnalyzer(cfg.Analyzer.Tokenizer, cfg.Analyzer.Filters...), nil
		}
		return NewAnalyzer(cfg.Tokenizer), nil
	}
	if requested == analyzerCustom || (requested != "" && requested != name) {
		return Analyzer{}, fmt.Errorf("%w: index uses analyzer %q, not %q", ErrInvalidConfig, name, requested)
	}
	analyzer, ok := analyzerByName(name)
	if !ok {
		return Analyzer{}, fmt.Errorf("%w: unknown analyzer %q", ErrInvalidConfig, name)
	}
	return analyzer, nil
}

// restoreTokenizer resolves the tokenizer for a restored index. Built-in
// tokenizers round-trip by name; "custom" requires the caller to supply one.
func restoreTokenizer(supplied Tokenizer, name string) (Tokenizer, error) {
	switch name {
	case "", "words":
		if supplied != nil && tokenizerName(supplied) == "custom" {
			return nil, fmt.Errorf("%w: index uses the built-in words tokenizer, not a custom one", ErrInvalidConfig)
		}
		return Words(), nil
	case "words+cjk":
		if supplied != nil && tokenizerName(supplied) == "custom" {
			return nil, fmt.Errorf("%w: index uses the built-in words+cjk tokenizer, not a custom one", ErrInvalidConfig)
		}
		return WordsWithCJK(), nil
	case "custom":
		if supplied == nil {
			return nil, fmt.Errorf("%w: index uses a custom tokenizer; supply Tokenizer to restore it", ErrInvalidConfig)
		}
		return supplied, nil
	default:
		return nil, fmt.Errorf("%w: unknown tokenizer %q", ErrInvalidConfig, name)
	}
}
