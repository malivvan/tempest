package object

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOutsourcedContentIsSealed(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = 1
	contentDir := filepath.Join(t.TempDir(), "content")
	store, _ := openRotateStore(t, key, ContentConfig{Targets: []ContentTarget{
		{Kind: ContentOS, OS: &OSTarget{Root: contentDir}},
	}})

	body := "top secret payload"
	if _, err := store.Put(ctx, "docs", "a.txt", strings.NewReader(body), int64(len(body)), "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// The target holds ciphertext, not the caller's bytes.
	onDisk, err := os.ReadFile(filepath.Join(contentDir, "docs", "a.txt"))
	if err != nil {
		t.Fatalf("read target file: %v", err)
	}
	if bytes.Contains(onDisk, []byte(body)) {
		t.Fatalf("target content %q contains the plaintext", onDisk)
	}
	if !sealedContent(onDisk) {
		t.Fatalf("target content does not carry the content envelope: %q", onDisk)
	}

	// The store still reads it back.
	if got, err := getObject(ctx, store, "docs", "a.txt"); err != nil || got != body {
		t.Fatalf("Get = %q, %v", got, err)
	}
}

func TestUnencryptedStoreKeepsContentVerbatim(t *testing.T) {
	ctx := context.Background()
	contentDir := filepath.Join(t.TempDir(), "content")
	db, _ := openTargetsDB(t)
	store, err := openTargets(t, db, Config{Content: ContentConfig{Targets: []ContentTarget{
		{Kind: ContentOS, OS: &OSTarget{Root: contentDir}},
	}}})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if _, err := store.Put(ctx, "docs", "a.txt", strings.NewReader("hello"), 5, "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	onDisk, err := os.ReadFile(filepath.Join(contentDir, "docs", "a.txt"))
	if err != nil || string(onDisk) != "hello" {
		t.Fatalf("target file = %q, %v", onDisk, err)
	}
}

func TestContentWrittenBeforeSealingStillReads(t *testing.T) {
	ctx := context.Background()
	key := make([]byte, 32)
	key[0] = 1
	contentDir := filepath.Join(t.TempDir(), "content")
	store, _ := openRotateStore(t, key, ContentConfig{Targets: []ContentTarget{
		{Kind: ContentOS, OS: &OSTarget{Root: contentDir}},
	}})

	if _, err := store.Put(ctx, "docs", "a.txt", strings.NewReader("alpha"), 5, "text/plain"); err != nil {
		t.Fatalf("Put: %v", err)
	}

	// A store that predates content sealing wrote the bytes verbatim. Rewriting
	// the target file is exactly what such a store left behind.
	path := filepath.Join(contentDir, "docs", "a.txt")
	if err := os.WriteFile(path, []byte("legacy bytes"), 0o600); err != nil {
		t.Fatalf("write legacy content: %v", err)
	}
	if got, err := getObject(ctx, store, "docs", "a.txt"); err != nil || got != "legacy bytes" {
		t.Fatalf("Get of legacy content = %q, %v", got, err)
	}

	// A rotation seals it, so the same content is no longer loose in the target.
	next := make([]byte, 32)
	next[0] = 2
	if err := store.RotateAll(ctx, next); err != nil {
		t.Fatalf("RotateAll: %v", err)
	}
	if got, err := getObject(ctx, store, "docs", "a.txt"); err != nil || got != "legacy bytes" {
		t.Fatalf("Get after rotation = %q, %v", got, err)
	}
	objects := 0
	if err := filepath.WalkDir(contentDir, func(p string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if !sealedContent(raw) {
			t.Fatalf("content object %q is not sealed after rotation", p)
		}
		objects++
		return nil
	}); err != nil {
		t.Fatalf("walk content: %v", err)
	}
	if objects != 1 {
		t.Fatalf("content objects = %d, want 1", objects)
	}
}
