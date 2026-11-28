package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strings"

	"github.com/malivvan/tempest/internal"
	bolt "go.etcd.io/bbolt"
)

// Query is a structured full-text query over one index.
//
// Text is analysed with the index's analyzer; Terms, Phrases and Fuzzy terms
// are used as written. By default the query is OR (a document matching any
// constraint is a hit); Require makes it AND (a document must satisfy every
// term, every prefix, every phrase and every fuzzy expansion).
//
// Boost multiplies the score contribution of a term, so a caller can weigh one
// term above another without changing the stored index.
type Query struct {
	// Text is analysed and its terms added to the query.
	Text string
	// Terms are explicit terms, used as written.
	Terms []string
	// Phrases require a phrase's terms to appear adjacent and in order. Phrases
	// need an index created with Config.Positions; the terms are used as
	// written and are not analysed.
	Phrases [][]string
	// Prefixes require a document to contain a term starting with each prefix.
	Prefixes []string
	// Fuzzy requires a document to contain a term within the given edit
	// distance of each fuzzy term.
	Fuzzy []Fuzzy
	// Boost multiplies the score of a term; absent terms weigh 1.
	Boost map[string]float64
	// Require makes the query AND instead of OR.
	Require bool
	// Snippets, when non-nil, fills Hit.Snippets with excerpts of the stored
	// document text around the query's terms.
	Snippets *SnippetOptions
}

// Fuzzy is one approximate term constraint: it matches every indexed term
// within MaxDistance single-character edits of Term.
type Fuzzy struct {
	// Term is the term every match must be close to.
	Term string
	// MaxDistance is the maximum edit distance; zero selects 1. Distances above
	// 3 are rejected, because a wider radius matches most of the vocabulary and
	// scores noise.
	MaxDistance int
}

// maxFuzzyDistance is the widest accepted edit distance.
const maxFuzzyDistance = 3

// Snippet is one excerpt of a document's indexed text. Start and End are byte
// offsets into that text, so text[Start:End] == Text.
type Snippet struct {
	// Start is the byte offset of the first excerpt byte.
	Start int `json:"start"`
	// End is the byte offset one past the last excerpt byte.
	End int `json:"end"`
	// Text is the excerpt itself.
	Text string `json:"text"`
}

// SnippetOptions controls snippet generation.
type SnippetOptions struct {
	// Limit is the maximum number of snippets per hit; zero selects 3.
	Limit int
	// Width is the roughly how many bytes of context surround a match; zero
	// selects 64. It is not a maximum: a long token is never truncated.
	Width int
}

// QueryCursor resumes a SearchQueryPage result. Its fields are opaque to
// callers; pass it back unchanged.
type QueryCursor struct {
	// Score is the score of the last returned hit.
	Score float64
	// ID is the id of the last returned hit.
	ID string
	// Shape fingerprints the query that produced the page.
	Shape string
}

// Errors reported by the query path.
var (
	// ErrQuerySyntax reports a query the index cannot interpret: no usable
	// constraint, an empty term, prefix or phrase, a negative boost, or an
	// unsupported fuzzy distance. The query is rejected rather than silently
	// broadened or narrowed.
	ErrQuerySyntax = errors.New("search: invalid query")

	// ErrPrefixUnavailable reports a prefix query on an index whose term keys are
	// deterministically encrypted. The keys are unreadable, so a prefix scan is
	// impossible; the caller must search for whole terms instead.
	ErrPrefixUnavailable = errors.New("search: prefix queries need plaintext term keys")

	// ErrFuzzyUnavailable reports a fuzzy query on an index whose term keys are
	// deterministically encrypted. Fuzzy matching scans the vocabulary, which
	// encryption hides.
	ErrFuzzyUnavailable = errors.New("search: fuzzy queries need plaintext term keys")

	// ErrPositionsUnavailable reports a phrase query on an index that does not
	// store term positions. Returning the documents that merely contain the
	// phrase's terms would be wrong, so the query fails instead; enable
	// Config.Positions and run Reindex to add them.
	ErrPositionsUnavailable = errors.New("search: phrase queries need stored term positions")

	// ErrSnippetsUnavailable reports a snippet request on an index whose
	// tokenizer cannot report byte offsets, so no excerpt can address the
	// original text.
	ErrSnippetsUnavailable = errors.New("search: the analyzer cannot report token offsets")
)

