package tempest

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"github.com/malivvan/tempest/internal"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/malivvan/tempest/store/events"
	"github.com/malivvan/tempest/store/fstree"
	"github.com/malivvan/tempest/store/graphs"
	"github.com/malivvan/tempest/store/object"
	"github.com/malivvan/tempest/store/queues"
	"github.com/malivvan/tempest/store/record"
	"github.com/malivvan/tempest/store/search"
	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"

	"github.com/malivvan/tempest/internal/crypto"
	"github.com/malivvan/tempest/store/ledger"
	"github.com/malivvan/tempest/store/series"
	"github.com/malivvan/tempest/store/system"
	"github.com/malivvan/tempest/store/vector"
)

type tempestRecord struct {
	ID   int    `tempest:"id,increment"`
	Name string `tempest:"index"`
}

// testOptions keeps the tests quick: valid Argon2id parameters well below the
// cost of the production default.
func testOptions(password string) *Options {
	return &Options{
		Timeout:    time.Second,
		Password:   password,
		KDFTime:    1,
		KDFMemory:  8 * MiB,
		KDFThreads: 1,
		Ledger:     LedgerNone,
	}
}

// deriveTestKeys follows the production path for the per-store keys: Argon2id
// stretches the password, then the result seeds every derived key.
func deriveTestKeys(password string, salt []byte) (*system.Keys, error) {
	return system.DeriveFromSeed(system.KDFKey([]byte(password), salt, FastKDFTime, FastKDFMemory, FastKDFThreads))
}

func mustOpen(t *testing.T, path, password string) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, 0600, testOptions(password))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func mustClose(t *testing.T, s *Store) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tempest.db")
	const password = "correct horse battery staple"

	s := mustOpen(t, path, password)

	if s.Record() == nil || s.Fstree() == nil || s.Series() == nil || s.Vector() == nil {
		t.Fatal("one or more sub-stores are nil")
	}

	col, err := s.Vector().NewCollection("documents", 3, vector.Cosine, true)
	if err != nil {
		t.Fatalf("new collection: %v", err)
	}
	if err := col.Upsert([]vector.PointStruct{
		{
			ID:      "user_101",
			Vector:  []float32{0.5, 0.5, 0.5},
			Payload: vector.Payload{"role": "admin", "age": 30},
		},
		{
			ID:      "user_202",
			Vector:  []float32{0.8, 0.2, 0.0},
			Payload: vector.Payload{"role": "guest", "age": 22},
		},
	}); err != nil {
		t.Fatalf("upsert: %v", err)
	}
	filter := &vector.Filter{Must: []vector.Condition{
		{Key: "role", Match: vector.MatchValue{Value: "admin"}},
	}}
	results, err := col.Search([]float32{1, 0, 0}, filter, 1)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(results) != 1 || results[0].ID != "user_101" {
		t.Fatalf("search results = %+v, want user_101", results)
	}
	if err := col.Flush(); err != nil {
		t.Fatalf("flush collection: %v", err)
	}

	cpu := s.Series().Series("cpu")
	now := time.Now().UnixNano()
	if err := cpu.Insert(ctx, series.Point{Timestamp: now, Value: 0.5}); err != nil {
		t.Fatalf("ts insert: %v", err)
	}
	if err := cpu.SetLabels(ctx, map[string]string{"host": "test"}); err != nil {
		t.Fatalf("ts labels: %v", err)
	}
	samples, err := cpu.Aggregate(ctx, now, now, 1, series.AggAvg)
	if err != nil {
		t.Fatalf("ts aggregate: %v", err)
	}
	if len(samples) != 1 {
		t.Fatalf("ts aggregate returned %d samples, want 1", len(samples))
	}

	if err := s.Record().Save(ctx, &tempestRecord{Name: "alice"}); err != nil {
		t.Fatalf("db save: %v", err)
	}

	vfs, err := s.Fstree().Open("test_fs")
	if err != nil {
		t.Fatalf("fs open: %v", err)
	}
	want := time.Now().Format(time.RFC3339) + "\n"
	f, err := vfs.Create("blob.txt")
	if err != nil {
		t.Fatalf("fs create: %v", err)
	}
	if _, err := f.Write([]byte(want)); err != nil {
		_ = f.Close()
		t.Fatalf("fs write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("fs close: %v", err)
	}

	mustClose(t, s)

	// Everything must survive a close/reopen with the same password.
	s = mustOpen(t, path, password)
	t.Cleanup(func() { _ = s.Close() })

	loaded, err := s.Vector().LoadCollection("documents")
	if err != nil {
		t.Fatalf("load collection: %v", err)
	}
	if len(loaded) != 2 {
		t.Fatalf("loaded %d points, want 2", len(loaded))
	}

	points, err := s.Series().Series("cpu").Range(ctx, now, now)
	if err != nil || len(points) != 1 {
		t.Fatalf("ts range after reopen = %v, %v; want 1 point", points, err)
	}

	var rec tempestRecord
	if err := s.Record().One(ctx, "Name", "alice", &rec); err != nil {
		t.Fatalf("db one after reopen: %v", err)
	}

	vfs, err = s.Fstree().Open("test_fs")
	if err != nil {
		t.Fatalf("fs open after reopen: %v", err)
	}
	content, err := vfs.ReadFile("blob.txt")
	if err != nil {
		t.Fatalf("fs read after reopen: %v", err)
	}
	if string(content) != want {
		t.Fatalf("fs content = %q, want %q", content, want)
	}
}

