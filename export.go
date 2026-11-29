package tempest

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"math"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"sort"
	"time"

	eventstore "github.com/malivvan/tempest/store/events"
	"github.com/malivvan/tempest/store/fstree"
	"github.com/malivvan/tempest/store/graphs"
	"github.com/malivvan/tempest/store/ledger"
	"github.com/malivvan/tempest/store/record"
	"github.com/malivvan/tempest/store/search"
	"github.com/malivvan/tempest/store/series"
	"github.com/malivvan/tempest/store/vector"
)

// Export format constants. The container is a sequence of length-prefixed
// frames: an 8-byte big-endian length followed by one dynamically encoded
// exportRecord. The header, records and footer are all frames, and the footer
// carries the record count and a SHA-256 checksum of the frame bytes.
const (
	exportFormat  = "tempest-export"
	exportVersion = 2

	// exportBatch bounds how many time-series or vector points share one
	// record, so lines and progress callbacks stay at a useful granularity.
	exportBatch = 500
)

// encodeExportFrame renders one export record as a length-prefixed frame.
func encodeExportFrame(rec exportRecord) ([]byte, error) {
	payload, err := record.MarshalDynamic(rec)
	if err != nil {
		return nil, err
	}
	frame := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint64(frame[:8], uint64(len(payload)))
	copy(frame[8:], payload)
	return frame, nil
}

// Record kinds written by Export and accepted by Import.
const (
	exportKindHeader        = "header"
	exportKindFooter        = "footer"
	exportKindSectionBegin  = "section.begin"
	exportKindSectionEnd    = "section.end"
	exportKindDBRecord      = "db.record"
	exportKindFSDir         = "fs.dir"
	exportKindFSFile        = "fs.fstree"
	exportKindFSSymlink     = "fs.symlink"
	exportKindTSPoints      = "ts.points"
	exportKindTSLabels      = "ts.labels"
	exportKindTSRetention   = "ts.retention"
	exportKindVecCollection = "vec.collection"
	exportKindVecPoints     = "vec.points"

	exportKindSearchIndex   = "fts.index"
	exportKindSearchDocs    = "fts.docs"
	exportKindSearchTerms   = "fts.terms"
	exportKindGraphDocument = "graph.document"
	exportKindObject        = "object.put"
	exportKindLedgerEvent   = "ledger.event"
	exportKindEventEntry    = "events.entry"
)

// Errors returned by Export and Import.
var (
	// ErrExportFormat reports a stream that is not a tempest export: a bad
	// header, an unknown record kind, or an unexpected ordering.
	ErrExportFormat = errors.New("tempest: unrecognized export format")

	// ErrExportVersion reports an export written by an incompatible version.
	ErrExportVersion = errors.New("tempest: unsupported export version")

	// ErrExportChecksum reports a checksum mismatch: the container was modified
	// after it was written.
	ErrExportChecksum = errors.New("tempest: export checksum mismatch")

	// ErrExportTruncated reports a stream that ended before its footer.
	ErrExportTruncated = errors.New("tempest: export is truncated")
)

// Progress describes how far an export or import has advanced.
type Progress struct {
	// Section is the record kind being processed, for example "fs.fstree".
	Section string
	// Records is the number of records processed so far, including this one.
	Records int64
	// Bytes is the number of payload bytes read or written so far (header and
	// records, excluding the footer).
	Bytes int64
}

// ExportOptions controls Export.
type ExportOptions struct {
	// RecordTypes lists the db record types to export. Each value is a pointer
	// to (or a value of) a struct mapped with the db store's tags; every record
	// of that type is written. Other db buckets, including raw key/value
	// buckets, are not exported.
	RecordTypes []any

	// Stores limits the export to the named stores: "record", "fstree",
	// "series", "vector", "search", "graphs", "object". Empty exports all of
	// them. The ledger log is selected separately with IncludeLedger.
	Stores []string

	// IncludeLedger exports the ledger's retained events. The destination must
	// have ledger enabled to import them; events are re-signed there, so the
	// chain is preserved logically but not byte-for-byte.
	IncludeLedger bool

	// Selector, when non-nil, filters individual records by their kind and
	// stable id (a record key, file path, series name, point id, document id,
	// object key or event hash). A false result skips the record.
	Selector func(kind, id string) bool

	// Resume continues a previous container written by ExportFile to the same
	// path: the sections it completed are copied verbatim and skipped, and only
	// the missing ones are written. Export itself ignores it, because a writer
	// cannot be rewound.
	Resume bool

	// Progress, when non-nil, is called after each record is written.
	Progress func(Progress)
}

// wants reports whether a store section is selected.
func (o ExportOptions) wants(store string) bool {
	if len(o.Stores) == 0 {
		return true
	}
	for _, name := range o.Stores {
		if name == store {
			return true
		}
	}
	return false
}

