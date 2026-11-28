package events

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func openTest(t *testing.T, cfg Config) (*Store, *bolt.DB) {
	t.Helper()
	db, err := bolt.Open(filepath.Join(t.TempDir(), "events.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	cfg.Root = [][]byte{[]byte("events")}
	store, err := Open(context.Background(), db, cfg)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return store, db
}

func TestStreamOrderedGapFree(t *testing.T) {
	store, _ := openTest(t, Config{})
	ctx := context.Background()
	l := store.Stream("events")

	const writers, perWriter = 4, 25
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < perWriter; j++ {
				if _, err := l.Append(ctx, []byte(fmt.Sprintf("%d-%d", i, j)), AppendOptions{Kind: "t", Key: fmt.Sprint(i)}); err != nil {
					errs <- err
					return
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("Append: %v", err)
	}

	entries, err := l.Read(ctx, 0, 0)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(entries) != writers*perWriter {
		t.Fatalf("Read returned %d entries, want %d", len(entries), writers*perWriter)
	}
	for i, entry := range entries {
		if entry.Seq != uint64(i) {
			t.Fatalf("entry %d has seq %d", i, entry.Seq)
		}
		if len(entry.Payload) == 0 || entry.Kind != "t" {
			t.Fatalf("entry %d lost its frame: %+v", i, entry)
		}
	}
	if head, err := l.Head(ctx); err != nil || head != writers*perWriter {
		t.Fatalf("Head = %d, %v, want %d", head, err, writers*perWriter)
	}
}

func TestSubscribeReplaysFromAck(t *testing.T) {
	store, _ := openTest(t, Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	l := store.Stream("sub")

	for i := 0; i < 3; i++ {
		if _, err := l.Append(ctx, []byte(fmt.Sprint(i)), AppendOptions{}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}

	// A subscriber that acknowledged seq 0 resumes at 1 and replays the rest.
	ch, err := l.Subscribe(ctx, 1, Filter{})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	var got []uint64
	for entry := range ch {
		got = append(got, entry.Seq)
		if len(got) == 2 {
			break
		}
	}
	if len(got) != 2 || got[0] != 1 || got[1] != 2 {
		t.Fatalf("replayed %v, want [1 2]", got)
	}

	// Appends after the subscription are delivered from the acked position.
	if _, err := l.Append(ctx, []byte("3"), AppendOptions{}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	select {
	case entry := <-ch:
		if entry.Seq != 3 {
			t.Fatalf("streamed seq %d, want 3", entry.Seq)
		}
	case <-ctx.Done():
		t.Fatal("subscription did not deliver the new entry")
	}
}

func TestAppendRollbackNoEntry(t *testing.T) {
	store, db := openTest(t, Config{})
	ctx := context.Background()
	l := store.Stream("outbox")

	rollback := errors.New("rollback")
	err := db.Update(func(tx *bolt.Tx) error {
		bound := store.WithTransaction(tx)
		if _, err := bound.Stream("outbox").Append(ctx, []byte("dropped"), AppendOptions{}); err != nil {
			return err
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("Update = %v, want the rollback error", err)
	}

	entries, err := l.Read(ctx, 0, 0)
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("rolled-back append left %d entries", len(entries))
	}
	if head, err := l.Head(ctx); err != nil || head != 0 {
		t.Fatalf("Head after rollback = %d, %v, want 0", head, err)
	}
	// The next append takes the sequence the rollback did not consume.
	seq, err := l.Append(ctx, []byte("kept"), AppendOptions{})
	if err != nil {
		t.Fatalf("Append: %v", err)
	}
	if seq != 0 {
		t.Fatalf("seq after rollback = %d, want 0", seq)
	}
}

func TestTrimmedReturnsTypedError(t *testing.T) {
	store, _ := openTest(t, Config{})
	ctx := context.Background()
	l := store.Stream("trim")

	for i := 0; i < 5; i++ {
		if _, err := l.Append(ctx, []byte(fmt.Sprint(i)), AppendOptions{}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	removed, err := l.Trim(ctx, 3)
	if err != nil {
		t.Fatalf("Trim: %v", err)
	}
	if removed != 3 {
		t.Fatalf("Trim removed %d, want 3", removed)
	}
	if _, err := l.Read(ctx, 0, 0); !errors.Is(err, ErrTrimmed) {
		t.Fatalf("Read below the watermark = %v, want ErrTrimmed", err)
	}
	entries, err := l.Read(ctx, 3, 0)
	if err != nil {
		t.Fatalf("Read at the watermark: %v", err)
	}
	if len(entries) != 2 || entries[0].Seq != 3 || entries[1].Seq != 4 {
		t.Fatalf("Read at the watermark = %+v", entries)
	}
}

func TestEventsSealedAndVerifyAll(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	store, db := openTest(t, Config{Secret: key, EncryptValues: true})
	ctx := context.Background()
	l := store.Stream("secure")
	for i := 0; i < 3; i++ {
		if _, err := l.Append(ctx, []byte(fmt.Sprint(i)), AppendOptions{Kind: "k"}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	if err := store.VerifyAll(ctx); err != nil {
		t.Fatalf("VerifyAll: %v", err)
	}

	// A plaintext open of the same log fails closed.
	plain, err := Open(ctx, db, Config{Root: [][]byte{[]byte("events")}})
	if err != nil {
		t.Fatalf("Open plaintext: %v", err)
	}
	if _, err := plain.Stream("secure").Head(ctx); !errors.Is(err, ErrWrongMode) {
		t.Fatalf("plaintext Head = %v, want ErrWrongMode", err)
	}

	// A tampered frame fails verification.
	if err := db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte("events")).Bucket([]byte("secure"))
		c := b.Cursor()
		k, v := c.First()
		for v == nil || !isEntryKey(k) {
			k, v = c.Next()
		}
		value := append([]byte(nil), v...)
		value[len(value)-1] ^= 0xff
		return b.Put(k, value)
	}); err != nil {
		t.Fatalf("tamper: %v", err)
	}
	if err := store.VerifyAll(ctx); err == nil {
		t.Fatal("VerifyAll accepted a tampered frame")
	}
}

func TestEventsRotationRekeys(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i + 1)
	}
	next := make([]byte, 32)
	for i := range next {
		next[i] = byte(i + 100)
	}
	store, _ := openTest(t, Config{Secret: key, EncryptValues: true})
	ctx := context.Background()
	l := store.Stream("rot")
	if _, err := l.Append(ctx, []byte("payload"), AppendOptions{}); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := store.RotateAll(ctx, next); err != nil {
		t.Fatalf("RotateAll: %v", err)
	}
	if err := store.VerifyAll(ctx); err != nil {
		t.Fatalf("VerifyAll after rotation: %v", err)
	}
	entries, err := l.Read(ctx, 0, 0)
	if err != nil || len(entries) != 1 || string(entries[0].Payload) != "payload" {
		t.Fatalf("Read after rotation = %+v, %v", entries, err)
	}
}