func TestKDFParamsAndFlags(t *testing.T) {
	s := mustOpen(t, filepath.Join(t.TempDir(), "kdf.db"), "pw")
	t.Cleanup(func() { _ = s.Close() })

	salt, kdfTime, kdfMemory, kdfThreads, flags, err := s.Meta()
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	if len(salt) != SaltSize {
		t.Fatalf("salt length = %d, want %d", len(salt), SaltSize)
	}
	if kdfTime != 1 || kdfMemory != 8*MiB || kdfThreads != 1 {
		t.Fatalf("KDF params = (%d, %d, %d)", kdfTime, kdfMemory, kdfThreads)
	}
	if flags != EncryptAll {
		t.Fatalf("flags = %#x, want EncryptAll", flags)
	}
	if got := s.Flags(); got != EncryptAll {
		t.Fatalf("Flags() = %#x, want EncryptAll", got)
	}
}

func TestOpenValidation(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "invalid.db")
	unknownFlag := uint16(1) << 15

	tests := []struct {
		name    string
		ctx     context.Context
		options *Options
		want    error
	}{
		{
			name: "incomplete KDF",
			ctx:  ctx,
			options: &Options{
				Password: "pw",
				KDFTime:  1,
			},
			want: ErrInvalidOptions,
		},
		{
			name: "unknown encryption flags",
			ctx:  ctx,
			options: &Options{
				Password:   "pw",
				KDFTime:    1,
				KDFMemory:  8 * MiB,
				KDFThreads: 1,
				Encrypt:    unknownFlag,
			},
			want: ErrInvalidOptions,
		},
		{
			name: "unknown ledger flags",
			ctx:  ctx,
			options: &Options{
				Password:   "pw",
				KDFTime:    1,
				KDFMemory:  8 * MiB,
				KDFThreads: 1,
				Ledger:     unknownFlag,
			},
			want: ErrInvalidOptions,
		},
		{
			name:    "canceled context",
			ctx:     canceledContext(),
			options: testOptions("pw"),
			want:    context.Canceled,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Open(tt.ctx, path, 0600, tt.options)
			if !errors.Is(err, tt.want) {
				t.Fatalf("Open() = %v, want %v", err, tt.want)
			}
		})
	}
}

// TestDefaultBoltOptions pins the complete default set. Every bbolt field is
// specified, including the ones that stay at the zero value, so a change here
// is a deliberate decision instead of a bbolt release altering behaviour.
func TestDefaultBoltOptions(t *testing.T) {
	require.Equal(t, bolt.Options{
		Timeout:         defaultBoltLockTimeout,
		NoGrowSync:      false,
		NoFreelistSync:  false,
		PreLoadFreelist: true,
		FreelistType:    bolt.FreelistMapType,
		ReadOnly:        false,
		MmapFlags:       0,
		InitialMmapSize: 0,
		PageSize:        0,
		MaxSize:         0,
		NoSync:          false,
		OpenFile:        nil,
		Mlock:           false,
		Logger:          nil,
		NoStatistics:    false,
	}, DefaultBoltOptions)
}

// TestBoltOptions checks the mapping from Options onto bbolt.Options: the zero
// value reproduces DefaultBoltOptions, the passthrough fields override it, and
// the caller's Options is left untouched.
func TestBoltOptionsBase(t *testing.T) {
	base := DefaultBoltOptions
	base.NoFreelistSync = true
	base.MaxSize = 1 << 20
	opts := &Options{Password: "pw", BoltOptions: &base}

	got := opts.boltOptions()
	require.True(t, got.NoFreelistSync, "BoltOptions must be the base")
	require.Equal(t, 1<<20, got.MaxSize)
	// A provided base Timeout is kept.
	require.Equal(t, DefaultBoltOptions.Timeout, got.Timeout)

	// The passthrough fields still override the base.
	opts.Timeout = 3 * time.Second
	opts.NoSync = true
	got = opts.boltOptions()
	require.Equal(t, 3*time.Second, got.Timeout)
	require.True(t, got.NoSync)

	// A zero base Timeout falls back to the documented lock timeout.
	zero := bolt.Options{}
	got = (&Options{BoltOptions: &zero}).boltOptions()
	require.Equal(t, defaultBoltLockTimeout, got.Timeout)
}

