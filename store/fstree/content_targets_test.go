package fstree

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestOSContentFS(t *testing.T) {
	root := filepath.Join(t.TempDir(), "content")
	fs, err := OSContentFS(root, 0)
	if err != nil {
		t.Fatalf("OSContentFS: %v", err)
	}
	if err := fs.WriteFile("/inodes/12/34", []byte("sealed"), 0); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	onDisk, err := os.ReadFile(filepath.Join(root, "inodes", "12", "34"))
	if err != nil || string(onDisk) != "sealed" {
		t.Fatalf("target file = %q, %v", onDisk, err)
	}
	data, err := fs.ReadFile("/inodes/12/34")
	if err != nil || string(data) != "sealed" {
		t.Fatalf("ReadFile = %q, %v", data, err)
	}
	// Traversal never escapes the root.
	if err := fs.WriteFile("../escape", []byte("x"), 0); err == nil {
		t.Fatal("WriteFile accepted a traversal key")
	}
	if err := fs.Remove("/inodes/12/34"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := fs.ReadFile("/inodes/12/34"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadFile after Remove = %v, want os.ErrNotExist", err)
	}
}

func TestHTTPContentFS(t *testing.T) {
	var mu sync.Mutex
	files := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.Method {
		case http.MethodPut:
			var buf bytes.Buffer
			_, _ = buf.ReadFrom(r.Body)
			files[r.URL.Path] = buf.Bytes()
		case http.MethodGet:
			data, ok := files[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		case http.MethodDelete:
			if _, ok := files[r.URL.Path]; !ok {
				http.NotFound(w, r)
				return
			}
			delete(files, r.URL.Path)
		}
	}))
	defer server.Close()

	fs := HTTPContentFS(server.URL, nil)
	if err := fs.WriteFile("/inodes/7", []byte("remote"), 0); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	data, err := fs.ReadFile("/inodes/7")
	if err != nil || string(data) != "remote" {
		t.Fatalf("ReadFile = %q, %v", data, err)
	}
	if err := fs.Remove("/inodes/7"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := fs.ReadFile("/inodes/7"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadFile after Remove = %v, want os.ErrNotExist", err)
	}
}

func TestFilerContentFS(t *testing.T) {
	dir := t.TempDir()
	osfs, err := NewOSFS()
	if err != nil {
		t.Fatalf("NewOSFS: %v", err)
	}
	fs := FilerContentFS(osfs)
	name := filepath.Join(dir, "nested", "file")
	if err := fs.WriteFile(name, []byte("filer"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	data, err := fs.ReadFile(name)
	if err != nil || string(data) != "filer" {
		t.Fatalf("ReadFile = %q, %v", data, err)
	}
	if err := fs.Remove(name); err != nil {
		t.Fatalf("Remove: %v", err)
	}
}
