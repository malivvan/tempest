package tempest

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type exportTraceDoc struct {
	ID   string `db:"id"`
	Name string
}

func openExportTraceStore(t *testing.T, trace uint16) *Store {
	t.Helper()
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "export.db"), 0o600, &Options{
		Password:   "export-password",
		Plaintext:  true,
		KDFTime:    FastKDFTime,
		KDFMemory:  FastKDFMemory,
		KDFThreads: FastKDFThreads,
		Trace:      trace,
		NoTrace:    trace == TraceNone,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func exportKinds(t *testing.T, raw []byte) map[string]int {
	t.Helper()
	kinds := map[string]int{}
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		if len(line) == 0 {
			continue
		}
		var rec exportRecord
		require.NoError(t, json.Unmarshal(line, &rec))
		kinds[rec.Kind]++
	}
	return kinds
}

func TestExportSelectiveStoresAndTrace(t *testing.T) {
	ctx := context.Background()
	src := openExportTraceStore(t, TraceRecord)
	require.NoError(t, src.Record(nil).Save(ctx, &exportTraceDoc{ID: "a", Name: "alice"}))
	fsys, err := src.Fstree(nil).Open("files")
	require.NoError(t, err)
	file, err := fsys.Create("/note")
	require.NoError(t, err)
	_, err = file.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, file.Close())

	var all bytes.Buffer
	_, err = Export(ctx, src, &all, ExportOptions{
		RecordTypes:  []any{&exportTraceDoc{}},
		IncludeTrace: true,
	})
	require.NoError(t, err)
	kinds := exportKinds(t, all.Bytes())
	require.Positive(t, kinds["db.record"])
	require.Positive(t, kinds["fs.fstree"])
	require.Positive(t, kinds["ledger.event"])

	var onlyRecord bytes.Buffer
	_, err = Export(ctx, src, &onlyRecord, ExportOptions{
		RecordTypes: []any{&exportTraceDoc{}},
		Stores:      []string{"record"},
	})
	require.NoError(t, err)
	kinds = exportKinds(t, onlyRecord.Bytes())
	require.Positive(t, kinds["db.record"])
	require.Zero(t, kinds["fs.fstree"])
	require.Zero(t, kinds["ledger.event"])

	dest := openExportTraceStore(t, TraceRecord)
	summary, err := Import(ctx, dest, bytes.NewReader(all.Bytes()), ImportOptions{
		RecordTypes: []any{&exportTraceDoc{}},
	})
	require.NoError(t, err)
	require.Positive(t, summary.Records)
	var got exportTraceDoc
	require.NoError(t, dest.Record(nil).One(ctx, "ID", "a", &got))
	require.Equal(t, "alice", got.Name)

	result, err := dest.VerifyTrace()
	require.NoError(t, err)
	require.Positive(t, result.Count)

	fsys2, err := dest.Fstree(nil).Open("files")
	require.NoError(t, err)
	data, err := fsys2.ReadFile("/note")
	require.NoError(t, err)
	require.Equal(t, "hello", string(data))
}

func TestImportTraceRequiresDestinationTracing(t *testing.T) {
	ctx := context.Background()
	src := openExportTraceStore(t, TraceRecord)
	require.NoError(t, src.Record(nil).Save(ctx, &exportTraceDoc{ID: "a"}))
	var buf bytes.Buffer
	_, err := Export(ctx, src, &buf, ExportOptions{
		RecordTypes:  []any{&exportTraceDoc{}},
		Stores:       []string{"record"},
		IncludeTrace: true,
	})
	require.NoError(t, err)

	dest := openExportTraceStore(t, TraceNone)
	_, err = Import(ctx, dest, bytes.NewReader(buf.Bytes()), ImportOptions{
		RecordTypes: []any{&exportTraceDoc{}},
	})
	require.ErrorIs(t, err, ErrInvalidOptions)
}

func TestExportImportSelectiveDocumentation(t *testing.T) {
	// The export header records the container version and every line is JSON.
	ctx := context.Background()
	src := openExportTraceStore(t, TraceNone)
	var buf bytes.Buffer
	_, err := Export(ctx, src, &buf, ExportOptions{})
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	require.GreaterOrEqual(t, len(lines), 2)
}