func TestBoltOptions(t *testing.T) {
	var empty Options
	require.Equal(t, DefaultBoltOptions, empty.boltOptions())

	// A nil receiver selects the defaults too.
	var nilOptions *Options
	require.Equal(t, DefaultBoltOptions, nilOptions.boltOptions())

	logger := &testBoltLogger{}
	explicit := Options{
		Timeout:         50 * time.Millisecond,
		InitialMmapSize: 1 << 20,
		MaxSize:         1 << 30,
		Mlock:           true,
		NoSync:          true,
		Logger:          logger,
	}
	got := explicit.boltOptions()
	require.Equal(t, 50*time.Millisecond, got.Timeout)
	require.Equal(t, 1<<20, got.InitialMmapSize)
	require.Equal(t, 1<<30, got.MaxSize)
	require.True(t, got.Mlock)
	require.True(t, got.NoSync)
	require.Same(t, logger, got.Logger)

	// Fields without a passthrough always come from DefaultBoltOptions.
	require.Equal(t, DefaultBoltOptions.FreelistType, got.FreelistType)
	require.Equal(t, DefaultBoltOptions.PreLoadFreelist, got.PreLoadFreelist)
	require.Equal(t, DefaultBoltOptions.NoGrowSync, got.NoGrowSync)
	require.Equal(t, DefaultBoltOptions.NoFreelistSync, got.NoFreelistSync)

	// A non-positive Timeout cannot select bbolt's wait-forever.
	negative := Options{Timeout: -time.Second}
	require.Equal(t, DefaultBoltOptions.Timeout, negative.boltOptions().Timeout)

	// The override must not leak into the shared default.
	require.Equal(t, defaultBoltLockTimeout, DefaultBoltOptions.Timeout)
	require.Equal(t, 0, DefaultBoltOptions.InitialMmapSize)
	require.False(t, DefaultBoltOptions.NoSync)
}

// testBoltLogger is a bolt.Logger that only has to be distinguishable.
type testBoltLogger struct{}

func (*testBoltLogger) Debug(...interface{})            {}
func (*testBoltLogger) Debugf(string, ...interface{})   {}
func (*testBoltLogger) Error(...interface{})            {}
func (*testBoltLogger) Errorf(string, ...interface{})   {}
func (*testBoltLogger) Info(...interface{})             {}
func (*testBoltLogger) Infof(string, ...interface{})    {}
func (*testBoltLogger) Warning(...interface{})          {}
func (*testBoltLogger) Warningf(string, ...interface{}) {}
func (*testBoltLogger) Fatal(...interface{})            {}
func (*testBoltLogger) Fatalf(string, ...interface{})   {}
func (*testBoltLogger) Panic(...interface{})            {}
func (*testBoltLogger) Panicf(string, ...interface{})   {}

// TestOpenDoesNotMutateOptions makes sure configuring the handle works on a
// copy: a caller may reuse the same Options for several Open calls.
func TestOpenDoesNotMutateOptions(t *testing.T) {
	opts := testOptions("pw")
	before := *opts

	path := filepath.Join(t.TempDir(), "copy.db")
	st, err := Open(context.Background(), path, 0o600, opts)
	require.NoError(t, err)
	require.NoError(t, st.Close())
	require.Equal(t, before, *opts, "Open mutated the caller's Options")

	// The same Options value opens the store again unchanged.
	st, err = Open(context.Background(), path, 0o600, opts)
	require.NoError(t, err)
	require.NoError(t, st.Close())
	require.Equal(t, before, *opts, "Open mutated the caller's Options")
}

// TestOpenAppliesDefaultLockTimeout proves the default reaches bbolt: a second
// Open of a locked database waits defaultBoltLockTimeout and then fails instead
// of blocking forever.
func TestOpenAppliesDefaultLockTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the default lock timeout")
	}
	path := filepath.Join(t.TempDir(), "locked.db")
	held := mustOpen(t, path, "pw")
	defer mustClose(t, held)

	// Zero Timeout selects the tempest default rather than bbolt's wait-forever.
	start := time.Now()
	_, err := Open(context.Background(), path, 0o600, &Options{Password: "pw"})
	require.ErrorIs(t, err, bolterrors.ErrTimeout)
	require.GreaterOrEqual(t, time.Since(start), time.Second)
}

func canceledContext() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestWrongPasswordClosesHandle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wrong-password.db")
	s := mustOpen(t, path, "right")
	mustClose(t, s)

	_, err := Open(context.Background(), path, 0600, testOptions("wrong"))
	if !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("wrong password = %v, want ErrInvalidPassword", err)
	}
	if !errors.Is(err, crypto.ErrAuthFailed) {
		t.Fatalf("wrong password = %v, want it to wrap ErrAuthFailed", err)
	}

	// A leaked handle would make this reopen time out on the fstree lock.
	s = mustOpen(t, path, "right")
	t.Cleanup(func() { _ = s.Close() })
}

func TestPlaintextStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plain.db")
	password := "pw"

	opts := testOptions(password)
	opts.Encrypt = EncryptNone
	s, err := Open(context.Background(), path, 0600, opts)
	if err != nil {
		t.Fatalf("Open plaintext: %v", err)
	}
	if got := s.Flags(); got != EncryptNone {
		t.Fatalf("Flags() = %#x, want EncryptNone", got)
	}
	mustClose(t, s)

	// Encryption is a per-open choice: reopening a plaintext store asks for it.
	reopen := testOptions(password)
	reopen.Encrypt = EncryptNone
	s, err = Open(context.Background(), path, 0600, reopen)
	if err != nil {
		t.Fatalf("reopen plaintext: %v", err)
	}
	if got := s.Flags(); got != EncryptNone {
		t.Fatalf("Flags() after reopen = %#x, want EncryptNone", got)
	}
	mustClose(t, s)

	if _, err := Open(context.Background(), path, 0600, testOptions("wrong")); !errors.Is(err, ErrInvalidPassword) {
		t.Fatalf("wrong password = %v, want ErrInvalidPassword", err)
	}
}

func TestStoredSettingsWin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.db")
	password := "pw"

	opts := testOptions(password)
	opts.Encrypt = EncryptRecord | EncryptSeries
	s, err := Open(context.Background(), path, 0600, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	wantSalt, wantTime, wantMemory, wantThreads, wantFlags, err := s.Meta()
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	mustClose(t, s)

	// Different cost parameters are ignored for an existing account; the
	// encryption selection is per open and must match the store it opens.
	opts = testOptions(password)
	opts.KDFTime = 2
	opts.KDFMemory = 16 * MiB
	opts.KDFThreads = 1
	opts.Encrypt = EncryptRecord | EncryptSeries
	s, err = Open(context.Background(), path, 0600, opts)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	if got := s.Flags(); got != EncryptRecord|EncryptSeries {
		t.Fatalf("Flags() = %#x, want stored flags", got)
	}
	salt, kdfTime, kdfMemory, kdfThreads, flags, err := s.Meta()
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	if kdfTime != wantTime || kdfMemory != wantMemory || kdfThreads != wantThreads || flags != wantFlags {
		t.Fatalf("KDF params changed on reopen")
	}
	if string(salt) != string(wantSalt) {
		t.Fatal("KDF salt changed on reopen")
	}

	// Metadata returns a fresh copy of the salt.
	salt[0] ^= 0xFF
	if again, _, _, _, _, err := s.Meta(); err != nil || again[0] == salt[0] {
		t.Fatalf("mutating Metadata salt changed the store (err=%v)", err)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	s := mustOpen(t, filepath.Join(t.TempDir(), "close.db"), "pw")
	if err := s.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if s.Record() != nil || s.Fstree() != nil || s.Series() != nil || s.Vector() != nil {
		t.Fatal("sub-store accessors must return nil after Close")
	}
	if _, _, _, _, _, err := s.Meta(); !errors.Is(err, ErrClosed) {
		t.Fatalf("Metadata after Close = %v, want ErrClosed", err)
	}

	var nilStore *Store
	if err := nilStore.Close(); err != nil {
		t.Fatalf("nil Close: %v", err)
	}
	if nilStore.Record() != nil || nilStore.Flags() != EncryptNone || nilStore.LedgerFlags() != LedgerNone {
		t.Fatal("nil receiver accessors must report nothing enabled")
	}
}

func TestOpenRejectsCorruptHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corrupt.db")
	bdb, err := bolt.Open(path, 0600, nil)
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	if err := bdb.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucketIfNotExists([]byte(internal.SYSTEM))
		if err != nil {
			return err
		}
		// Correct magic, but the record claims a 16-byte schema name and
		// carries none.
		return b.Put([]byte("header"), []byte("TEMP\x01\x00\x10"))
	}); err != nil {
		_ = bdb.Close()
		t.Fatalf("write header: %v", err)
	}
	_ = bdb.Close()

	if _, err := Open(context.Background(), path, 0600, testOptions("pw")); !errors.Is(err, system.ErrCorruptHeader) {
		t.Fatalf("Open corrupt header = %v, want ErrCorruptHeader", err)
	}
}

func TestOpenRejectsWrongPassword(t *testing.T) {
	path := filepath.Join(t.TempDir(), "password.db")
	mustClose(t, mustOpen(t, path, "pw"))

	if _, err := Open(context.Background(), path, 0600, testOptions("other")); !errors.Is(err, crypto.ErrAuthFailed) {
		t.Fatalf("Open with a wrong password = %v, want ErrAuthFailed", err)
	}
}

