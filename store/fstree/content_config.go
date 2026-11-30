package fstree

import (
	"fmt"
	"hash/fnv"
	"os"
	"strings"

	binco "github.com/malivvan/tempest/internal/binco"
)

// ContentKind names a content backend that can be written into the store and
// rebuilt on open.
// binco:
type ContentKind string

// The persisted backends. A caller-supplied ContentFS has no kind: it cannot be
// serialised, so it stays an open-time value (see OpenWithContentFS).
const (
	ContentOS   ContentKind = "os"
	ContentHTTP ContentKind = "http"
	ContentS3   ContentKind = "s3"
)

// ContentTarget is one persisted backend description. It holds no secret: S3
// credentials come from the environment on every open.
// binco:
type ContentTarget struct {
	Kind ContentKind `json:"kind"`
	// OS: the directory that holds the content tree.
	Root string `json:"root,omitempty"`
	// OS: the permission applied to created files (zero means 0o600).
	Perm os.FileMode `json:"perm,omitempty"`
	// HTTP: the base URL every content key is appended to.
	BaseURL string `json:"base_url,omitempty"`
	// S3: addressing and credentials-by-environment.
	Bucket       string `json:"bucket,omitempty"`
	Region       string `json:"region,omitempty"`
	Endpoint     string `json:"endpoint,omitempty"`
	Prefix       string `json:"prefix,omitempty"`
	UsePathStyle bool   `json:"path_style,omitempty"`
}

// ContentConfig describes where a filesystem's content lives. An empty Targets
// slice keeps content in the database, which is the default and leaves the
// on-disk layout byte-identical.
//
// Content is assigned to a target by a stable hash of its key, so a given file
// always resolves to the same target and appending a target never moves an
// existing file.
// binco:
type ContentConfig struct {
	Targets []ContentTarget `json:"targets,omitempty"`
}

// Enabled reports whether content is outsourced.
func (c ContentConfig) Enabled() bool { return len(c.Targets) > 0 }

// validate rejects an unusable target.
func (t ContentTarget) validate() error {
	switch t.Kind {
	case ContentOS:
		if t.Root == "" {
			return fmt.Errorf("%w: os content target needs a root directory", ErrInvalidConfig)
		}
	case ContentHTTP:
		if t.BaseURL == "" {
			return fmt.Errorf("%w: http content target needs a base URL", ErrInvalidConfig)
		}
	case ContentS3:
		if t.Bucket == "" {
			return fmt.Errorf("%w: s3 content target needs a bucket", ErrInvalidConfig)
		}
	case "":
		return fmt.Errorf("%w: empty content target kind", ErrInvalidConfig)
	default:
		return fmt.Errorf("%w: unknown content target %q", ErrInvalidConfig, t.Kind)
	}
	return nil
}

// validate checks every target.
func (c ContentConfig) validate() error {
	for i, target := range c.Targets {
		if err := target.validate(); err != nil {
			return fmt.Errorf("content target %d: %w", i, err)
		}
	}
	return nil
}

// Encode renders the layout as the record stored inside the filesystem. It is
// stable: the same configuration always produces the same bytes.
func (c ContentConfig) Encode() ([]byte, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	return binco.Encode(ContentConfigByteCodec, c)
}

// DecodeContentConfig parses a stored record.
func DecodeContentConfig(raw []byte) (ContentConfig, error) {
	var cfg ContentConfig
	if err := binco.DecodeInto(ContentConfigByteCodec, raw, &cfg); err != nil {
		return ContentConfig{}, fmt.Errorf("%w: content layout: %v", ErrInvalidConfig, err)
	}
	if err := cfg.validate(); err != nil {
		return ContentConfig{}, err
	}
	return cfg, nil
}

// sameConfig reports whether two layouts describe the same backends.
func sameConfig(a, b ContentConfig) bool {
	if len(a.Targets) != len(b.Targets) {
		return false
	}
	for i := range a.Targets {
		if a.Targets[i] != b.Targets[i] {
			return false
		}
	}
	return true
}

// ContentFS builds the backend set. Every target becomes a ContentFS, and the
// returned value assigns each key to exactly one of them.
func (c ContentConfig) ContentFS() (ContentFS, error) {
	if len(c.Targets) == 0 {
		return nil, nil
	}
	if err := c.validate(); err != nil {
		return nil, err
	}
	set := &multiContentFS{targets: make([]ContentFS, 0, len(c.Targets))}
	for _, target := range c.Targets {
		backend, err := target.contentFS()
		if err != nil {
			return nil, err
		}
		set.targets = append(set.targets, backend)
	}
	return set, nil
}

// contentFS builds one backend.
func (t ContentTarget) contentFS() (ContentFS, error) {
	switch t.Kind {
	case ContentOS:
		return OSContentFS(t.Root, t.Perm)
	case ContentHTTP:
		return HTTPContentFS(t.BaseURL, nil), nil
	case ContentS3:
		filer, err := NewS3FS(&S3Config{
			Bucket:       t.Bucket,
			Region:       t.Region,
			Endpoint:     t.Endpoint,
			UsePathStyle: t.UsePathStyle,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: s3 content target: %v", ErrInvalidConfig, err)
		}
		return &prefixedContentFS{inner: FilerContentFS(filer), prefix: strings.Trim(t.Prefix, "/")}, nil
	}
	return nil, fmt.Errorf("%w: unknown content target %q", ErrInvalidConfig, t.Kind)
}

// multiContentFS places content across the configured targets.
type multiContentFS struct {
	targets []ContentFS
}

// pick resolves the target that owns a content key.
func (m *multiContentFS) pick(name string) ContentFS {
	h := fnv.New64a()
	_, _ = h.Write([]byte(name))
	return m.targets[int(h.Sum64()%uint64(len(m.targets)))]
}

func (m *multiContentFS) ReadFile(name string) ([]byte, error) {
	return m.pick(name).ReadFile(name)
}

func (m *multiContentFS) WriteFile(name string, data []byte, perm os.FileMode) error {
	return m.pick(name).WriteFile(name, data, perm)
}

func (m *multiContentFS) Remove(name string) error {
	return m.pick(name).Remove(name)
}

// prefixedContentFS puts every key under a prefix, which is how an S3 target
// shares a bucket with other data.
type prefixedContentFS struct {
	inner  ContentFS
	prefix string
}

func (p *prefixedContentFS) name(key string) string {
	if p.prefix == "" {
		return key
	}
	return "/" + p.prefix + "/" + strings.TrimLeft(key, "/")
}

func (p *prefixedContentFS) ReadFile(name string) ([]byte, error) {
	return p.inner.ReadFile(p.name(name))
}

func (p *prefixedContentFS) WriteFile(name string, data []byte, perm os.FileMode) error {
	return p.inner.WriteFile(p.name(name), data, perm)
}

func (p *prefixedContentFS) Remove(name string) error {
	return p.inner.Remove(p.name(name))
}

// compile-time assertions.
var (
	_ ContentFS = (*multiContentFS)(nil)
	_ ContentFS = (*prefixedContentFS)(nil)
)