// SearchQuery runs a structured query and returns the matching documents, best
// score first with ties broken by id. A non-positive limit returns every match.
func (idx *Index) SearchQuery(ctx context.Context, q Query, limit int) ([]Hit, error) {
	plan, err := idx.planQuery(q)
	if err != nil {
		return nil, err
	}
	if ctx == nil {
		return nil, ErrNilContext
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	var hits []Hit
	err = idx.store.view(func(tx *bolt.Tx) error {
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
		matched := make(map[string]map[int]bool)
		cache := make(map[string]docRecord)
		// expansions collects every term a prefix or fuzzy constraint pulled out
		// of the vocabulary, so snippet generation looks for the terms that
		// actually matched.
		var expansions []string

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

		// mark records that a document satisfied one constraint. A constraint is
		// satisfied once however many terms it expanded to.
		mark := func(id string, constraint int) {
			set := matched[id]
			if set == nil {
				set = make(map[int]bool, plan.constraints)
				matched[id] = set
			}
			set[constraint] = true
		}

		// scoreTerm adds one term's BM25 contribution for the documents that
		// hold it under the given constraint.
		scoreTerm := func(constraint int, term string, weight float64) (bool, error) {
			posting, found, err := idx.loadTerm(termsBucket, term)
			if err != nil {
				return false, err
			}
			if !found || len(posting.Docs) == 0 {
				return false, nil
			}
			df := float64(len(posting.Docs))
			idf := math.Log(1 + (n-df+0.5)/(df+0.5))
			scored := false
			for _, id := range posting.Docs {
				doc, ok, err := visible(id)
				if err != nil {
					return false, err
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
				mark(id, constraint)
				scored = true
			}
			return scored, nil
		}

		for i, term := range plan.terms {
			if i%64 == 0 {
				if err := ctx.Err(); err != nil {
					return err
				}
			}
			scored, err := scoreTerm(i, term, plan.weight(term))
			if err != nil {
				return err
			}
			// A required term with no postings means no document can match.
			if plan.require && !scored {
				return nil
			}
		}

		// Prefix constraints expand to the terms the index holds, so the scan is
		// bounded by the vocabulary, not by the documents.
		base := len(plan.terms)
		for i, prefix := range plan.prefixes {
			constraint := base + i
			expanded := 0
			cursor := termsBucket.Cursor()
			for k, _ := cursor.Seek([]byte(prefix)); k != nil && bytes.HasPrefix(k, []byte(prefix)); k, _ = cursor.Next() {
				if err := ctx.Err(); err != nil {
					return err
				}
				expanded++
				term := string(k)
				expansions = append(expansions, term)
				if _, err := scoreTerm(constraint, term, plan.weight(term)); err != nil {
					return err
				}
			}
			if plan.require && expanded == 0 {
				return nil
			}
		}

		// Phrase constraints keep only the documents where the phrase's terms sit
		// at consecutive positions, in order.
		base += len(plan.prefixes)
		for i, phrase := range plan.phrases {
			if err := ctx.Err(); err != nil {
				return err
			}
			satisfied, err := idx.scorePhrase(termsBucket, visible, mark, scores, base+i, phrase, n, avgdl, plan)
			if err != nil {
				return err
			}
			if plan.require && !satisfied {
				return nil
			}
		}

		// Fuzzy constraints expand over the vocabulary within the edit distance.
		base += len(plan.phrases)
		for i, fuzzy := range plan.fuzzy {
			if err := ctx.Err(); err != nil {
				return err
			}
			expanded, err := fuzzyTerms(termsBucket, fuzzy, ctx)
			if err != nil {
				return err
			}
			if plan.require && len(expanded) == 0 {
				return nil
			}
			weight := plan.weight(fuzzy.Term)
			for _, term := range expanded {
				expansions = append(expansions, term)
				if _, err := scoreTerm(base+i, term, weight); err != nil {
					return err
				}
			}
		}

		hits = make([]Hit, 0, len(scores))
		for id, score := range scores {
			if plan.require && len(matched[id]) < plan.constraints {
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

		if q.Snippets != nil {
			snippetTerms := plan.snippetTerms(expansions)
			for i := range hits {
				doc, ok := cache[hits[i].ID]
				if !ok {
					continue
				}
				snippets, err := idx.snippets(doc.Text, snippetTerms, *q.Snippets)
				if err != nil {
					return err
				}
				hits[i].Snippets = snippets
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return hits, nil
}

// SearchQueryPage returns one stable page of SearchQuery results. The cursor
// encodes the last (score, id) pair and a fingerprint of the query, so a page
// neither duplicates nor skips a document when writes land between calls.
//
// Like SearchPage, the implementation materializes the full hit list before
// slicing it; the cursor contract is what stays stable.
func (idx *Index) SearchQueryPage(ctx context.Context, q Query, limit int, after *QueryCursor) ([]Hit, *QueryCursor, error) {
	shape := queryFingerprint(q)
	if after != nil && after.Shape != shape {
		return nil, nil, ErrCursorMismatch
	}
	hits, err := idx.SearchQuery(ctx, q, 0)
	if err != nil {
		return nil, nil, err
	}

	start := 0
	if after != nil {
		for start < len(hits) {
			hit := hits[start]
			if hit.Score < after.Score || (hit.Score == after.Score && hit.ID > after.ID) {
				break
			}
			start++
		}
	}
	end := len(hits)
	if limit > 0 && start+limit < end {
		end = start + limit
	}
	page := hits[start:end]
	if end >= len(hits) || len(page) == 0 {
		return page, nil, nil
	}
	last := page[len(page)-1]
	return page, &QueryCursor{Score: last.Score, ID: last.ID, Shape: shape}, nil
}

// queryPlan is a validated, normalized Query.
type queryPlan struct {
	terms       []string
	prefixes    []string
	phrases     [][]string
	fuzzy       []Fuzzy
	boost       map[string]float64
	require     bool
	constraints int
	snippets    bool
}

// planQuery validates the query and rejects what the index cannot answer
// faithfully instead of returning a broader result set.
func (idx *Index) planQuery(q Query) (*queryPlan, error) {
	plan := &queryPlan{
		terms:    uniqueTerms(append(idx.analyzer.Analyze(q.Text), q.Terms...)),
		prefixes: append([]string(nil), q.Prefixes...),
		boost:    q.Boost,
		require:  q.Require,
		snippets: q.Snippets != nil,
	}
	for _, term := range q.Terms {
		if term == "" {
			return nil, fmt.Errorf("%w: empty term", ErrQuerySyntax)
		}
	}
	for _, phrase := range q.Phrases {
		if len(phrase) == 0 {
			return nil, fmt.Errorf("%w: empty phrase", ErrQuerySyntax)
		}
		terms := make([]string, len(phrase))
		for i, term := range phrase {
			if term == "" {
				return nil, fmt.Errorf("%w: empty term in a phrase", ErrQuerySyntax)
			}
			terms[i] = term
		}
		plan.phrases = append(plan.phrases, terms)
	}
	for _, prefix := range q.Prefixes {
		if prefix == "" {
			return nil, fmt.Errorf("%w: empty prefix", ErrQuerySyntax)
		}
	}
	for _, fuzzy := range q.Fuzzy {
		if fuzzy.Term == "" {
			return nil, fmt.Errorf("%w: empty fuzzy term", ErrQuerySyntax)
		}
		distance := fuzzy.MaxDistance
		if distance == 0 {
			distance = 1
		}
		if distance < 0 || distance > maxFuzzyDistance {
			return nil, fmt.Errorf("%w: fuzzy distance %d is outside 1..%d", ErrQuerySyntax, distance, maxFuzzyDistance)
		}
		plan.fuzzy = append(plan.fuzzy, Fuzzy{Term: fuzzy.Term, MaxDistance: distance})
	}
	for term, boost := range q.Boost {
		if boost < 0 {
			return nil, fmt.Errorf("%w: term %q has a negative boost", ErrQuerySyntax, term)
		}
	}
	if len(plan.terms)+len(plan.prefixes)+len(plan.phrases)+len(plan.fuzzy) == 0 {
		return nil, fmt.Errorf("%w: the query has no terms", ErrQuerySyntax)
	}
	plan.constraints = len(plan.terms) + len(plan.prefixes) + len(plan.phrases) + len(plan.fuzzy)

	enc := idx.store.encState()
	if len(plan.prefixes) > 0 && enc != nil && enc.encTokens {
		return nil, ErrPrefixUnavailable
	}
	if len(plan.fuzzy) > 0 && enc != nil && enc.encTokens {
		return nil, ErrFuzzyUnavailable
	}
	if len(plan.phrases) > 0 && !idx.positions {
		return nil, ErrPositionsUnavailable
	}
	if plan.snippets && !idx.storeText {
		return nil, fmt.Errorf("%w: index %q", ErrTextUnavailable, idx.name)
	}
	return plan, nil
}

// weight returns the query boost for a term.
func (p *queryPlan) weight(term string) float64 {
	if w, ok := p.boost[term]; ok {
		return w
	}
	return 1
}

// snippetTerms returns the terms a snippet should look for: the query's own
// terms and phrase terms, plus whatever a prefix or fuzzy constraint expanded
// to. Boosts and ordering are irrelevant here.
func (p *queryPlan) snippetTerms(expansions []string) []string {
	terms := append([]string(nil), p.terms...)
	for _, phrase := range p.phrases {
		terms = append(terms, phrase...)
	}
	terms = append(terms, expansions...)
	return uniqueTerms(terms)
}

// scorePhrase adds the BM25 contribution of a phrase's terms for the documents
// where the phrase appears adjacent, and reports whether any document matched.
// The constraint is satisfied once per document even when several phrases
// overlap.
func (idx *Index) scorePhrase(
	termsBucket *bolt.Bucket,
	visible func(string) (docRecord, bool, error),
	mark func(string, int),
	scores map[string]float64,
	constraint int,
	phrase []string,
	n, avgdl float64,
	plan *queryPlan,
) (bool, error) {
	// Load every posting list once: the document frequencies are needed for the
	// score and the postings for the candidate intersection.
	var df []float64
	var candidates []string
	for i, term := range phrase {
		posting, found, err := idx.loadTerm(termsBucket, term)
		if err != nil {
			return false, err
		}
		if !found || len(posting.Docs) == 0 {
			return false, nil
		}
		df = append(df, float64(len(posting.Docs)))
		if i == 0 {
			candidates = append([]string(nil), posting.Docs...)
			continue
		}
		candidates = intersectIDs(candidates, posting.Docs)
		if len(candidates) == 0 {
			return false, nil
		}
	}

	matched := false
	for _, id := range candidates {
		doc, ok, err := visible(id)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		if !phraseAt(doc.Pos, phrase) {
			continue
		}
		matched = true
		mark(id, constraint)
		for i, term := range phrase {
			tf := float64(doc.TF[term])
			if tf == 0 {
				continue
			}
			idf := math.Log(1 + (n-df[i]+0.5)/(df[i]+0.5))
			denom := tf + idx.k1*(1-idx.b+idx.b*float64(doc.Length)/avgdl)
			if denom <= 0 {
				continue
			}
			scores[id] += idf * (tf * (idx.k1 + 1)) / denom * plan.weight(term)
		}
	}
	return matched, nil
}

// phraseAt reports whether the phrase's terms occupy consecutive positions, in
// order, in the document.
func phraseAt(pos map[string][]int, phrase []string) bool {
	if len(phrase) == 0 || len(pos) == 0 {
		return false
	}
	starts := pos[phrase[0]]
	if len(starts) == 0 {
		return false
	}
	rest := make([][]int, len(phrase)-1)
	for i, term := range phrase[1:] {
		rest[i] = pos[term]
		if len(rest[i]) == 0 {
			return false
		}
	}
	for _, start := range starts {
		ok := true
		for i, positions := range rest {
			if !containsPosition(positions, start+i+1) {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// containsPosition reports whether the sorted position list holds want.
func containsPosition(positions []int, want int) bool {
	i := sort.SearchInts(positions, want)
	return i < len(positions) && positions[i] == want
}

// fuzzyTerms expands one fuzzy constraint over the index vocabulary, in term
// order so the query is deterministic.
func fuzzyTerms(termsBucket *bolt.Bucket, fuzzy Fuzzy, ctx context.Context) ([]string, error) {
	distance := fuzzy.MaxDistance
	if distance == 0 {
		distance = 1
	}
	want := fuzzy.Term
	var out []string
	i := 0
	cursor := termsBucket.Cursor()
	for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
		if v == nil {
			continue
		}
		i++
		if i%512 == 0 {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		term := string(k)
		// A length difference is a lower bound on the edit distance, so this
		// skips most of the vocabulary before the O(n*m) comparison.
		if abs(len(term)-len(want)) > distance {
			continue
		}
		if editDistanceWithin(term, want, distance) {
			out = append(out, term)
		}
	}
	return out, nil
}

// editDistanceWithin reports whether the Levenshtein distance between a and b
// is at most max. It keeps one row of the distance matrix and stops as soon as
// every cell in a row exceeds max.
func editDistanceWithin(a, b string, max int) bool {
	if abs(len(a)-len(b)) > max {
		return false
	}
	if a == b {
		return true
	}
	prev := make([]int, len(b)+1)
	curr := make([]int, len(b)+1)
	for j := 0; j <= len(b); j++ {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		curr[0] = i
		best := curr[0]
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			curr[j] = minInt(minInt(curr[j-1]+1, prev[j]+1), prev[j-1]+cost)
			if curr[j] < best {
				best = curr[j]
			}
		}
		if best > max {
			return false
		}
		prev, curr = curr, prev
	}
	return prev[len(b)] <= max
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// intersectIDs returns the ids present in both sorted lists.
func intersectIDs(a, b []string) []string {
	out := a[:0]
	i, j := 0, 0
	for i < len(a) && j < len(b) {
		switch {
		case a[i] == b[j]:
			out = append(out, a[i])
			i++
			j++
		case a[i] < b[j]:
			i++
		default:
			j++
		}
	}
	return out
}

// queryFingerprint fingerprints a structured query so a cursor cannot be
// replayed against a different one.
func queryFingerprint(q Query) string {
	h := fnv.New64a()
	write := func(parts ...string) {
		for _, part := range parts {
			_, _ = h.Write([]byte(part))
			_, _ = h.Write([]byte{0})
		}
	}
	write(q.Text)
	terms := append([]string(nil), q.Terms...)
	sort.Strings(terms)
	write(terms...)
	phrases := make([]string, 0, len(q.Phrases))
	for _, phrase := range q.Phrases {
		phrases = append(phrases, strings.Join(phrase, " "))
	}
	sort.Strings(phrases)
	write(phrases...)
	prefixes := append([]string(nil), q.Prefixes...)
	sort.Strings(prefixes)
	write(prefixes...)
	fuzzy := make([]string, 0, len(q.Fuzzy))
	for _, f := range q.Fuzzy {
		fuzzy = append(fuzzy, fmt.Sprintf("%s/%d", f.Term, f.MaxDistance))
	}
	sort.Strings(fuzzy)
	write(fuzzy...)
	boosted := make([]string, 0, len(q.Boost))
	for term, boost := range q.Boost {
		boosted = append(boosted, fmt.Sprintf("%s=%g", term, boost))
	}
	sort.Strings(boosted)
	write(boosted...)
	if q.Require {
		write("require")
	}
	if q.Snippets != nil {
		write(fmt.Sprintf("snippets=%d/%d", q.Snippets.Limit, q.Snippets.Width))
	}
	return fmt.Sprintf("%x", h.Sum64())
}