// ExportSummary describes a completed export.
type ExportSummary struct {
	// Records is the number of records, excluding the header and footer.
	Records int64
	// Bytes is the total size of the container.
	Bytes int64
	// Checksum is the hex-encoded SHA-256 of the payload (header and records).
	Checksum string
}

// exportSection is one completed section of the container: its name,
// the number of records it carried and the SHA-256 of those record lines. A
// resumed export skips a section whose manifest entry is present, and an import
// verifies each section before its records are applied.
type exportSection struct {
	Name     string `json:"name"`
	Records  int64  `json:"records"`
	Checksum string `json:"sha256"`
}

// exportRecord is the wire form of one line. Header and footer use the first
// fields; a record kind uses the fields relevant to it.
type exportRecord struct {
	Kind      string             `json:"kind"`
	Format    string             `json:"format,omitempty"`
	Version   int                `json:"version,omitempty"`
	Flags     uint16             `json:"flags,omitempty"`
	Records   int64              `json:"records,omitempty"`
	Checksum  string             `json:"sha256,omitempty"`
	Section   string             `json:"section,omitempty"`
	ExportID  string             `json:"export_id,omitempty"`
	Sections  []exportSection    `json:"sections,omitempty"`
	Container string             `json:"container,omitempty"`
	Type      string             `json:"record_type,omitempty"`
	Path      string             `json:"path,omitempty"`
	Link      string             `json:"link,omitempty"`
	Mode      uint32             `json:"mode,omitempty"`
	Atime     time.Time          `json:"atime,omitempty"`
	Mtime     time.Time          `json:"mtime,omitempty"`
	Data      []byte             `json:"data,omitempty"`
	Labels    map[string]string  `json:"labels,omitempty"`
	MaxAge    int64              `json:"max_age,omitempty"`
	MaxPoints int                `json:"max_points,omitempty"`
	Points    []series.Point     `json:"points,omitempty"`
	VectorLen int                `json:"vector_len,omitempty"`
	Metric    string             `json:"metric,omitempty"`
	UseHNSW   bool               `json:"use_hnsw,omitempty"`
	HNSW      *vector.HNSWParams `json:"hnsw,omitempty"`
	Vectors   []byte             `json:"vectors,omitempty"`

	// Search (fts.*) records.
	Name      string             `json:"name,omitempty"`
	K1        float64            `json:"k1,omitempty"`
	B         float64            `json:"b,omitempty"`
	Tokenizer string             `json:"tokenizer,omitempty"`
	Analyzer  string             `json:"analyzer,omitempty"`
	StoreText bool               `json:"store_text,omitempty"`
	Positions bool               `json:"positions,omitempty"`
	DocCount  int64              `json:"doc_count,omitempty"`
	TotalLen  int64              `json:"total_len,omitempty"`
	Docs      []search.DocEntry  `json:"docs,omitempty"`
	Terms     []search.TermEntry `json:"terms,omitempty"`

	// Graph (graph.document) records.
	Nodes []*graphs.Node `json:"nodes,omitempty"`
	Edges []*graphs.Edge `json:"edges,omitempty"`

	// Object (object.put) records.
	Bucket string `json:"bucket,omitempty"`
	Key    string `json:"key,omitempty"`
	ETag   string `json:"etag,omitempty"`

	// Ledger (ledger.event) records.
	Event *ledger.Event `json:"event,omitempty"`
}

// countingWriter counts the bytes that reach the destination.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// Export writes a versioned, checksummed logical snapshot of every store to w.
//
// Unlike Backup, which copies the database fstree byte for byte, Export writes
// logical records: the db records of the supplied types, every named fstree
// system's tree, every time series and every vector collection. Import applies
// those records to another store, so the container can migrate between
// encryption modes and between on-disk formats. Each record is a
// length-prefixed binco frame; the footer carries the record count and a SHA-256
// checksum of the frame bytes.
//
// Buffered vector points are flushed first, so points the store accepted but
// did not yet write are included. db records are encoded with the source
// store's registered serializers, so a type that cannot be encoded fails the
// export. File ownership is
// not exported: the portable FileInfo surface has no owner, and permissions are
// advisory on virtual backends.
func Export(ctx context.Context, src *Store, w io.Writer, opts ExportOptions) (ExportSummary, error) {
	if w == nil {
		return ExportSummary{}, fmt.Errorf("%w: writer is required", ErrInvalidOptions)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ExportSummary{}, err
	}
	if src == nil {
		return ExportSummary{}, ErrClosed
	}

	// Read the flags before taking the store lock: Flags takes the same lock,
	// and a waiting writer would make a nested read lock deadlock.
	flags := src.Flags()

	src.mu.RLock()
	defer src.mu.RUnlock()
	if src.bs == nil {
		return ExportSummary{}, ErrClosed
	}
	if src.vector != nil {
		if err := src.vector.Flush(); err != nil && !errors.Is(err, vector.ErrClosed) {
			return ExportSummary{}, fmt.Errorf("tempest: export: flush vec store: %w", err)
		}
	}

	counted := &countingWriter{w: w}
	buffered := bufio.NewWriter(counted)
	hasher := sha256.New()
	e := &exporter{
		ctx:     ctx,
		src:     src,
		out:     buffered,
		payload: io.MultiWriter(buffered, hasher),
		hasher:  hasher,
		opts:    opts,
	}
	if err := e.run(flags); err != nil {
		return ExportSummary{}, err
	}
	if err := buffered.Flush(); err != nil {
		return ExportSummary{}, fmt.Errorf("tempest: export: write: %w", err)
	}
	return e.exportSummary(counted.n), nil
}

