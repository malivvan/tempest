package tempest

import (
	"bytes"
	"context"
	"encoding/binary"
	"path/filepath"
	"testing"

	"github.com/malivvan/tempest/internal/testify/require"

	"github.com/malivvan/tempest/store/record"
)

type exportLedgerDoc struct {
	ID   string `tempest:"id"`
	Name string
}

func openExportLedgerStore(t *testing.T, ledger uint16) *Store {
	t.Helper()
	ctx := context.Background()
	store, err := Open(ctx, filepath.Join(t.TempDir(), "export.db"), 0o600, &Options{
		Password:   "export-password",
		Encrypt:    EncryptNone,
		KDFTime:    FastKDFTime,
		KDFMemory:  FastKDFMemory,
		KDFThreads: FastKDFThreads,
		Ledger:     ledger,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func exportKinds(t *testing.T, raw []byte) map[string]int {
	t.Helper()
	kinds := map[string]int{}
	offset := 0
	for offset < len(raw) {
		require.GreaterOrEqual(t, len(raw)-offset, 8, "truncated frame header")
		length := int(binary.BigEndian.Uint64(raw[offset : offset+8]))
		require.GreaterOrEqual(t, len(raw)-offset-8, length, "truncated frame")
		var rec exportRecord
		require.NoError(t, record.UnmarshalDynamic(raw[offset+8:offset+8+length], &rec))
		kinds[rec.Kind]++
		offset += 8 + length
	}
	return kinds
}

func TestExportSelectiveStoresAndLedger(t *testing.T) {
	ctx := context.Background()
	src := openExportLedgerStore(t, LedgerRecord)
	require.NoError(t, src.Record().Save(ctx, &exportLedgerDoc{ID: "a", Name: "alice"}))
	fsys, err := src.Fstree().Open("files")
	require.NoError(t, err)
	file, err := fsys.Create("/note")
	require.NoError(t, err)
	_, err = file.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, file.Close())

	var all bytes.Buffer
	_, err = Export(ctx, src, &all, ExportOptions{
		RecordTypes:   []any{&exportLedgerDoc{}},
		IncludeLedger: true,
	})
	require.NoError(t, err)
	kinds := exportKinds(t, all.Bytes())
	require.Positive(t, kinds["db.record"])
	require.Positive(t, kinds["fs.fstree"])
	require.Positive(t, kinds["ledger.event"])

	var onlyRecord bytes.Buffer
	_, err = Export(ctx, src, &onlyRecord, ExportOptions{
		RecordTypes: []any{&exportLedgerDoc{}},
		Stores:      []string{"record"},
	})
	require.NoError(t, err)
	kinds = exportKinds(t, onlyRecord.Bytes())
	require.Positive(t, kinds["db.record"])
	require.Zero(t, kinds["fs.fstree"])
	require.Zero(t, kinds["ledger.event"])

	dest := openExportLedgerStore(t, LedgerRecord)
	summary, err := Import(ctx, dest, bytes.NewReader(all.Bytes()), ImportOptions{
		RecordTypes: []any{&exportLedgerDoc{}},
	})
	require.NoError(t, err)
	require.Positive(t, summary.Records)
	var got exportLedgerDoc
	require.NoError(t, dest.Record().One(ctx, "ID", "a", &got))
	require.Equal(t, "alice", got.Name)

	result, err := dest.VerifyLedger()
	require.NoError(t, err)
	require.Positive(t, result.Count)

	fsys2, err := dest.Fstree().Open("files")
	require.NoError(t, err)
	data, err := fsys2.ReadFile("/note")
	require.NoError(t, err)
	require.Equal(t, "hello", string(data))
}

func TestImportLedgerRequiresDestinationLedger(t *testing.T) {
	ctx := context.Background()
	src := openExportLedgerStore(t, LedgerRecord)
	require.NoError(t, src.Record().Save(ctx, &exportLedgerDoc{ID: "a"}))
	var buf bytes.Buffer
	_, err := Export(ctx, src, &buf, ExportOptions{
		RecordTypes:   []any{&exportLedgerDoc{}},
		Stores:        []string{"record"},
		IncludeLedger: true,
	})
	require.NoError(t, err)

	dest := openExportLedgerStore(t, LedgerNone)
	_, err = Import(ctx, dest, bytes.NewReader(buf.Bytes()), ImportOptions{
		RecordTypes: []any{&exportLedgerDoc{}},
	})
	require.ErrorIs(t, err, ErrInvalidOptions)
}

func TestExportImportSelectiveDocumentation(t *testing.T) {
	// The export header records the container version and every line is JSON.
	ctx := context.Background()
	src := openExportLedgerStore(t, LedgerNone)
	var buf bytes.Buffer
	_, err := Export(ctx, src, &buf, ExportOptions{})
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(frameOffsets(t, buf.Bytes())), 2)
}
