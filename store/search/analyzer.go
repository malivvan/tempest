package search

import (
	"sort"
	"strings"
)

// Canonical analyzer names shared by the persisted metadata and the filters.
const (
	analyzerDefault = "words"
	analyzerCustom  = "custom"
)

// TokenFilter transforms a token stream after tokenization.
type TokenFilter interface {
	// Name is the canonical, reconstructible filter name; return "custom" when
	// the filter cannot be rebuilt from its name.
	Name() string
	Apply([]string) []string
}

// Analyzer is a tokenizer plus an ordered filter chain.
type Analyzer struct {
	Tokenizer Tokenizer
	Filters   []TokenFilter
}

// NewAnalyzer builds an analyzer. A nil tokenizer selects Words.
func NewAnalyzer(tokenizer Tokenizer, filters ...TokenFilter) Analyzer {
	return Analyzer{Tokenizer: resolveTokenizer(tokenizer), Filters: append([]TokenFilter(nil), filters...)}
}

// Analyze tokenizes text and applies every filter.
func (a Analyzer) Analyze(text string) []string {
	tokenizer := a.Tokenizer
	if tokenizer == nil {
		tokenizer = Words()
	}
	tokens := tokenizer.Tokenize(text)
	for _, filter := range a.Filters {
		if filter != nil {
			tokens = filter.Apply(tokens)
		}
	}
	return tokens
}

// Name is the canonical analyzer name. The zero Analyzer is "words".
func (a Analyzer) Name() string {
	name := tokenizerName(a.Tokenizer)
	if name == analyzerCustom {
		return analyzerCustom
	}
	for _, filter := range a.Filters {
		if filter == nil {
			continue
		}
		filterName := filter.Name()
		if filterName == "" || filterName == analyzerCustom {
			return analyzerCustom
		}
		name += "+" + filterName
	}
	return name
}

// analyzerByName reconstructs a built-in analyzer. Custom tokenizers or filters
// (including Synonyms with a private map) return false.
func analyzerByName(name string) (Analyzer, bool) {
	if name == "" || name == analyzerCustom {
		return Analyzer{}, false
	}
	// A tokenizer name may itself contain the "+" separator ("words+cjk"), so
	// the longest known tokenizer prefix wins and the rest are filters.
	parts := strings.Split(name, "+")
	var (
		tokenizer Tokenizer
		split     int
	)
	for k := len(parts); k >= 1; k-- {
		if tok, ok := tokenizerByName(strings.Join(parts[:k], "+")); ok {
			tokenizer, split = tok, k
			break
		}
	}
	if tokenizer == nil {
		return Analyzer{}, false
	}
	analyzer := NewAnalyzer(tokenizer)
	for _, part := range parts[split:] {
		switch {
		case strings.HasPrefix(part, "stopwords:"):
			lang := strings.TrimPrefix(part, "stopwords:")
			if lang != "en" {
				return Analyzer{}, false
			}
			analyzer.Filters = append(analyzer.Filters, Stopwords(lang))
		case strings.HasPrefix(part, "stemmer:"):
			lang := strings.TrimPrefix(part, "stemmer:")
			if lang != "en" {
				return Analyzer{}, false
			}
			analyzer.Filters = append(analyzer.Filters, Stemmer(lang))
		default:
			return Analyzer{}, false
		}
	}
	return analyzer, true
}

// Stopwords returns a filter that removes common English stopwords.
func Stopwords(lang string) TokenFilter {
	if lang == "" {
		lang = "en"
	}
	set := englishStopwords
	return stopwordFilter{lang: lang, set: set}
}

type stopwordFilter struct {
	lang string
	set  map[string]struct{}
}

func (f stopwordFilter) Name() string { return "stopwords:" + f.lang }

func (f stopwordFilter) Apply(tokens []string) []string {
	out := tokens[:0]
	for _, token := range tokens {
		if _, drop := f.set[token]; drop {
			continue
		}
		out = append(out, token)
	}
	return out
}

var englishStopwords = func() map[string]struct{} {
	words := strings.Fields(`a an and are as at be been but by for from had has have he her his i if in into is it its me my no not of on or our she so than that the their them then there these they this to was we were what when where which who will with you your`)
	set := make(map[string]struct{}, len(words))
	for _, word := range words {
		set[word] = struct{}{}
	}
	return set
}()

// Stemmer returns a small English suffix stemmer. It covers the common
// inflectional forms and a handful of irregular verbs; it is not a full Porter
// implementation.
func Stemmer(lang string) TokenFilter {
	if lang == "" {
		lang = "en"
	}
	return stemmerFilter{lang: lang}
}

type stemmerFilter struct{ lang string }

func (f stemmerFilter) Name() string { return "stemmer:" + f.lang }

func (f stemmerFilter) Apply(tokens []string) []string {
	out := make([]string, len(tokens))
	for i, token := range tokens {
		out[i] = stemEnglish(token)
	}
	return out
}

var irregularEnglish = map[string]string{
	"ran": "run", "run": "run", "running": "run", "runs": "run",
	"was": "be", "were": "be", "been": "be", "is": "be", "are": "be", "am": "be",
	"went": "go", "gone": "go", "goes": "go",
	"children": "child", "people": "person", "men": "man", "women": "woman",
}

func stemEnglish(word string) string {
	if stem, ok := irregularEnglish[word]; ok {
		return stem
	}
	if len(word) < 4 {
		return word
	}
	for _, suffix := range []struct {
		suffix string
		repl   string
	}{
		{"ingly", ""}, {"edly", ""}, {"ies", "y"}, {"ing", ""}, {"ed", ""}, {"es", ""}, {"s", ""},
	} {
		if !strings.HasSuffix(word, suffix.suffix) {
			continue
		}
		stem := word[:len(word)-len(suffix.suffix)] + suffix.repl
		if len(stem) < 3 {
			continue
		}
		// running -> runn -> run; stopped -> stopp -> stop.
		if len(stem) >= 4 && stem[len(stem)-1] == stem[len(stem)-2] {
			stem = stem[:len(stem)-1]
		}
		return stem
	}
	return word
}

// Synonyms returns a filter that keeps each token and appends its configured
// expansions. The map cannot be reconstructed from the filter name, so the
// analyzer name is "custom".
func Synonyms(expansions map[string][]string) TokenFilter {
	normalized := make(map[string][]string, len(expansions))
	for key, values := range expansions {
		normalized[strings.ToLower(key)] = append([]string(nil), values...)
	}
	return synonymFilter{expansions: normalized}
}

type synonymFilter struct{ expansions map[string][]string }

func (f synonymFilter) Name() string { return analyzerCustom }

func (f synonymFilter) Apply(tokens []string) []string {
	out := make([]string, 0, len(tokens))
	for _, token := range tokens {
		out = append(out, token)
		if values, ok := f.expansions[token]; ok {
			out = append(out, values...)
		}
	}
	return out
}

// sortTokens is a helper for deterministic tests and callers that need a set.
func sortTokens(tokens []string) []string {
	out := append([]string(nil), tokens...)
	sort.Strings(out)
	return out
}