// exportSections is the section order of a container. A resumed export skips
// the sections whose manifest entry is already complete.
func (e *exporter) exportSections() []struct {
	name string
	fn   func() error
} {
	return []struct {
		name string
		fn   func() error
	}{
		{"record", e.exportDB},
		{"fstree", e.exportFS},
		{"series", e.exportTS},
		{"vector", e.exportVec},
		{"search", e.exportSearch},
		{"graphs", e.exportGraphs},
		{"object", e.exportObjects},
		{"ledger", e.exportLedger},
		{"events", e.exportEvents},
	}
}

// run writes the container: header, one framed section per selected store, and
// the footer that carries the manifest and the payload checksum.
func (e *exporter) run(flags uint16) error {
	if !e.skipHeader {
		if err := e.writeHeader(flags); err != nil {
			return err
		}
	}
	for _, section := range e.exportSections() {
		if section.name == "ledger" {
			if !e.opts.IncludeLedger {
				continue
			}
		} else if !e.opts.wants(section.name) {
			continue
		}
		if e.skip[section.name] {
			continue
		}
		if err := e.beginSection(section.name); err != nil {
			return err
		}
		if err := section.fn(); err != nil {
			return err
		}
		if err := e.endSection(); err != nil {
			return err
		}
	}

	e.sum = hex.EncodeToString(e.hasher.Sum(nil))
	footer, err := encodeExportFrame(exportRecord{
		Kind:     exportKindFooter,
		Records:  e.records + e.baseRecords,
		Checksum: e.sum,
		Sections: e.sections,
	})
	if err != nil {
		return fmt.Errorf("tempest: export: encode footer: %w", err)
	}
	if _, err := e.out.Write(footer); err != nil {
		return fmt.Errorf("tempest: export: write footer: %w", err)
	}
	return nil
}

// exportSummary reports the finished container.
func (e *exporter) exportSummary(bytes int64) ExportSummary {
	return ExportSummary{Records: e.records + e.baseRecords, Bytes: bytes, Checksum: e.sum}
}

// exporter carries the state of one Export.
type exporter struct {
	ctx     context.Context
	src     *Store
	out     *bufio.Writer
	payload io.Writer
	hasher  hash.Hash
	opts    ExportOptions
	records int64
	bytes   int64

	// exportID identifies the container across resumes.
	exportID string
	// skipHeader is set when the payload starts with a resumed container's
	// header, which is copied forward rather than rewritten.
	skipHeader bool
	// baseRecords is the number of records the copied prefix already holds, so
	// the footer and the summary report the whole container.
	baseRecords int64
	// skip names the sections a resumed export may not rewrite.
	skip map[string]bool
	// section is the open section, with its own record hash and count.
	section        string
	sectionHash    hash.Hash
	sectionRecords int64
	sections       []exportSection
	// sum is the payload checksum written to the footer.
	sum string
}

func (e *exporter) writeHeader(flags uint16) error {
	line, err := encodeExportFrame(exportRecord{
		Kind:     exportKindHeader,
		Format:   exportFormat,
		Version:  exportVersion,
		Flags:    flags,
		ExportID: e.exportID,
	})
	if err != nil {
		return fmt.Errorf("tempest: export: encode header: %w", err)
	}
	if _, err := e.payload.Write(line); err != nil {
		return fmt.Errorf("tempest: export: write header: %w", err)
	}
	e.bytes += int64(len(line))
	return nil
}

// writeFraming writes a container line that is not a store record: it takes
// part in the payload checksum and the byte count but not in the record count
// or the open section's checksum.
func (e *exporter) writeFraming(rec exportRecord) error {
	if err := e.ctx.Err(); err != nil {
		return err
	}
	line, err := encodeExportFrame(rec)
	if err != nil {
		return fmt.Errorf("tempest: export: encode %s record: %w", rec.Kind, err)
	}
	if _, err := e.payload.Write(line); err != nil {
		return fmt.Errorf("tempest: export: write: %w", err)
	}
	e.bytes += int64(len(line))
	return nil
}

// beginSection opens a section and starts its record hash.
func (e *exporter) beginSection(name string) error {
	if err := e.writeFraming(exportRecord{Kind: exportKindSectionBegin, Section: name}); err != nil {
		return err
	}
	e.section = name
	e.sectionHash = sha256.New()
	e.sectionRecords = 0
	return nil
}

