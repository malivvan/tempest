package fstree

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// TestOSBackendRoundTrip exercises the local-OS backend that used to live in
// store/fstree/osfs: it is now part of this package.
func TestOSBackendRoundTrip(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewOSFS()
	if err != nil {
		t.Fatalf("NewOSFS: %v", err)
	}
	name := filepath.Join(dir, "hello.txt")

	f, err := fs.Create(name)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := f.Write([]byte("osfs content")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	data, err := fs.ReadFile(name)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(data) != "osfs content" {
		t.Fatalf("ReadFile = %q", data)
	}

	// The path conversion helpers came along with the backend.
	if got := OSToNative("/hello.txt"); got == "" {
		t.Fatal("ToNative returned an empty path")
	}
	if err := OSValidatePath("/hello.txt"); err != nil {
		t.Fatalf("ValidatePath: %v", err)
	}
}

// TestHTTPBackendServes exercises the net/http adapter that used to live in
// store/fstree/httpfs: it turns any Filer into an http.FileSystem.
func TestHTTPBackendServes(t *testing.T) {
	dir := t.TempDir()
	fs, err := NewOSFS()
	if err != nil {
		t.Fatalf("NewOSFS: %v", err)
	}
	name := filepath.Join(dir, "served.txt")
	f, err := fs.Create(name)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := f.Write([]byte("served content")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	server := httptest.NewServer(http.FileServer(NewHTTPFS(fs)))
	defer server.Close()

	resp, err := http.Get(server.URL + filepath.ToSlash(name))
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %s", resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if string(body) != "served content" {
		t.Fatalf("body = %q", body)
	}
}
