package search

import (
	"context"
	"errors"
	"github.com/malivvan/tempest/internal"
	binco "github.com/malivvan/tempest/internal/binco"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func englishAnalyzer() Analyzer {
	return NewAnalyzer(Words(), Stopwords("en"), Stemmer("en"))
}

func TestStemmerCollapsesForms(t *testing.T) {
	stemmer := Stemmer("en")
	for _, form := range []string{"running", "runs", "ran"} {
		if got := stemmer.Apply([]string{form}); len(got) != 1 || got[0] != "run" {
			t.Fatalf("Stemmer(%q) = %v, want [run]", form, got)
		}
	}
	if got := stemmer.Apply([]string{"stopped"}); got[0] != "stop" {
		t.Fatalf("Stemmer(stopped) = %v, want [stop]", got)
	}
	if got := stemmer.Apply([]string{"dogs"}); got[0] != "dog" {
		t.Fatalf("Stemmer(dogs) = %v, want [dog]", got)
	}
	if got := stemmer.Apply([]string{"golang"}); got[0] != "golang" {
		t.Fatalf("Stemmer(golang) = %v, want [golang]", got)
	}

	s, _ := testStore(t, Config{})
	idx, err := s.Open("docs", Config{Analyzer: NewAnalyzer(Words(), Stemmer("en"))})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	if err := idx.Upsert(ctx, "d1", "The runner was running all day"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	for _, query := range []string{"ran", "runs", "running"} {
		hits, err := idx.Search(ctx, query, 10)
		if err != nil {
			t.Fatalf("Search(%q): %v", query, err)
		}
		if len(hits) != 1 || hits[0].ID != "d1" {
			t.Fatalf("Search(%q) = %v, want d1", query, hits)
		}
	}
	// The stemmed form is what was persisted, not the source word.
	terms, err := idx.Terms(ctx)
	if err != nil {
		t.Fatalf("Terms: %v", err)
	}
	for _, term := range terms {
		if term.Term == "running" {
			t.Fatalf("index kept the unstemmed term: %v", terms)
		}
	}
}

func TestStopwordsAbsent(t *testing.T) {
	analyzer := NewAnalyzer(Words(), Stopwords("en"))
	got := analyzer.Analyze("The quick brown fox and the lazy dog")
	for _, token := range got {
		if token == "the" || token == "and" {
			t.Fatalf("analyzer kept a stopword: %v", got)
		}
	}
	if strings.Join(got, "|") != "quick|brown|fox|lazy|dog" {
		t.Fatalf("Analyze = %v", got)
	}

	s, _ := testStore(t, Config{})
	idx, err := s.Open("docs", Config{Analyzer: analyzer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	if err := idx.Upsert(ctx, "d1", "the and of"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	docs, err := idx.Docs(ctx)
	if err != nil {
		t.Fatalf("Docs: %v", err)
	}
	if len(docs) != 1 || docs[0].Length != 0 || len(docs[0].TF) != 0 {
		t.Fatalf("stopword-only document indexed terms: %+v", docs)
	}
	hits, err := idx.Search(ctx, "the", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 0 {
		t.Fatalf("Search(the) = %v, want no hits", hits)
	}
}

func TestSynonymsExpand(t *testing.T) {
	analyzer := NewAnalyzer(Words(), Synonyms(map[string][]string{"car": {"automobile", "vehicle"}}))
	got := analyzer.Analyze("car")
	if strings.Join(got, "|") != "car|automobile|vehicle" {
		t.Fatalf("Analyze(car) = %v", got)
	}

	s, _ := testStore(t, Config{})
	idx, err := s.Open("docs", Config{Analyzer: analyzer})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	ctx := context.Background()
	if err := idx.Upsert(ctx, "d1", "a red automobile"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	hits, err := idx.Search(ctx, "car", 10)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 || hits[0].ID != "d1" {
		t.Fatalf("Search(car) = %v, want d1", hits)
	}
	// A synonym analyzer cannot be rebuilt from its name.
	if name := analyzer.Name(); name != analyzerCustom {
		t.Fatalf("Synonyms analyzer name = %q, want %q", name, analyzerCustom)
	}
}

func TestAnalyzerChangeFailsClosedAndReindex(t *testing.T) {
	s, bdb := testStore(t, Config{})
	ctx := context.Background()
	idx, err := s.Open("docs", Config{StoreText: true})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	for id, text := range map[string]string{
		"d1": "the runner was running",
		"d2": "dogs running fast",
	} {
		if err := idx.Upsert(ctx, id, text); err != nil {
			t.Fatalf("Upsert(%s): %v", id, err)
		}
	}

	// A different analyzer must not silently reuse the existing terms.
	if _, err := s.Open("docs", Config{Analyzer: englishAnalyzer()}); !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("Open with changed analyzer = %v, want ErrInvalidConfig", err)
	}
	changed, err := s.Open("docs", Config{Analyzer: englishAnalyzer(), AllowAnalyzerChange: true})
	if err != nil {
		t.Fatalf("Open with AllowAnalyzerChange: %v", err)
	}
	// Before the rebuild the old terms are still stored, so the new query term
	// misses; this is exactly why the change is gated.
	if hits, err := changed.Search(ctx, "runs", 10); err != nil {
		t.Fatalf("Search before reindex: %v", err)
	} else if len(hits) != 0 {
		t.Fatalf("Search(runs) before reindex = %v, want no hits", hits)
	}

	n, err := changed.Reindex(ctx)
	if err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if n != 2 {
		t.Fatalf("Reindex = %d documents, want 2", n)
	}
	for _, query := range []string{"runs", "ran", "run"} {
		hits, err := changed.Search(ctx, query, 10)
		if err != nil {
			t.Fatalf("Search(%q): %v", query, err)
		}
		if len(hits) != 2 {
			t.Fatalf("Search(%q) = %v, want d1 and d2", query, hits)
		}
	}
	// "the" and "was" are stopwords under the new chain.
	if hits, err := changed.Search(ctx, "was", 10); err != nil {
		t.Fatalf("Search(was): %v", err)
	} else if len(hits) != 0 {
		t.Fatalf("Search(was) = %v, want no hits", hits)
	}

	meta, err := changed.Meta(ctx)
	if err != nil {
		t.Fatalf("Meta: %v", err)
	}
	if meta.Analyzer != "words+stopwords:en+stemmer:en" {
		t.Fatalf("Meta.Analyzer = %q", meta.Analyzer)
	}
	if !meta.StoreText {
		t.Fatal("Meta.StoreText = false, want true")
	}
	if meta.TotalLen != 5 {
		// d1 -> runner, run (the/was are stopwords); d2 -> dog, run, fast.
		t.Fatalf("Meta.TotalLen = %d, want 5", meta.TotalLen)
	}
	// Every index is format 1.
	if err := bdb.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(internal.SEARCH)).Bucket([]byte("docs"))
		raw := b.Get([]byte(versionKey))
		var version uint64
		for i := len(raw) - 1; i >= 0; i-- {
			version = version<<8 | uint64(raw[i])
		}
		if version != FormatVersion {
			t.Fatalf("version = %d, want %d", version, FormatVersion)
		}
		return nil
	}); err != nil {
		t.Fatalf("read version: %v", err)
	}

	// Reopening now needs no opt-out and reproduces the persisted analyzer.
	reopened, err := s.Open("docs", Config{})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if hits, err := reopened.Search(ctx, "runs", 10); err != nil {
		t.Fatalf("Search after reopen: %v", err)
	} else if len(hits) != 2 {
		t.Fatalf("Search after reopen = %v, want 2 hits", hits)
	}
}

func TestReindexRequiresRetainedText(t *testing.T) {
	s, _ := testStore(t, Config{})
	ctx := context.Background()
	idx, err := s.Open("docs", Config{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := idx.Upsert(ctx, "d1", "running fast"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	if n, err := idx.Reindex(ctx); !errors.Is(err, ErrTextUnavailable) || n != 0 {
		t.Fatalf("Reindex without retained text = (%d, %v), want ErrTextUnavailable", n, err)
	}
	changed, err := s.Open("docs", Config{Analyzer: englishAnalyzer(), AllowAnalyzerChange: true})
	if err != nil {
		t.Fatalf("Open with AllowAnalyzerChange: %v", err)
	}
	if _, err := changed.Reindex(ctx); !errors.Is(err, ErrTextUnavailable) {
		t.Fatalf("Reindex = %v, want ErrTextUnavailable", err)
	}
	docs, err := changed.Docs(ctx)
	if err != nil {
		t.Fatalf("Docs: %v", err)
	}
	if len(docs) != 1 || docs[0].Text != "" {
		t.Fatalf("Docs = %+v, want an untitled record", docs)
	}
}

func TestDefaultWordsByteIdentical(t *testing.T) {
	s, bdb := testStore(t, Config{})
	ctx := context.Background()

	// A zero Config must keep the default analyzer and its v1 on-disk shape.
	idx, err := s.Open("docs", Config{})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := idx.Upsert(ctx, "d1", "Hello world"); err != nil {
		t.Fatalf("Upsert: %v", err)
	}
	hits, err := idx.Search(ctx, "hello", 10)
	if err != nil || len(hits) != 1 {
		t.Fatalf("Search(hello) = %v, %v", hits, err)
	}

	want, err := binco.Encode(IndexMetaRecordByteCodec, IndexMetaRecord{
		DocCount:  1,
		TotalLen:  2,
		K1:        DefaultK1,
		B:         DefaultB,
		Tokenizer: "words",
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := bdb.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(internal.SEARCH)).Bucket([]byte("docs"))
		if got := string(b.Get([]byte(metaKey))); got != string(want) {
			t.Fatalf("meta = %s, want %s", got, want)
		}
		raw := b.Get([]byte(versionKey))
		var version uint64
		for i := len(raw) - 1; i >= 0; i-- {
			version = version<<8 | uint64(raw[i])
		}
		if version != FormatVersion {
			t.Fatalf("version = %d, want format %d", version, FormatVersion)
		}
		return nil
	}); err != nil {
		t.Fatalf("read records: %v", err)
	}

	docs, err := idx.Docs(ctx)
	if err != nil {
		t.Fatalf("Docs: %v", err)
	}
	if len(docs) != 1 || docs[0].Text != "" {
		t.Fatalf("default index retained text: %+v", docs)
	}
	if n, err := idx.Reindex(ctx); !errors.Is(err, ErrTextUnavailable) || n != 0 {
		t.Fatalf("Reindex = (%d, %v), want ErrTextUnavailable", n, err)
	}
}