// endSection closes the open section, records its manifest entry and writes the
// closing frame.
func (e *exporter) endSection() error {
	if e.section == "" {
		return nil
	}
	entry := exportSection{
		Name:     e.section,
		Records:  e.sectionRecords,
		Checksum: hex.EncodeToString(e.sectionHash.Sum(nil)),
	}
	rec := exportRecord{
		Kind:     exportKindSectionEnd,
		Section:  entry.Name,
		Records:  entry.Records,
		Checksum: entry.Checksum,
	}
	e.sections = append(e.sections, entry)
	e.section = ""
	e.sectionHash = nil
	e.sectionRecords = 0
	return e.writeFraming(rec)
}

// recordID is the stable identifier a Selector sees for a record.
func recordID(rec exportRecord) string {
	switch rec.Kind {
	case exportKindDBRecord:
		return rec.Type
	case exportKindFSDir, exportKindFSFile, exportKindFSSymlink:
		return rec.Path
	case exportKindTSPoints, exportKindTSLabels, exportKindTSRetention:
		if rec.Container != "" {
			return rec.Container
		}
		return rec.Name
	case exportKindVecCollection, exportKindVecPoints:
		if rec.Container != "" {
			return rec.Container
		}
		return rec.Name
	case exportKindSearchIndex, exportKindSearchDocs, exportKindSearchTerms:
		return rec.Name
	case exportKindGraphDocument:
		return rec.Name
	case exportKindObject:
		if rec.Bucket == "" {
			return rec.Key
		}
		return rec.Bucket + "/" + rec.Key
	case exportKindEventEntry:
		if rec.Key == "" {
			return rec.Container
		}
		return rec.Container + "/" + rec.Key
	case exportKindLedgerEvent:
		if rec.Event != nil {
			return rec.Event.Entity
		}
	}
	return ""
}

// newExportID returns a random identifier that ties a resumed container to the
// run that started it.
func newExportID() (string, error) {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("tempest: export: export id: %w", err)
	}
	return hex.EncodeToString(buf[:]), nil
}

func (e *exporter) writeRecord(rec exportRecord) error {
	if err := e.ctx.Err(); err != nil {
		return err
	}
	if e.opts.Selector != nil && !e.opts.Selector(rec.Kind, recordID(rec)) {
		return nil
	}
	line, err := encodeExportFrame(rec)
	if err != nil {
		return fmt.Errorf("tempest: export: encode %s record: %w", rec.Kind, err)
	}
	if _, err := e.payload.Write(line); err != nil {
		return fmt.Errorf("tempest: export: write: %w", err)
	}
	if e.sectionHash != nil {
		e.sectionHash.Write(line)
		e.sectionRecords++
	}
	e.records++
	e.bytes += int64(len(line))
	if e.opts.Progress != nil {
		e.opts.Progress(Progress{Section: rec.Kind, Records: e.records, Bytes: e.bytes})
	}
	return nil
}

// recordType validates a record sample and returns its struct type.
func recordType(sample any) (reflect.Type, error) {
	if sample == nil {
		return nil, fmt.Errorf("%w: record type is required", ErrInvalidOptions)
	}
	t := reflect.TypeOf(sample)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil, fmt.Errorf("%w: record type %s is not a struct", ErrInvalidOptions, t)
	}
	return t, nil
}

func (e *exporter) exportLedger() error {
	if e.src.ledger == nil {
		return nil
	}
	events, err := ledger.QueryEvents(e.ctx, e.src.bs, ledger.EventFilter{}, 0)
	if err != nil {
		if errors.Is(err, ledger.ErrNoLog) {
			return nil
		}
		return fmt.Errorf("tempest: export ledger: %w", err)
	}
	for i := range events {
		event := events[i]
		if err := e.writeRecord(exportRecord{Kind: exportKindLedgerEvent, Event: &event}); err != nil {
			return err
		}
	}
	return nil
}