func TestDeriveKeys(t *testing.T) {
	salt := []byte("0123456789abcdef")
	first, err := deriveTestKeys("password", salt)
	if err != nil {
		t.Fatalf("deriveKeys: %v", err)
	}
	t.Cleanup(first.Wipe)

	keys := map[string][]byte{
		"canary": first.Canary,
		"db":     first.Record,
		"fs":     first.FSTree,
		"ts":     first.Series,
		"vec":    first.Vector,
	}
	seen := make(map[string]string, len(keys))
	for name, key := range keys {
		if len(key) != KeySize {
			t.Errorf("%s key length = %d, want %d", name, len(key), KeySize)
		}
		if other, ok := seen[string(key)]; ok {
			t.Errorf("%s and %s derived the same key", name, other)
		}
		seen[string(key)] = name
	}

	again, err := deriveTestKeys("password", salt)
	if err != nil {
		t.Fatalf("deriveKeys again: %v", err)
	}
	t.Cleanup(again.Wipe)
	if !bytes.Equal(first.Record, again.Record) {
		t.Fatal("deriveKeys is not deterministic for the same password and salt")
	}

	otherPassword, err := deriveTestKeys("other", salt)
	if err != nil {
		t.Fatalf("deriveKeys other password: %v", err)
	}
	t.Cleanup(otherPassword.Wipe)
	if bytes.Equal(first.Record, otherPassword.Record) {
		t.Fatal("different passwords derived the same key")
	}

	otherSalt, err := deriveTestKeys("password", []byte("fedcba9876543210"))
	if err != nil {
		t.Fatalf("deriveKeys other salt: %v", err)
	}
	t.Cleanup(otherSalt.Wipe)
	if bytes.Equal(first.Record, otherSalt.Record) {
		t.Fatal("different salts derived the same key")
	}
}

func TestStoreKeysWipe(t *testing.T) {
	keys, err := deriveTestKeys("password", []byte("0123456789abcdef"))
	if err != nil {
		t.Fatalf("deriveKeys: %v", err)
	}
	keys.Wipe()
	for name, key := range map[string][]byte{
		"canary": keys.Canary,
		"db":     keys.Record,
		"fs":     keys.FSTree,
		"ts":     keys.Series,
		"vec":    keys.Vector,
	} {
		if !bytes.Equal(key, make([]byte, len(key))) {
			t.Errorf("%s key was not wiped", name)
		}
	}
	var nilKeys *system.Keys
	nilKeys.Wipe() // must not panic
}

func TestOpenFailsWhenSubstoreIsCorrupt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corrupt-sub.db")
	s := mustOpen(t, path, "pw")
	require.NoError(t, s.Record().Save(context.Background(), &tempestRecord{ID: 1, Name: "x"}))
	require.NoError(t, s.Close())

	raw, err := bolt.Open(path, 0600, nil)
	require.NoError(t, err)
	require.NoError(t, raw.Update(func(tx *bolt.Tx) error {
		sub := tx.Bucket([]byte(internal.RECORD))
		require.NotNil(t, sub)
		info := sub.Bucket([]byte("__database"))
		require.NotNil(t, info)
		marker := info.Get([]byte("\x00__db_enc__"))
		require.NotNil(t, marker)
		corrupt := append([]byte(nil), marker...)
		corrupt[len(corrupt)-1] ^= 0xff
		return info.Put([]byte("\x00__db_enc__"), corrupt)
	}))
	require.NoError(t, raw.Close())

	_, err = Open(context.Background(), path, 0600, testOptions("pw"))
	require.Error(t, err)
}

func TestOpenPathIsDirectory(t *testing.T) {
	_, err := Open(context.Background(), t.TempDir(), 0600, testOptions("pw"))
	require.Error(t, err)
}

func TestOpenNilReceiverHelpers(t *testing.T) {
	var s *Store
	if got := s.Flags(); got != EncryptNone {
		t.Fatalf("nil Flags() = %#x, want EncryptNone", got)
	}
	_, _, _, _, _, err := s.Meta()
	require.ErrorIs(t, err, ErrClosed)
	if s.Record() != nil || s.Fstree() != nil || s.Series() != nil || s.Vector() != nil {
		t.Fatal("nil sub-store accessors must return nil")
	}
}

