package object

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestRotateRefusesOutsourcedContent(t *testing.T) {
	db, err := bolt.Open(filepath.Join(t.TempDir(), "rot.db"), 0o600, &bolt.Options{Timeout: time.Second})
	if err != nil {
		t.Fatalf("bolt.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	key := make([]byte, 32)
	key[0] = 1
	store, err := openTargets(t, db, Config{
		Secret:        key,
		EncryptValues: true,
		Content:       ContentConfig{Targets: []ContentTarget{{Kind: ContentOS, OS: &OSTarget{Root: filepath.Join(t.TempDir(), "content")}}}},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	next := make([]byte, 32)
	next[0] = 2
	if err := store.RotateAll(context.Background(), next); !errors.Is(err, ErrContentOutsourced) {
		t.Fatalf("RotateAll = %v, want ErrContentOutsourced", err)
	}
}