func (e *exporter) exportDB() error {
	for _, sample := range e.opts.RecordTypes {
		t, err := recordType(sample)
		if err != nil {
			return err
		}
		records := reflect.New(reflect.SliceOf(reflect.PointerTo(t)))
		if err := e.src.Record().Select().Find(e.ctx, records.Interface()); err != nil && !errors.Is(err, record.ErrNotFound) {
			return fmt.Errorf("tempest: export db %s: %w", t, err)
		}
		slice := records.Elem()
		for i := 0; i < slice.Len(); i++ {
			if err := e.ctx.Err(); err != nil {
				return err
			}
			data, err := e.src.Record().Serializers().Marshal(slice.Index(i).Interface())
			if err != nil {
				return fmt.Errorf("tempest: export db record %s: %w", t, err)
			}
			if err := e.writeRecord(exportRecord{Kind: exportKindDBRecord, Type: t.String(), Data: data}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *exporter) exportFS() error {
	names, err := e.src.Fstree().FileSystems()
	if err != nil {
		return fmt.Errorf("tempest: export fs: %w", err)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := e.ctx.Err(); err != nil {
			return err
		}
		vfs, err := e.src.Fstree().Open(name)
		if err != nil {
			return fmt.Errorf("tempest: export fs %q: %w", name, err)
		}
		if err := e.exportFSTree(name, vfs, "/"); err != nil {
			return err
		}
	}
	return nil
}

func (e *exporter) exportFSTree(container string, vfs *fstree.FS, dir string) error {
	entries, err := vfs.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("tempest: export fs %q %s: %w", container, dir, err)
	}
	for _, entry := range entries {
		if err := e.ctx.Err(); err != nil {
			return err
		}
		p := path.Join(dir, entry.Name())
		info, err := vfs.Lstat(p)
		if err != nil {
			return fmt.Errorf("tempest: export fs %q %s: %w", container, p, err)
		}
		mtime := info.ModTime()
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := vfs.Readlink(p)
			if err != nil {
				return fmt.Errorf("tempest: export fs %q %s: %w", container, p, err)
			}
			if err := e.writeRecord(exportRecord{Kind: exportKindFSSymlink, Container: container, Path: p, Link: target}); err != nil {
				return err
			}
		case info.IsDir():
			if err := e.writeRecord(exportRecord{
				Kind:      exportKindFSDir,
				Container: container,
				Path:      p,
				Mode:      uint32(info.Mode()),
				Atime:     mtime,
				Mtime:     mtime,
			}); err != nil {
				return err
			}
			if err := e.exportFSTree(container, vfs, p); err != nil {
				return err
			}
		default:
			data, err := vfs.ReadFile(p)
			if err != nil {
				return fmt.Errorf("tempest: export fs %q %s: %w", container, p, err)
			}
			if err := e.writeRecord(exportRecord{
				Kind:      exportKindFSFile,
				Container: container,
				Path:      p,
				Mode:      uint32(info.Mode()),
				Atime:     mtime,
				Mtime:     mtime,
				Data:      data,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *exporter) exportTS() error {
	seriesInfos, err := e.src.Series().ListSeries(e.ctx)
	if err != nil {
		return fmt.Errorf("tempest: export ts: %w", err)
	}
	for _, info := range seriesInfos {
		if err := e.ctx.Err(); err != nil {
			return err
		}
		ser := e.src.Series().Series(info.Name)
		var batch []series.Point
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			err := e.writeRecord(exportRecord{Kind: exportKindTSPoints, Container: info.Name, Points: batch})
			batch = nil
			return err
		}
		err := ser.RangeEach(e.ctx, math.MinInt64, math.MaxInt64, func(p series.Point) error {
			batch = append(batch, p)
			if len(batch) >= exportBatch {
				return flush()
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("tempest: export series %q: %w", info.Name, err)
		}
		if err := flush(); err != nil {
			return err
		}
		// Points precede metadata so an import applies retention only after the
		// exported points are present.
		if len(info.Labels) > 0 {
			if err := e.writeRecord(exportRecord{Kind: exportKindTSLabels, Container: info.Name, Labels: info.Labels}); err != nil {
				return err
			}
		}
		if info.Retention.MaxAge != 0 || info.Retention.MaxPoints != 0 {
			if err := e.writeRecord(exportRecord{
				Kind:      exportKindTSRetention,
				Container: info.Name,
				MaxAge:    int64(info.Retention.MaxAge),
				MaxPoints: info.Retention.MaxPoints,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *exporter) exportVec() error {
	names, err := e.src.Vector().ListCollections()
	if err != nil {
		return fmt.Errorf("tempest: export vec: %w", err)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := e.ctx.Err(); err != nil {
			return err
		}
		meta, err := e.src.Vector().LoadCollectionMeta(name)
		if err != nil {
			return fmt.Errorf("tempest: export collection %q: %w", name, err)
		}
		if err := e.writeRecord(exportRecord{
			Kind:      exportKindVecCollection,
			Container: name,
			VectorLen: meta.VectorLen,
			Metric:    string(meta.Metric),
			UseHNSW:   meta.UseHNSW,
			HNSW:      &meta.HNSWParams,
		}); err != nil {
			return err
		}

		points, err := e.src.Vector().LoadCollection(name)
		if err != nil {
			return fmt.Errorf("tempest: export collection %q: %w", name, err)
		}
		ids := make([]string, 0, len(points))
		for id := range points {
			ids = append(ids, id)
		}
		sort.Strings(ids)

		var batch []vector.PointStruct
		flush := func() error {
			if len(batch) == 0 {
				return nil
			}
			raw, err := record.MarshalDynamic(batch)
			if err != nil {
				return fmt.Errorf("tempest: export collection %q: %w", name, err)
			}
			batch = nil
			return e.writeRecord(exportRecord{Kind: exportKindVecPoints, Container: name, Vectors: raw})
		}
		for _, id := range ids {
			if err := e.ctx.Err(); err != nil {
				return err
			}
			point := *points[id]
			point.Version = 0 // store-managed; the destination assigns its own
			batch = append(batch, point)
			if len(batch) >= exportBatch {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		if err := flush(); err != nil {
			return err
		}
	}
	return nil
}

// exportSearch writes one fts.index record per index, followed by its documents
// and posting lists in bounded batches. The index record comes first so an
// import can materialize the index before applying its contents.
//
// The document text is exported only when the index retained it
// (Config.StoreText), so a reindexable index stays reindexable after a round
// trip; otherwise search is exported at the postings level.
func (e *exporter) exportSearch() error {
	names, err := e.src.Search().Indexes(e.ctx)
	if err != nil {
		return fmt.Errorf("tempest: export search: %w", err)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := e.ctx.Err(); err != nil {
			return err
		}
		idx, err := e.src.Search().Open(name, search.Config{})
		if err != nil {
			return fmt.Errorf("tempest: export search %q: %w", name, err)
		}
		meta, err := idx.Meta(e.ctx)
		if err != nil {
			return fmt.Errorf("tempest: export search %q: %w", name, err)
		}
		if err := e.writeRecord(exportRecord{
			Kind:      exportKindSearchIndex,
			Name:      name,
			K1:        meta.K1,
			B:         meta.B,
			Tokenizer: meta.Tokenizer,
			Analyzer:  meta.Analyzer,
			StoreText: meta.StoreText,
			Positions: meta.Positions,
			DocCount:  meta.DocCount,
			TotalLen:  meta.TotalLen,
		}); err != nil {
			return err
		}

		docs, err := idx.Docs(e.ctx)
		if err != nil {
			return fmt.Errorf("tempest: export search %q: %w", name, err)
		}
		for start := 0; start < len(docs); start += exportBatch {
			end := start + exportBatch
			if end > len(docs) {
				end = len(docs)
			}
			if err := e.writeRecord(exportRecord{Kind: exportKindSearchDocs, Name: name, Docs: docs[start:end]}); err != nil {
				return err
			}
		}

		terms, err := idx.Terms(e.ctx)
		if err != nil {
			return fmt.Errorf("tempest: export search %q: %w", name, err)
		}
		for start := 0; start < len(terms); start += exportBatch {
			end := start + exportBatch
			if end > len(terms) {
				end = len(terms)
			}
			if err := e.writeRecord(exportRecord{Kind: exportKindSearchTerms, Name: name, Terms: terms[start:end]}); err != nil {
				return err
			}
		}
	}
	return nil
}

// exportGraphs writes one graph.document record per graph. Only the live graph
// is exported; the closed bitemporal version history stays behind in the
// per-store buckets.
func (e *exporter) exportGraphs() error {
	names, err := e.src.Graphs().Names(e.ctx)
	if err != nil {
		return fmt.Errorf("tempest: export graphs: %w", err)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := e.ctx.Err(); err != nil {
			return err
		}
		g, err := e.src.Graphs().Open(name)
		if err != nil {
			return fmt.Errorf("tempest: export graph %q: %w", name, err)
		}
		doc, err := g.ExportDocument(e.ctx)
		if err != nil {
			return fmt.Errorf("tempest: export graph %q: %w", name, err)
		}
		if err := e.writeRecord(exportRecord{
			Kind:  exportKindGraphDocument,
			Name:  name,
			Nodes: doc.Nodes,
			Edges: doc.Edges,
		}); err != nil {
			return err
		}
	}
	return nil
}

// exportObjects writes one object.put record per object, bucket by bucket.
func (e *exporter) exportObjects() error {
	buckets, err := e.src.Objects().Buckets(e.ctx)
	if err != nil {
		return fmt.Errorf("tempest: export objects: %w", err)
	}
	sort.Strings(buckets)
	for _, bucket := range buckets {
		infos, err := e.src.Objects().List(e.ctx, bucket, "")
		if err != nil {
			return fmt.Errorf("tempest: export object bucket %q: %w", bucket, err)
		}
		for _, info := range infos {
			if err := e.ctx.Err(); err != nil {
				return err
			}
			data, err := e.src.Objects().ReadAll(e.ctx, bucket, info.Key)
			if err != nil {
				return fmt.Errorf("tempest: export object %q/%q: %w", bucket, info.Key, err)
			}
			if err := e.writeRecord(exportRecord{
				Kind:   exportKindObject,
				Bucket: bucket,
				Key:    info.Key,
				Data:   data,
				ETag:   info.ETag,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// resumeState is what a previous container already holds.
type resumeState struct {
	// prefix is the byte range that stays valid: header plus every complete
	// section, up to and including its section.end line.
	prefix []byte
	// exportID ties the resumed container to the run that started it.
	exportID string
	// done names the sections whose manifest entry is complete.
	done map[string]bool
	// records is the number of records the kept prefix already holds.
	records int64
	// complete reports a finished container: nothing is left to write.
	complete bool
	// summary is the finished container's summary when complete is set.
	summary ExportSummary
}

// exportMaxFrame bounds one decoded frame, so a corrupt length cannot force an
// unbounded allocation.
const exportMaxFrame = 1 << 30

// errFrameTruncated reports a frame whose declared length is not fully present.
var errFrameTruncated = errors.New("tempest: truncated export frame")

// exportFrameReader reads length-prefixed export frames.
type exportFrameReader struct{ r io.Reader }

// next returns the full frame (length header plus payload) and the payload.
// A clean end of stream is io.EOF; a partial final frame is errFrameTruncated.
func (f *exportFrameReader) next() (frame, payload []byte, err error) {
	var head [8]byte
	n, err := io.ReadFull(f.r, head[:])
	if err != nil {
		if err == io.EOF && n == 0 {
			return nil, nil, io.EOF
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, nil, errFrameTruncated
		}
		return nil, nil, err
	}
	length := binary.BigEndian.Uint64(head[:])
	if length > exportMaxFrame {
		return nil, nil, fmt.Errorf("%w: frame length %d is too large", ErrExportFormat, length)
	}
	payload = make([]byte, int(length))
	if _, err := io.ReadFull(f.r, payload); err != nil {
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, nil, errFrameTruncated
		}
		return nil, nil, err
	}
	frame = make([]byte, 8+len(payload))
	copy(frame, head[:])
	copy(frame[8:], payload)
	return frame, payload, nil
}

// readResumeState parses an existing container far enough to resume it. A
// malformed or tampered file fails instead of being partially trusted, and a
// partial section is dropped: only the bytes up to the last section.end are
// kept.
func readResumeState(r io.Reader) (resumeState, error) {
	state := resumeState{done: map[string]bool{}}
	reader := &exportFrameReader{r: r}
	hasher := sha256.New()
	// complete accumulates the header and every finished section; pending holds
	// the frames since the last section.end, so a partially written section is
	// dropped when the file ends or turns out to be corrupt.
	var (
		complete []byte
		pending  []byte
		total    int64
		seenHead bool
		section  string
		sectionH hash.Hash
		sectionN int64
		records  int64
	)
	for {
		frame, payload, err := reader.next()
		if err == io.EOF {
			break
		}
		if err == errFrameTruncated {
			// A torn trailing frame is the normal shape of an interrupted write.
			break
		}
		if err != nil {
			return resumeState{}, fmt.Errorf("tempest: export resume: read: %w", err)
		}
		total += int64(len(frame))

		var rec exportRecord
		if decErr := record.UnmarshalDynamic(payload, &rec); decErr != nil {
			return resumeState{}, fmt.Errorf("%w: %v", ErrExportFormat, decErr)
		}

		switch rec.Kind {
		case exportKindHeader:
			if seenHead {
				return resumeState{}, fmt.Errorf("%w: duplicate header", ErrExportFormat)
			}
			if rec.Format != exportFormat {
				return resumeState{}, ErrExportFormat
			}
			if rec.Version != exportVersion {
				return resumeState{}, fmt.Errorf("%w: version %d", ErrExportVersion, rec.Version)
			}
			seenHead = true
			state.exportID = rec.ExportID
			hasher.Write(frame)
			pending = append(pending, frame...)
			continue
		case exportKindSectionBegin:
			if !seenHead || section != "" {
				return resumeState{}, fmt.Errorf("%w: misordered section", ErrExportFormat)
			}
			section = rec.Section
			sectionH = sha256.New()
			sectionN = 0
			pending = append(pending, frame...)
			continue
		case exportKindSectionEnd:
			if section == "" || rec.Section != section {
				return resumeState{}, fmt.Errorf("%w: section end without begin", ErrExportFormat)
			}
			if rec.Checksum != hex.EncodeToString(sectionH.Sum(nil)) || rec.Records != sectionN {
				return resumeState{}, ErrExportChecksum
			}
			hasher.Write(frame)
			pending = append(pending, frame...)
			complete = append(complete, pending...)
			pending = nil
			state.done[section] = true
			state.records += sectionN
			section = ""
			sectionH = nil
			continue
		case exportKindFooter:
			if !seenHead {
				return resumeState{}, fmt.Errorf("%w: footer before header", ErrExportFormat)
			}
			if rec.Records != records || rec.Checksum != hex.EncodeToString(hasher.Sum(nil)) {
				return resumeState{}, ErrExportChecksum
			}
			state.complete = true
			state.summary = ExportSummary{Records: records, Bytes: total, Checksum: rec.Checksum}
			return state, nil
		}

		if !seenHead {
			return resumeState{}, fmt.Errorf("%w: record before header", ErrExportFormat)
		}
		hasher.Write(frame)
		pending = append(pending, frame...)
		records++
		if sectionH != nil {
			sectionH.Write(frame)
			sectionN++
		}
	}
	if !seenHead {
		return resumeState{}, fmt.Errorf("%w: missing header", ErrExportFormat)
	}
	state.prefix = complete
	return state, nil
}

// ExportFile writes a container to path atomically: the bytes go to a temporary
// sibling that is synced and renamed into place, so an interrupted export never
// leaves a half-written container at path.
//
// With ExportOptions.Resume it continues the container already at path: the
// sections its manifest marks complete are copied verbatim and skipped, a
// partially written section is discarded, and only the missing sections are
// exported, under the same export id. A complete container is returned as it
// stands.
func ExportFile(ctx context.Context, src *Store, path string, opts ExportOptions) (ExportSummary, error) {
	if path == "" {
		return ExportSummary{}, fmt.Errorf("%w: path is required", ErrInvalidOptions)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ExportSummary{}, err
	}

	state := resumeState{}
	if opts.Resume {
		f, err := os.Open(path)
		switch {
		case err == nil:
			state, err = readResumeState(f)
			closeErr := f.Close()
			if err != nil {
				return ExportSummary{}, err
			}
			if closeErr != nil {
				return ExportSummary{}, fmt.Errorf("tempest: export resume: %w", closeErr)
			}
			if state.complete {
				return state.summary, nil
			}
		case errors.Is(err, os.ErrNotExist):
			// Nothing to resume: write a fresh container.
		default:
			return ExportSummary{}, fmt.Errorf("tempest: export resume: %w", err)
		}
	}

	if src == nil {
		return ExportSummary{}, ErrClosed
	}
	flags := src.Flags()
	src.mu.RLock()
	defer src.mu.RUnlock()
	if src.bs == nil {
		return ExportSummary{}, ErrClosed
	}
	if src.vector != nil {
		if err := src.vector.Flush(); err != nil && !errors.Is(err, vector.ErrClosed) {
			return ExportSummary{}, fmt.Errorf("tempest: export: flush vec store: %w", err)
		}
	}

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tempest-export-*")
	if err != nil {
		return ExportSummary{}, fmt.Errorf("tempest: export: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		if tmp != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()

	buffered := bufio.NewWriter(tmp)
	hasher := sha256.New()
	if len(state.prefix) > 0 {
		if _, err := buffered.Write(state.prefix); err != nil {
			return ExportSummary{}, fmt.Errorf("tempest: export resume: %w", err)
		}
		hasher.Write(state.prefix)
	}

	e := &exporter{
		ctx:         ctx,
		src:         src,
		out:         buffered,
		payload:     io.MultiWriter(buffered, hasher),
		hasher:      hasher,
		opts:        opts,
		exportID:    state.exportID,
		skip:        state.done,
		skipHeader:  len(state.prefix) > 0,
		baseRecords: state.records,
	}
	if e.exportID == "" {
		id, err := newExportID()
		if err != nil {
			return ExportSummary{}, err
		}
		e.exportID = id
	}
	if err := e.run(flags); err != nil {
		return ExportSummary{}, err
	}
	if err := buffered.Flush(); err != nil {
		return ExportSummary{}, fmt.Errorf("tempest: export: write: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return ExportSummary{}, fmt.Errorf("tempest: export: sync: %w", err)
	}
	// Report the finished file size, which includes the footer the summary does
	// not otherwise count.
	info, err := tmp.Stat()
	if err != nil {
		return ExportSummary{}, fmt.Errorf("tempest: export: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return ExportSummary{}, fmt.Errorf("tempest: export: close: %w", err)
	}
	tmp = nil
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return ExportSummary{}, fmt.Errorf("tempest: export: %w", err)
	}
	return e.exportSummary(info.Size()), nil
}

// exportEvents writes one events.entry record per stream entry, in sequence
// order, so an import replays them into the same order.
func (e *exporter) exportEvents() error {
	names, err := e.src.Events().Streams(e.ctx)
	if err != nil {
		return fmt.Errorf("tempest: export events: %w", err)
	}
	sort.Strings(names)
	for _, name := range names {
		events := e.src.Events().Stream(name)
		var from uint64
		for {
			if err := e.ctx.Err(); err != nil {
				return err
			}
			entries, err := events.Read(e.ctx, from, exportBatch)
			if err != nil {
				if errors.Is(err, eventstore.ErrTrimmed) {
					// A trimmed stream exports what it still holds.
					break
				}
				return fmt.Errorf("tempest: export events %q: %w", name, err)
			}
			if len(entries) == 0 {
				break
			}
			for _, entry := range entries {
				if err := e.writeRecord(exportRecord{
					Kind:      exportKindEventEntry,
					Container: name,
					Type:      entry.Kind,
					Key:       entry.Key,
					Atime:     entry.At,
					Data:      entry.Payload,
				}); err != nil {
					return err
				}
				from = entry.Seq + 1
			}
		}
	}
	return nil
}