func TestLedgerTrailEndToEnd(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tempest-ledger.db")
	const password = "correct horse battery staple"

	opts := testOptions(password)
	opts.Ledger = LedgerAll
	s, err := Open(ctx, path, 0600, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	require.Equal(t, LedgerAll, s.LedgerFlags())
	require.NotNil(t, s.Ledger())

	// One write per store.
	require.NoError(t, s.Record().Save(ctx, &tempestRecord{Name: "alice"}))
	require.NoError(t, s.Series().Series("cpu").Insert(ctx, series.Point{Timestamp: 1, Value: 1}))

	col, err := s.Vector().NewCollection("docs", 3, vector.Cosine, false)
	require.NoError(t, err)
	require.NoError(t, col.Upsert([]vector.PointStruct{{ID: "a", Vector: []float32{1, 2, 3}}}))
	require.NoError(t, col.Flush())

	vfs, err := s.Fstree().Open("ledger_fs")
	require.NoError(t, err)
	f, err := vfs.Create("blob.txt")
	require.NoError(t, err)
	_, err = f.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	res, err := s.VerifyLedger()
	require.NoError(t, err)
	require.Greater(t, res.Count, uint64(0))
	require.Len(t, res.Tip, 32)

	// The tip matches the recorder's head.
	count, tip, err := s.Ledger().Head()
	require.NoError(t, err)
	require.Equal(t, res.Count, count)
	require.Equal(t, res.Tip, tip)
}

func TestLedgerDisabledHasNoTrail(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tempest-noledger.db")

	opts := testOptions("pw")
	opts.Ledger = LedgerNone
	s, err := Open(ctx, path, 0600, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	require.Equal(t, LedgerNone, s.LedgerFlags())
	require.Nil(t, s.Ledger())

	require.NoError(t, s.Record().Save(ctx, &tempestRecord{Name: "alice"}))

	_, err = s.VerifyLedger()
	require.ErrorIs(t, err, ledger.ErrNoLog)
}

func TestLedgerWrongPasswordIsRejectedOnOpen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "tempest-ledger-pw.db")

	opts := testOptions("right")
	opts.Ledger = LedgerRecord
	s, err := Open(ctx, path, 0600, opts)
	require.NoError(t, err)
	require.NoError(t, s.Record().Save(ctx, &tempestRecord{Name: "alice"}))
	require.NoError(t, s.Close())

	// The ledger signing keys derive from the same seed as the encryption keys,
	// so a wrong password is caught by the canary at Open. Verification is
	// therefore never reachable with a key that could not have signed the
	// trail: a wrong password cannot even open the store.
	_, err = Open(ctx, path, 0600, testOptions("wrong"))
	require.ErrorIs(t, err, ErrInvalidPassword)
}

type rootedRow struct {
	ID   string `tempest:"id"`
	Name string `tempest:"index"`
}

