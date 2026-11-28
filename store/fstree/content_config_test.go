package fstree

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestContentConfigRoundTrip(t *testing.T) {
	cfg := ContentConfig{Targets: []ContentTarget{
		{Kind: ContentOS, Root: "/var/lib/content", Perm: 0o640},
		{Kind: ContentHTTP, BaseURL: "https://content.example"},
		{Kind: ContentS3, Bucket: "bucket", Region: "eu-west-1", Prefix: "files", UsePathStyle: true},
	}}
	raw, err := cfg.Encode()
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	back, err := DecodeContentConfig(raw)
	if err != nil {
		t.Fatalf("DecodeContentConfig: %v", err)
	}
	if !sameConfig(cfg, back) {
		t.Fatalf("round trip changed the layout: %+v", back)
	}
	// The record is stable, so two opens write identical bytes.
	again, err := back.Encode()
	if err != nil {
		t.Fatalf("re-encode: %v", err)
	}
	if !bytes.Equal(raw, again) {
		t.Fatalf("layout encoding is not stable:\n%s\n%s", raw, again)
	}

	// An unusable target is refused before anything is written.
	if _, err := (ContentConfig{Targets: []ContentTarget{{Kind: "nope"}}}).Encode(); err == nil {
		t.Fatal("Encode accepted an unknown target kind")
	}
	if _, err := DecodeContentConfig([]byte("{")); err == nil {
		t.Fatal("DecodeContentConfig accepted a malformed record")
	}
}

func TestContentConfigPlacement(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	cfg := ContentConfig{Targets: []ContentTarget{
		{Kind: ContentOS, Root: dirA},
		{Kind: ContentOS, Root: dirB},
	}}
	content, err := cfg.ContentFS()
	if err != nil {
		t.Fatalf("ContentFS: %v", err)
	}
	if content == nil {
		t.Fatal("ContentFS returned nil for a configured layout")
	}

	keys := []string{"/inodes/1", "/inodes/2", "/inodes/3", "/inodes/4", "/inodes/5", "/inodes/6", "/inodes/7", "/inodes/8"}
	for _, key := range keys {
		if err := content.WriteFile(key, []byte(key), 0o600); err != nil {
			t.Fatalf("WriteFile %s: %v", key, err)
		}
	}
	for _, key := range keys {
		data, err := content.ReadFile(key)
		if err != nil || string(data) != key {
			t.Fatalf("ReadFile %s = %q, %v", key, data, err)
		}
	}

	// Every object lives in exactly one target and both targets are used.
	inA, inB := 0, 0
	for _, key := range keys {
		_, errA := os.Stat(filepath.Join(dirA, filepath.FromSlash(key)))
		_, errB := os.Stat(filepath.Join(dirB, filepath.FromSlash(key)))
		switch {
		case errA == nil && errB == nil:
			t.Fatalf("%s was written to both targets", key)
		case errA == nil:
			inA++
		case errB == nil:
			inB++
		default:
			t.Fatalf("%s is in neither target", key)
		}
	}
	if inA == 0 || inB == 0 {
		t.Fatalf("placement used %d/%d targets", inA, inB)
	}

	// Placement is stable: the same key resolves to the same target again.
	second, err := cfg.ContentFS()
	if err != nil {
		t.Fatalf("ContentFS: %v", err)
	}
	for _, key := range keys {
		if _, err := second.ReadFile(key); err != nil {
			t.Fatalf("ReadFile %s after rebuild: %v", key, err)
		}
	}

	// An empty layout keeps content in the database.
	if fs, err := (ContentConfig{}).ContentFS(); err != nil || fs != nil {
		t.Fatalf("empty layout = %v, %v, want nil", fs, err)
	}
}
