package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"sort"

	"github.com/malivvan/tempest/internal"
	bolt "go.etcd.io/bbolt"
)

// Query is a structured full-text query over one index.
//
// Text is analysed with the index's analyzer; Terms are used as written. By
// default the query is OR (a document matching any term or prefix is a hit);
// Require makes it AND (a document must match every term and every prefix).
// Boost multiplies the score contribution of a term, so a caller can weigh one
// term above another without changing the stored index.
type Query struct {
	// Text is analysed and its terms added to the query.
	Text string
	// Terms are explicit terms, used as written.
	Terms []string
	// Prefixes require a document to contain a term starting with each prefix.
	Prefixes []string
	// Boost multiplies the score of a term; absent terms weigh 1.
	Boost map[string]float64
	// Require makes the query AND instead of OR.
	Require bool
}

// Errors reported by the query path.
var (
	// ErrQuerySyntax reports a query the index cannot interpret: no terms and no
	// prefixes, an empty term or prefix, or a negative boost. The query is
	// rejected rather than silently broadened or narrowed.
	ErrQuerySyntax = errors.New("search: invalid query")

	// ErrPrefixUnavailable reports a prefix query on an index whose term keys are
	// deterministically encrypted. The keys are unreadable, so a prefix scan is
	// impossible; the caller must search for whole terms instead.
	ErrPrefixUnavailable = errors.New("search: prefix queries need plaintext term keys")
)

// SearchQuery runs a structured query and returns the matching documents, best
// score first with ties broken by id. A non-positive limit returns every match.
func (idx *Index) SearchQuery(ctx context.Context, q Query, limit int) ([]Hit, error) {
	if ctx == nil {
		return nil, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	terms := uniqueTerms(append(idx.analyzer.Analyze(q.Text), q.Terms...))
	if len(terms) == 0 && len(q.Prefixes) == 0 {
		return nil, fmt.Errorf("%w: the query has no terms", ErrQuerySyntax)
	}
	for _, term := range q.Terms {
		if term == "" {
			return nil, fmt.Errorf("%w: empty term", ErrQuerySyntax)
		}
	}
	for _, prefix := range q.Prefixes {
		if prefix == "" {
			return nil, fmt.Errorf("%w: empty prefix", ErrQuerySyntax)
		}
	}
	for term, boost := range q.Boost {
		if boost < 0 {
			return nil, fmt.Errorf("%w: term %q has a negative boost", ErrQuerySyntax, term)
		}
	}
	if enc := idx.store.encState(); len(q.Prefixes) > 0 && enc != nil && enc.encTokens {
		return nil, ErrPrefixUnavailable
	}

	// Every term and every prefix is one constraint; Require keeps only the
	// documents that satisfy all of them.
	constraints := len(terms) + len(q.Prefixes)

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
		if avgdl <= 0 {
			avgdl = 1
		}
		nowNanos := idx.store.now().UnixNano()

		var reader internal.Scope
		if idx.scope {
			sc, err := internal.Require(ctx)
			if err != nil {
				return err
			}
			reader = sc
		}

		scores := make(map[string]float64)
		matched := make(map[string]int)
		cache := make(map[string]docRecord)

		// visible loads a document once and applies the read gates (expiry and
		// ownership) that every hit has to pass.
		visible := func(id string) (docRecord, bool, error) {
			doc, ok := cache[id]
			if !ok {
				loaded, exists, err := idx.loadDoc(docs, id)
				if err != nil {
					return docRecord{}, false, err
				}
				if !exists {
					return docRecord{}, false, nil
				}
				doc = loaded
				cache[id] = doc
			}
			if doc.ExpiresAt > 0 && doc.ExpiresAt <= nowNanos {
				return docRecord{}, false, nil
			}
			if idx.scope && !docScope(doc).Readable(reader) {
				return docRecord{}, false, nil
			}
			return doc, true, nil
		}

		// score adds one term's BM25 contribution for the documents that hold it.
		score := func(term string) error {
			posting, found, err := idx.loadTerm(termsBucket, term)
			if err != nil || !found || len(posting.Docs) == 0 {
				return err
			}
			weight := 1.0
			if w, ok := q.Boost[term]; ok {
				weight = w
			}
			df := float64(len(posting.Docs))
			idf := math.Log(1 + (n-df+0.5)/(df+0.5))
			for _, id := range posting.Docs {
				doc, ok, err := visible(id)
				if err != nil {
					return err
				}
				if !ok {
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
				scores[id] += idf * (tf * (idx.k1 + 1)) / denom * weight
				matched[id]++
			}
			return nil
		}

		for i, term := range terms {
			if i%64 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			if err := score(term); err != nil {
				return err
			}
			// A required term with no postings means no document can match.
			if q.Require {
				posting, found, err := idx.loadTerm(termsBucket, term)
				if err != nil {
					return err
				}
				if !found || len(posting.Docs) == 0 {
					return nil
				}
			}
		}

		// Prefix constraints expand to the terms the index holds, so the scan is
		// bounded by the vocabulary, not by the documents.
		for _, prefix := range q.Prefixes {
			expanded := 0
			cursor := termsBucket.Cursor()
			for k, _ := cursor.Seek([]byte(prefix)); k != nil && bytes.HasPrefix(k, []byte(prefix)); k, _ = cursor.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				expanded++
				if err := score(string(k)); err != nil {
					return err
				}
			}
			if q.Require && expanded == 0 {
				return nil
			}
		}

		hits = make([]Hit, 0, len(scores))
		for id, score := range scores {
			if q.Require && matched[id] < constraints {
				continue
			}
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