// TestRootedViewsAreIsolatedAndPersist proves a rooted view of every store is
// separate from the conventional root, and that both survive a reopen.
func TestRootedViewsAreIsolatedAndPersist(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "rooted.db")
	s := mustOpen(t, path, "rooted-password")

	// Record: the rooted view is separate from the conventional root.
	require.NoError(t, s.Record("tenant").Save(ctx, &rootedRow{ID: "r1", Name: "custom"}))
	require.NoError(t, s.Record().Save(ctx, &rootedRow{ID: "r2", Name: "default"}))

	var row rootedRow
	require.NoError(t, s.Record("tenant").One(ctx, "ID", "r1", &row))
	require.Equal(t, "custom", row.Name)
	require.Error(t, s.Record().One(ctx, "ID", "r1", &row), "the default root must not see the tenant record")
	require.NoError(t, s.Record().One(ctx, "ID", "r2", &row))

	// File.
	tenantFS, err := s.Fstree("tenant").Open("app")
	require.NoError(t, err)
	f, err := tenantFS.Create("/note.txt")
	require.NoError(t, err)
	_, err = f.Write([]byte("tenant"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	defaultFS, err := s.Fstree().Open("app")
	require.NoError(t, err)
	_, err = defaultFS.ReadFile("/note.txt")
	require.Error(t, err, "the default root must not see the tenant fstree")

	// Series.
	require.NoError(t, s.Series("tenant").Series("cpu").Insert(ctx, series.Point{Timestamp: 1_000, Value: 7}))
	defaultPoints, err := s.Series().Series("cpu").Range(ctx, 0, 10_000)
	require.NoError(t, err)
	require.Empty(t, defaultPoints)
	tenantPoints, err := s.Series("tenant").Series("cpu").Range(ctx, 0, 10_000)
	require.NoError(t, err)
	require.Len(t, tenantPoints, 1)

	// Vector.
	col, err := s.Vector("tenant").NewCollection("docs", 2, vector.Cosine, false)
	require.NoError(t, err)
	require.NoError(t, col.Upsert([]vector.PointStruct{{ID: "p1", Vector: []float32{1, 0}}}))
	defaultCol, err := s.Vector().NewCollection("docs", 2, vector.Cosine, false)
	require.NoError(t, err)
	require.Zero(t, defaultCol.Count())
	require.Equal(t, 1, col.Count())

	// Search.
	idx, err := s.Search("tenant").Open("docs", search.Config{})
	require.NoError(t, err)
	require.NoError(t, idx.Upsert(ctx, "d1", "tenant text"))
	defaultIdx, err := s.Search().Open("docs", search.Config{})
	require.NoError(t, err)
	defaultCount, err := defaultIdx.Count(ctx)
	require.NoError(t, err)
	require.Zero(t, defaultCount)

	// The base Flush drains vector views too.
	require.NoError(t, s.Vector().Flush())
	require.NoError(t, s.Close())

	// Reopen: the rooted view and the default root still hold their own data.
	reopened := mustOpen(t, path, "rooted-password")
	defer mustClose(t, reopened)

	require.NoError(t, reopened.Record("tenant").One(ctx, "ID", "r1", &row))
	require.Equal(t, "custom", row.Name)
	require.NoError(t, reopened.Record().One(ctx, "ID", "r2", &row))

	reopenedCol, err := reopened.Vector("tenant").NewCollection("docs", 2, vector.Cosine, false)
	require.NoError(t, err)
	require.Equal(t, 1, reopenedCol.Count())

	reopenedIdx, err := reopened.Search("tenant").Open("docs", search.Config{})
	require.NoError(t, err)
	count, err := reopenedIdx.Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

// TestAccessorPathsDoNotChangeDefaults keeps the no-argument accessors on the
// legacy on-disk roots so existing databases stay readable.
func TestAccessorPathsDoNotChangeDefaults(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "defaults.db")
	s := mustOpen(t, path, "default-password")
	require.NoError(t, s.Record().Save(ctx, &rootedRow{ID: "d1"}))
	require.NoError(t, s.Close())

	reopened := mustOpen(t, path, "default-password")
	defer mustClose(t, reopened)
	var row rootedRow
	require.NoError(t, reopened.Record().One(ctx, "ID", "d1", &row))
}

// TestFormatVersions pins the single on-disk format revision every store writes.
// The project is pre-release, so there is one version and no compatibility
// path: an unrecognised revision fails closed with the store's
// incompatible-version error instead of being reinterpreted.
func TestFormatVersions(t *testing.T) {
	require.Equal(t, "1", record.Version)
	for name, got := range map[string]uint64{
		"fstree": fstree.FormatVersion,
		"series": series.FormatVersion,
		"search": search.FormatVersion,
		"graphs": graphs.FormatVersion,
		"object": object.FormatVersion,
		"events": events.FormatVersion,
		"queues": queues.FormatVersion,
		"ledger": ledger.FormatVersion,
	} {
		require.Equal(t, uint64(1), got, "%s format version", name)
	}
	require.Equal(t, uint32(1), vector.CollectionFormatVersion)
	require.Equal(t, uint32(1), vector.IndexFormatVersion)
}

// TestOptionsValidate covers the creation-time option checks exposed by
// Options.Validate and enforced by Open.
func TestOptionsValidate(t *testing.T) {
	var nilOptions *Options
	require.ErrorIs(t, nilOptions.Validate(), ErrInvalidOptions)

	// The password is optional: the zero Options opens a store whose keys
	// derive from the header secret alone.
	require.NoError(t, (&Options{}).Validate())

	valid := testOptions("pw")
	require.NoError(t, valid.Validate())

	partial := testOptions("pw")
	partial.KDFThreads = 0
	require.ErrorIs(t, partial.Validate(), ErrInvalidOptions)

	// EncryptAll is the zero value and EncryptNone the maximum, so both ends of
	// the selection are valid and no combination conflicts.
	all := testOptions("pw")
	all.Encrypt = EncryptAll
	require.NoError(t, all.Validate())

	unknownEnc := testOptions("pw")
	unknownEnc.Encrypt = 1 << 15
	require.ErrorIs(t, unknownEnc.Validate(), ErrInvalidOptions)

	unknownLedger := testOptions("pw")
	unknownLedger.Ledger = 1 << 15
	require.ErrorIs(t, unknownLedger.Validate(), ErrInvalidOptions)

	beyondLimits := testOptions("pw")
	beyondLimits.KDFTime = system.MaxKDFTime + 1
	require.ErrorIs(t, beyondLimits.Validate(), ErrInvalidOptions)

	plaintext := testOptions("pw")
	plaintext.Encrypt = EncryptNone
	require.NoError(t, plaintext.Validate())
}

func TestOpenRejectsUnknownLedgerFlags(t *testing.T) {
	opts := testOptions("pw")
	opts.Ledger = 1 << 15
	_, err := Open(context.Background(), filepath.Join(t.TempDir(), "tempest.db"), 0o600, opts)
	require.ErrorIs(t, err, ErrInvalidOptions)
}

// TestOptionsValidateMatchesOpen ties the public validation to Open for a valid
// and an invalid configuration.
func TestOptionsValidateMatchesOpen(t *testing.T) {
	dir := t.TempDir()

	valid := testOptions("pw")
	require.NoError(t, valid.Validate())
	store, err := Open(context.Background(), filepath.Join(dir, "valid.db"), 0o600, valid)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	invalid := testOptions("pw")
	invalid.KDFTime = system.MaxKDFTime + 1
	require.ErrorIs(t, invalid.Validate(), ErrInvalidOptions)
	_, err = Open(context.Background(), filepath.Join(dir, "invalid.db"), 0o600, invalid)
	require.ErrorIs(t, err, ErrInvalidOptions)
}

type sessionState struct {
	User  string   `json:"user"`
	Roles []string `json:"roles"`
}

// TestFSSessionSurvivesReopen documents the application-session pattern: a
// named fstree system holds JSON files, and the store reopens with the same
// contents.
func TestFSSessionSurvivesReopen(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "app.db")

	s := mustOpen(t, path, "session-password")
	fsys, err := s.Fstree().Open("app")
	require.NoError(t, err)
	require.NoError(t, fsys.MkdirAll("/sessions", 0o755))

	state := sessionState{User: "alice", Roles: []string{"admin", "editor"}}
	raw, err := record.MarshalDynamic(state)
	require.NoError(t, err)
	f, err := fsys.Create("/sessions/alice.json")
	require.NoError(t, err)
	_, err = f.Write(raw)
	require.NoError(t, err)
	require.NoError(t, f.Close())
	mustClose(t, s)

	reopened := mustOpen(t, path, "session-password")
	defer mustClose(t, reopened)

	app, err := reopened.Fstree().Open("app")
	require.NoError(t, err)
	body, err := app.ReadFile("/sessions/alice.json")
	require.NoError(t, err)

	var got sessionState
	require.NoError(t, record.UnmarshalDynamic(body, &got))
	require.Equal(t, state.User, got.User)
	require.Equal(t, state.Roles, got.Roles)

	// The session fstree is part of the encrypted at-rest store.
	_ = ctx
}

