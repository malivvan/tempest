package fstree

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/malivvan/tempest/blobutil"
)

// The ContentFS seam accepts anything that stores whole objects. These helpers
// supply the backends tempest ships, so a caller does not have to write them.

// OSContentFS stores file content as files below root. Content keys are
// slash-separated virtual paths such as "/inodes/12"; a key that would escape
// root is rejected rather than cleaned into a sibling directory.
func OSContentFS(root string, perm os.FileMode) (ContentFS, error) {
	if root == "" {
		return nil, fmt.Errorf("%w: content root is required", ErrInvalidConfig)
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("%w: content root: %v", ErrInvalidConfig, err)
	}
	if perm == 0 {
		perm = 0o600
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("%w: content root: %v", ErrInvalidConfig, err)
	}
	return &osContentFS{root: abs, perm: perm}, nil
}

type osContentFS struct {
	root string
	perm os.FileMode
}

func (c *osContentFS) resolve(name string) (string, error) {
	// A ".." segment is rejected rather than cleaned away: a caller that writes
	// one made a mistake, and the content key is a virtual path.
	for _, seg := range strings.Split(name, "/") {
		if seg == ".." {
			return "", fmt.Errorf("%w: content name %q escapes the root", ErrInvalidConfig, name)
		}
	}
	clean := path.Clean("/" + name)
	if clean == "/" {
		return "", fmt.Errorf("%w: empty content name", ErrInvalidConfig)
	}
	full := filepath.Join(c.root, filepath.FromSlash(clean))
	rel, err := filepath.Rel(c.root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: content name %q escapes the root", ErrInvalidConfig, name)
	}
	return full, nil
}

func (c *osContentFS) ReadFile(name string) ([]byte, error) {
	full, err := c.resolve(name)
	if err != nil {
		return nil, err
	}
	return os.ReadFile(full)
}

func (c *osContentFS) WriteFile(name string, data []byte, _ os.FileMode) error {
	full, err := c.resolve(name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return err
	}
	return os.WriteFile(full, data, c.perm)
}

func (c *osContentFS) Remove(name string) error {
	full, err := c.resolve(name)
	if err != nil {
		return err
	}
	return os.Remove(full)
}

// HTTPContentFS stores file content on a web server that answers GET, PUT and
// DELETE for "<base>/<key>". A missing object must answer 404 so the store can
// treat it as empty content.
func HTTPContentFS(baseURL string, client *http.Client) ContentFS {
	if client == nil {
		client = &http.Client{}
	}
	return &httpContentFS{base: strings.TrimRight(baseURL, "/"), client: client}
}

type httpContentFS struct {
	base   string
	client *http.Client
}

func (c *httpContentFS) url(name string) string {
	return c.base + "/" + strings.TrimLeft(name, "/")
}

func (c *httpContentFS) ReadFile(name string) ([]byte, error) {
	resp, err := c.client.Get(c.url(name))
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, os.ErrNotExist
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("fstree: content GET %s: %s", name, resp.Status)
	}
	return io.ReadAll(resp.Body)
}

func (c *httpContentFS) WriteFile(name string, data []byte, _ os.FileMode) error {
	req, err := http.NewRequest(http.MethodPut, c.url(name), bytes.NewReader(data))
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("fstree: content PUT %s: %s", name, resp.Status)
	}
	return nil
}

func (c *httpContentFS) Remove(name string) error {
	req, err := http.NewRequest(http.MethodDelete, c.url(name), nil)
	if err != nil {
		return err
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return os.ErrNotExist
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("fstree: content DELETE %s: %s", name, resp.Status)
	}
	return nil
}

// FilerContentFS adapts any blobutil.Filer, including the in-package S3FS and
// OSFS, to the content seam: WriteFile creates the parents it needs, reads and
// removes go straight through.
func FilerContentFS(filer blobutil.Filer) ContentFS {
	if filer == nil {
		return nil
	}
	return &filerContentFS{filer: filer}
}

type filerContentFS struct {
	filer blobutil.Filer
}

func (c *filerContentFS) ReadFile(name string) ([]byte, error) {
	return c.filer.ReadFile(name)
}

func (c *filerContentFS) WriteFile(name string, data []byte, perm os.FileMode) error {
	if dir := path.Dir(name); dir != "/" && dir != "." {
		if err := c.mkdirAll(dir); err != nil {
			return err
		}
	}
	if perm == 0 {
		perm = 0o600
	}
	f, err := c.filer.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func (c *filerContentFS) mkdirAll(dir string) error {
	if err := c.filer.Mkdir(dir, 0o700); err == nil || os.IsExist(err) {
		return nil
	}
	parent := path.Dir(dir)
	if parent != "/" && parent != "." {
		if err := c.mkdirAll(parent); err != nil {
			return err
		}
	}
	if err := c.filer.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
		return err
	}
	return nil
}

func (c *filerContentFS) Remove(name string) error {
	return c.filer.Remove(name)
}

// compile-time assertion that the shipped helpers satisfy the seam.
var (
	_ ContentFS = (*osContentFS)(nil)
	_ ContentFS = (*httpContentFS)(nil)
	_ ContentFS = (*filerContentFS)(nil)
)
