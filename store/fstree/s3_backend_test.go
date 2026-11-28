package fstree

import (
	"errors"
	"os"
	"testing"
)

// TestS3BackendRoundTrip exercises the S3 backend that used to live in
// store/fstree/s3fs. It runs against the in-package mock client, so the merged
// code path keeps the coverage the vendored test copies provided.
func TestS3BackendRoundTrip(t *testing.T) {
	client := NewMockS3Client()
	fs := NewS3FSWithClient(client, "bucket")

	name := "/dirs/reports/q1.txt"
	f, err := fs.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if _, err := f.Write([]byte("s3 content")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := fs.ReadFile(name)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "s3 content" {
		t.Fatalf("ReadFile = %q", data)
	}

	info, err := fs.Stat(name)
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if info.Size() != int64(len("s3 content")) {
		t.Fatalf("Stat size = %d", info.Size())
	}

	if err := fs.Remove(name); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := fs.ReadFile(name); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadFile after Remove = %v, want os.ErrNotExist", err)
	}
}