// ledgerEventStores returns the store name of every event in the ledger chain.
func ledgerEventStores(t *testing.T, s *Store) []string {
	t.Helper()
	var stores []string
	err := s.bs.View(func(tx *bolt.Tx) error {
		root := tx.Bucket([]byte(internal.LEDGER))
		if root == nil {
			return nil
		}
		events := root.Bucket([]byte("events"))
		if events == nil {
			return nil
		}
		return events.ForEach(func(_, v []byte) error {
			if len(v) < ed25519.SignatureSize {
				return errors.New("truncated ledger event")
			}
			ev, _, err := ledger.EventBinco.Unmarshal(v[:len(v)-ed25519.SignatureSize])
			if err != nil {
				return err
			}
			stores = append(stores, ev.Store)
			return nil
		})
	})
	require.NoError(t, err)
	return stores
}

// TestLedgerAllIncludesSearch proves LedgerAll derives and verifies the search
// signing key and that search writes reach the ledger chain.
func TestLedgerAllIncludesSearch(t *testing.T) {
	ctx := context.Background()
	opts := testOptions("pw")
	opts.Ledger = LedgerAll
	s, err := Open(ctx, filepath.Join(t.TempDir(), "ledger-search.db"), 0o600, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	idx, err := s.Search().Open("docs", search.Config{})
	require.NoError(t, err)
	require.NoError(t, idx.Upsert(ctx, "d1", "alpha beta"))

	res, err := s.VerifyLedger()
	require.NoError(t, err)
	require.GreaterOrEqual(t, res.Count, uint64(2))

	stores := ledgerEventStores(t, s)
	require.Contains(t, stores, ledger.StoreSearch)
}

// TestLedgerAllCoversEveryStore performs one representative write in each
// sub-store and proves LedgerAll produced a verifiable event for every one of
// them, including the search store.
func TestLedgerAllCoversEveryStore(t *testing.T) {
	ctx := context.Background()
	opts := testOptions("pw")
	opts.Ledger = LedgerAll
	s, err := Open(ctx, filepath.Join(t.TempDir(), "ledger-every-store.db"), 0o600, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	require.NoError(t, s.Record().Save(ctx, &tempestRecord{Name: "alice"}))

	vfs, err := s.Fstree().Open("data")
	require.NoError(t, err)
	f, err := vfs.Create("/note.txt")
	require.NoError(t, err)
	_, err = f.Write([]byte("hello"))
	require.NoError(t, err)
	require.NoError(t, f.Close())

	require.NoError(t, s.Series().Series("cpu").Insert(ctx, series.Point{Timestamp: 1, Value: 1}))

	col, err := s.Vector().NewCollection("docs", 2, vector.Cosine, false)
	require.NoError(t, err)
	require.NoError(t, col.Upsert([]vector.PointStruct{{ID: "p1", Vector: []float32{1, 0}}}))
	require.NoError(t, col.Flush())

	g, err := s.Graphs().Open("social")
	require.NoError(t, err)
	require.NoError(t, g.UpsertNode(ctx, &graphs.Node{ID: "a", Type: "person"}))

	_, err = s.Objects().Put(ctx, "tenant", "k", strings.NewReader("v"), 1, "")
	require.NoError(t, err)

	idx, err := s.Search().Open("idx", search.Config{})
	require.NoError(t, err)
	require.NoError(t, idx.Upsert(ctx, "d1", "alpha"))

	res, err := s.VerifyLedger()
	require.NoError(t, err)
	require.Greater(t, res.Count, uint64(0))

	stores := ledgerEventStores(t, s)
	require.Equal(t, int(res.Count), len(stores))
	for _, want := range []string{
		ledger.StoreRecord, ledger.StoreFSTree, ledger.StoreSeries, ledger.StoreVector,
		ledger.StoreGraphs, ledger.StoreObject, ledger.StoreSearch,
	} {
		require.Contains(t, stores, want, "no ledger event for store %q", want)
	}
}
