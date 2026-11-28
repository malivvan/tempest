package search

import "strings"

// Default snippet settings.
const (
	defaultSnippetLimit = 3
	defaultSnippetWidth = 64
)

// snippets returns up to opts.Limit excerpts of text around the occurrences of
// terms. Every excerpt is a byte range of text, so a caller can highlight the
// original document instead of a re-rendered copy.
//
// The spans come from the analyzer's tokenizer. Terms are matched against the
// token as it appears (case-insensitively, since spans are lowercased); a term
// the analyzer produced by stemming or by CJK trigramming is found inside the
// token it came from. A tokenizer that reports no spans fails with
// ErrSnippetsUnavailable rather than guessing an offset.
func (idx *Index) snippets(text string, terms []string, opts SnippetOptions) ([]Snippet, error) {
	if text == "" || len(terms) == 0 {
		return nil, nil
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = defaultSnippetLimit
	}
	width := opts.Width
	if width <= 0 {
		width = defaultSnippetWidth
	}

	tokenizer := idx.analyzer.Tokenizer
	if tokenizer == nil {
		tokenizer = Words()
	}
	spanner, ok := tokenizer.(SpanTokenizer)
	if !ok {
		return nil, ErrSnippetsUnavailable
	}
	spans := spanner.TokenizeSpans(text)
	if len(spans) == 0 {
		return nil, nil
	}

	matched := spanMatcher(terms)
	var hits []int
	for i, span := range spans {
		if matched(span.Term) {
			hits = append(hits, i)
		}
	}
	if len(hits) == 0 {
		return nil, nil
	}

	// Group nearby matches so one excerpt covers a phrase or a repeated term
	// instead of emitting one snippet per occurrence.
	type group struct{ first, last int }
	groups := make([]group, 0, limit)
	for _, i := range hits {
		if n := len(groups); n > 0 && spans[i].Start-spans[groups[n-1].last].End <= width {
			groups[n-1].last = i
			continue
		}
		if len(groups) == limit {
			break
		}
		groups = append(groups, group{first: i, last: i})
	}

	out := make([]Snippet, 0, len(groups))
	for _, g := range groups {
		// Add context on both sides, never splitting a token, and keep it
		// balanced around the match.
		start := spans[g.first].Start
		for i := g.first - 1; i >= 0 && start-spans[i].Start <= width/2; i-- {
			start = spans[i].Start
		}
		end := spans[g.last].End
		for i := g.last + 1; i < len(spans) && spans[i].End-end <= width/2; i++ {
			end = spans[i].End
		}
		if start < 0 || end > len(text) || start >= end {
			continue
		}
		out = append(out, Snippet{Start: start, End: end, Text: text[start:end]})
	}
	return out, nil
}

// spanMatcher builds a predicate over span terms. A term matches exactly, or as
// a substring of the span when the term is long enough that the containment is
// meaningful (a stemmed term inside the word it came from, or a CJK trigram
// inside its run).
func spanMatcher(terms []string) func(string) bool {
	exact := make(map[string]struct{}, len(terms))
	var contained []string
	for _, term := range terms {
		if term == "" {
			continue
		}
		exact[term] = struct{}{}
		if len(term) >= 3 {
			contained = append(contained, term)
		}
	}
	if len(exact) == 0 {
		return func(string) bool { return false }
	}
	return func(span string) bool {
		if _, ok := exact[span]; ok {
			return true
		}
		for _, term := range contained {
			if len(term) < len(span) && strings.Contains(span, term) {
				return true
			}
		}
		return false
	}
}
