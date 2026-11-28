package search

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// Tokenizer splits text into terms.
//
// A Tokenizer must be deterministic: the same text must produce the same terms
// on every call and process. Tokens are stored as bucket keys, so they should be
// non-empty and stable across versions of the same index.
type Tokenizer interface {
	Tokenize(string) []string
}

// TokenSpan is one token and the byte range it occupies in the source text.
// Term is the token the index stores; Start and End are byte offsets into the
// text that was tokenized, so text[Start:End] is the token in its original
// spelling.
type TokenSpan struct {
	Term  string
	Start int
	End   int
}

// SpanTokenizer is an optional Tokenizer extension that reports where each
// token sits in the source text. Snippet generation needs the byte ranges; a
// tokenizer that does not implement it still indexes and searches, but
// requesting snippets from such an index fails with ErrSnippetsUnavailable
// instead of returning an offset that does not address the original text.
type SpanTokenizer interface {
	Tokenizer
	TokenizeSpans(string) []TokenSpan
}

// wordSpans returns the spans of the runs of letters and digits in text. It is
// the shared implementation behind every built-in tokenizer's spans.
func wordSpans(text string) []TokenSpan {
	var out []TokenSpan
	start := -1
	end := 0
	for i, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			if start < 0 {
				start = i
			}
			end = i + utf8.RuneLen(r)
			continue
		}
		if start >= 0 {
			raw := text[start:end]
			out = append(out, TokenSpan{Term: strings.ToLower(raw), Start: start, End: end})
			start = -1
		}
	}
	if start >= 0 {
		raw := text[start:end]
		out = append(out, TokenSpan{Term: strings.ToLower(raw), Start: start, End: end})
	}
	return out
}

// wordTokenizer emits runs of Unicode letters and digits, lowercased.
type wordTokenizer struct{}

// Words returns the default tokenizer: maximal runs of Unicode letters and
// digits, lowercased. Punctuation, whitespace and symbols separate terms. CJK
// text becomes one term per run unless CJK trigrams are added with WordsWithCJK.
func Words() Tokenizer { return wordTokenizer{} }

// Tokenize implements Tokenizer.
func (wordTokenizer) Tokenize(text string) []string {
	var out []string
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			out = append(out, strings.ToLower(b.String()))
			b.Reset()
		}
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return out
}

// Name identifies the tokenizer in persisted index metadata.
func (wordTokenizer) Name() string { return "words" }

// TokenizeSpans implements SpanTokenizer.
func (wordTokenizer) TokenizeSpans(text string) []TokenSpan { return wordSpans(text) }

// cjkTokenizer emits word tokens plus overlapping trigrams for runs of Han,
// Hiragana, Katakana and Hangul characters. A run shorter than three characters
// contributes the run itself.
type cjkTokenizer struct{}

// WordsWithCJK returns Words plus CJK trigrams, so Chinese, Japanese and Korean
// text can match substrings without a dictionary-based segmenter.
func WordsWithCJK() Tokenizer { return cjkTokenizer{} }

// Tokenize implements Tokenizer.
func (cjkTokenizer) Tokenize(text string) []string {
	out := (wordTokenizer{}).Tokenize(text)

	var run []rune
	flush := func() {
		if len(run) == 0 {
			return
		}
		s := string(run)
		if len(run) < 3 {
			out = append(out, s)
		} else {
			for i := 0; i+3 <= len(run); i++ {
				out = append(out, string(run[i:i+3]))
			}
		}
		run = run[:0]
	}
	for _, r := range text {
		if isCJK(r) {
			run = append(run, r)
			continue
		}
		flush()
	}
	flush()
	return out
}

// Name identifies the tokenizer in persisted index metadata.
func (cjkTokenizer) Name() string { return "words+cjk" }

// TokenizeSpans implements SpanTokenizer. The spans are the word runs: a CJK
// trigram term is a substring of the run it came from, so a snippet can locate
// it without splitting the run into overlapping spans.
func (cjkTokenizer) TokenizeSpans(text string) []TokenSpan { return wordSpans(text) }

// isCJK reports whether r belongs to a CJK script covered by the trigram
// tokenizer.
func isCJK(r rune) bool {
	switch {
	case r >= 0x4E00 && r <= 0x9FFF: // CJK Unified Ideographs
		return true
	case r >= 0x3400 && r <= 0x4DBF: // CJK Extension A
		return true
	case r >= 0xF900 && r <= 0xFAFF: // CJK Compatibility Ideographs
		return true
	case r >= 0x3040 && r <= 0x309F: // Hiragana
		return true
	case r >= 0x30A0 && r <= 0x30FF: // Katakana
		return true
	case r >= 0xAC00 && r <= 0xD7AF: // Hangul Syllables
		return true
	case r >= 0x1100 && r <= 0x11FF: // Hangul Jamo
		return true
	}
	return false
}

// TokenizerName returns the persisted identifier for t: "words", "words+cjk"
// or "custom". A caller that must carry a tokenizer through a serialized
// command (for example cluster replication) can persist the name instead of the
// value.
func TokenizerName(t Tokenizer) string { return tokenizerName(t) }

// tokenizerName returns the persisted identifier for t.
func tokenizerName(t Tokenizer) string {
	if t == nil {
		return "words"
	}
	if named, ok := t.(interface{ Name() string }); ok {
		return named.Name()
	}
	return "custom"
}

// tokenizerByName resolves one of the built-in tokenizers from its persisted
// identifier. It reports false for an unknown name or for "custom", which only
// the caller can supply.
func tokenizerByName(name string) (Tokenizer, bool) {
	switch name {
	case "words":
		return Words(), true
	case "words+cjk":
		return WordsWithCJK(), true
	}
	return nil, false
}

// resolveTokenizer returns t, or Words when t is nil.
func resolveTokenizer(t Tokenizer) Tokenizer {
	if t == nil {
		return Words()
	}
	return t
}
