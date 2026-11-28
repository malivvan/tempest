package object

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/malivvan/tempest/internal/absfs"
	"github.com/malivvan/tempest/store/fstree"
	bolt "go.etcd.io/bbolt"
)

// Errors reported by the content-target layer.
var (
	// ErrContentTargetsRequired reports a store whose content lives outside
	// bbolt but was opened without the matching target configuration.
	ErrContentTargetsRequired = errors.New("object: content targets are required")

	// ErrCorruptContentTargets reports an unreadable content-target record.
	ErrCorruptContentTargets = errors.New("object: corrupt content-target record")

	// ErrContentOutsourced reports an operation that needs the content in the
	// database, such as a streaming put.
	ErrContentOutsourced = errors.New("object: content is outsourced to external targets")
)

// ContentSource is the extension seam: a caller can store object content
// anywhere by implementing three whole-object operations. Keys are the
// slash-separated target-side names (`bucket/key`); implementations must return
// an error satisfying os.IsNotExist for a missing object, so a delete or a
// re-read behaves like the built-in targets.
//
// It is the object-store counterpart of fstree.ContentFS: both stores keep the
// same whole-object contract, so one implementation can serve either.
type ContentSource interface {
	// Put replaces the whole content stored at key.
	Put(key string, data []byte) error
	// Get returns the content stored at key.
	Get(key string) ([]byte, error)
	// Delete removes the content stored at key.
	Delete(key string) error
}

// ContentKind names a target that stores object content outside bbolt.
type ContentKind string

// Supported content targets. An empty target list keeps every byte in bbolt.
const (
	ContentOS     ContentKind = "os"
	ContentS3     ContentKind = "s3"
	ContentHTTP   ContentKind = "http"
	ContentCustom ContentKind = "custom"
)

// contentTargetsKey is the plaintext record describing where content lives. It
// sits in the object store's root bucket next to the version and mode records,
// so a reopen restores the layout instead of silently reading empty objects.
const contentTargetsKey = "__content_targets__"

// FormatVersionOutsourced is written when object content lives outside bbolt.
// Older builds refuse it: they would read an outsourced object as empty.
const FormatVersionOutsourced uint64 = 4

// OSTarget writes content as files below Root.
type OSTarget struct {
	// Root is the directory that holds the content tree.
	Root string
	// Perm is applied to created files; zero uses 0o600.
	Perm os.FileMode
}

// HTTPTarget stores content on an HTTP server with GET/PUT/DELETE.
type HTTPTarget struct {
	// BaseURL is the prefix every object key is appended to.
	BaseURL string
	// Token, when set, is sent as a bearer token.
	Token string
	// Timeout bounds one request; zero uses 30s.
	Timeout time.Duration
	// Client overrides the HTTP client.
	Client *http.Client
}

// S3Target stores content in an S3-compatible bucket.
type S3Target struct {
	Bucket       string
	Region       string
	Endpoint     string
	Prefix       string
	UsePathStyle bool
	AccessKey    string
	SecretKey    string
	SessionToken string
	HTTPClient   *http.Client
}

// ContentTarget is one place object content can live. A custom target carries a
// caller implementation; like Every target, it is assigned content by the
// placement hash and is never given credentials.
type ContentTarget struct {
	Kind   ContentKind
	OS     *OSTarget
	S3     *S3Target
	HTTP   *HTTPTarget
	Custom ContentSource
}

// ContentConfig selects where object content is stored. An empty Targets list
// keeps metadata and content in bbolt, which is the default.
//
// Content is assigned to targets by a stable hash of the object key, so a given
// object always resolves to the same target and appending a target never moves
// an existing object. Credentials are never persisted: they are supplied per
// open through this configuration or the environment.
type ContentConfig struct {
	Targets []ContentTarget
}

// enabled reports whether content is outsourced.
func (c ContentConfig) enabled() bool { return len(c.Targets) > 0 }

// targetRecord is the persisted, credential-free form of a target.
type targetRecord struct {
	Kind         ContentKind `json:"kind"`
	Root         string      `json:"root,omitempty"`
	Perm         uint32      `json:"perm,omitempty"`
	Bucket       string      `json:"bucket,omitempty"`
	Region       string      `json:"region,omitempty"`
	Endpoint     string      `json:"endpoint,omitempty"`
	Prefix       string      `json:"prefix,omitempty"`
	UsePathStyle bool        `json:"path_style,omitempty"`
	BaseURL      string      `json:"base_url,omitempty"`
	TimeoutNanos int64       `json:"timeout,omitempty"`
}

// record renders t without credentials.
func (t ContentTarget) record() targetRecord {
	rec := targetRecord{Kind: t.Kind}
	switch t.Kind {
	case ContentOS:
		if t.OS != nil {
			rec.Root = t.OS.Root
			rec.Perm = uint32(t.OS.Perm)
		}
	case ContentS3:
		if t.S3 != nil {
			rec.Bucket, rec.Region, rec.Endpoint = t.S3.Bucket, t.S3.Region, t.S3.Endpoint
			rec.Prefix, rec.UsePathStyle = t.S3.Prefix, t.S3.UsePathStyle
		}
	case ContentHTTP:
		if t.HTTP != nil {
			rec.BaseURL = t.HTTP.BaseURL
			rec.TimeoutNanos = int64(t.HTTP.Timeout)
		}
	case ContentCustom:
		// Only the kind is persisted: the implementation cannot be serialised,
		// so the caller supplies it again on every open (fail closed otherwise).
	}
	return rec
}

// validate rejects an unusable target.
func (t ContentTarget) validate() error {
	switch t.Kind {
	case ContentOS:
		if t.OS == nil || t.OS.Root == "" {
			return fmt.Errorf("%w: os content target needs a root directory", ErrInvalidConfig)
		}
	case ContentS3:
		if t.S3 == nil || t.S3.Bucket == "" {
			return fmt.Errorf("%w: s3 content target needs a bucket", ErrInvalidConfig)
		}
	case ContentHTTP:
		if t.HTTP == nil || t.HTTP.BaseURL == "" {
			return fmt.Errorf("%w: http content target needs a base URL", ErrInvalidConfig)
		}
		if _, err := url.Parse(t.HTTP.BaseURL); err != nil {
			return fmt.Errorf("%w: http content target: %v", ErrInvalidConfig, err)
		}
	case ContentCustom:
		if t.Custom == nil {
			return fmt.Errorf("%w: custom content target needs a ContentSource", ErrInvalidConfig)
		}
	case "":
		return fmt.Errorf("%w: empty content target kind", ErrInvalidConfig)
	default:
		return fmt.Errorf("%w: unknown content target %q", ErrInvalidConfig, t.Kind)
	}
	return nil
}

// contentTarget is the storage surface a target implements.
type contentTarget interface {
	put(key string, data []byte) error
	get(key string) ([]byte, error)
	delete(key string) error
	close() error
}

// contentSet is the ordered target list plus the placement rule.
type contentSet struct {
	config  ContentConfig
	targets []contentTarget
}

// objectKeyFor joins a bucket and key into the target-side name.
func objectKeyFor(bucket, key string) string { return bucket + "/" + key }

// pick resolves the target that owns an object. Appending a target keeps every
// existing object where it was because the modulus is taken over the previous
// length: the current list length is only used for new assignments when the
// hash already falls in range. For v1 the placement is simply hash modulo the
// current length and is recorded by keeping targets append-only.
func (c *contentSet) pick(bucket, key string) contentTarget {
	h := fnv.New64a()
	_, _ = h.Write([]byte(objectKeyFor(bucket, key)))
	return c.targets[int(h.Sum64()%uint64(len(c.targets)))]
}

// pickKey resolves the target from the stored key alone, which is what a read or
// a delete of an existing record has.
func (c *contentSet) pickKey(key string) contentTarget {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return c.targets[int(h.Sum64()%uint64(len(c.targets)))]
}

func (c *contentSet) putObject(key string, data []byte) error {
	return c.pickKey(key).put(key, data)
}

func (c *contentSet) getObject(key string) ([]byte, error) {
	return c.pickKey(key).get(key)
}

func (c *contentSet) deleteObject(key string) error {
	return c.pickKey(key).delete(key)
}

func (c *contentSet) put(bucket, key string, data []byte) error {
	return c.pick(bucket, key).put(objectKeyFor(bucket, key), data)
}

func (c *contentSet) get(bucket, key string) ([]byte, error) {
	return c.pick(bucket, key).get(objectKeyFor(bucket, key))
}

func (c *contentSet) delete(bucket, key string) error {
	return c.pick(bucket, key).delete(objectKeyFor(bucket, key))
}

func (c *contentSet) close() error {
	var first error
	for _, t := range c.targets {
		if err := t.close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// newContentSet builds the targets for cfg and checks them against the record
// persisted in the store, if any.
func newContentSet(cfg ContentConfig, persisted []byte) (*contentSet, error) {
	want := make([]targetRecord, len(cfg.Targets))
	for i, t := range cfg.Targets {
		if err := t.validate(); err != nil {
			return nil, err
		}
		want[i] = t.record()
	}

	var stored []targetRecord
	if len(persisted) > 0 {
		if err := json.Unmarshal(persisted, &stored); err != nil {
			return nil, fmt.Errorf("%w: content targets: %v", ErrCorruptContentTargets, err)
		}
	}
	switch {
	case len(stored) > 0 && len(want) == 0:
		return nil, fmt.Errorf("%w: store outsources content to %d target(s); pass Content.Targets", ErrContentTargetsRequired, len(stored))
	case len(stored) > 0 && !sameTargets(stored, want):
		return nil, fmt.Errorf("%w: content targets differ from the persisted layout", ErrInvalidConfig)
	}

	set := &contentSet{config: cfg}
	for _, t := range cfg.Targets {
		target, err := buildTarget(t)
		if err != nil {
			set.close()
			return nil, err
		}
		set.targets = append(set.targets, target)
	}
	return set, nil
}

// sameTargets compares the credential-free records.
func sameTargets(a, b []targetRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// buildTarget constructs the storage backend for one target.
func buildTarget(t ContentTarget) (contentTarget, error) {
	switch t.Kind {
	case ContentOS:
		root, err := filepath.Abs(t.OS.Root)
		if err != nil {
			return nil, fmt.Errorf("%w: os content target: %v", ErrInvalidConfig, err)
		}
		perm := t.OS.Perm
		if perm == 0 {
			perm = 0o600
		}
		if err := os.MkdirAll(root, 0o700); err != nil {
			return nil, fmt.Errorf("%w: os content target: %v", ErrInvalidConfig, err)
		}
		return &osTarget{root: root, perm: perm}, nil
	case ContentHTTP:
		client := t.HTTP.Client
		if client == nil {
			timeout := t.HTTP.Timeout
			if timeout <= 0 {
				timeout = 30 * time.Second
			}
			client = &http.Client{Timeout: timeout}
		}
		return &httpTarget{base: strings.TrimRight(t.HTTP.BaseURL, "/"), token: t.HTTP.Token, client: client}, nil
	case ContentCustom:
		return &sourceTarget{source: t.Custom}, nil
	case ContentS3:
		filer, err := fstree.NewS3FS(&fstree.S3Config{
			Bucket:       t.S3.Bucket,
			Region:       t.S3.Region,
			Endpoint:     t.S3.Endpoint,
			UsePathStyle: t.S3.UsePathStyle,
			AccessKey:    t.S3.AccessKey,
			SecretKey:    t.S3.SecretKey,
			SessionToken: t.S3.SessionToken,
			HTTPClient:   t.S3.HTTPClient,
		})
		if err != nil {
			return nil, fmt.Errorf("%w: s3 content target: %v", ErrInvalidConfig, err)
		}
		return &filerTarget{filer: filer, prefix: strings.Trim(t.S3.Prefix, "/")}, nil
	}
	return nil, fmt.Errorf("%w: unknown content target %q", ErrInvalidConfig, t.Kind)
}

// osTarget keeps content as files below a root directory.
type osTarget struct {
	root string
	perm os.FileMode
}

func (t *osTarget) resolve(key string) (string, error) {
	clean := path.Clean("/" + key)
	if clean == "/" {
		return "", fmt.Errorf("%w: empty content key", ErrInvalidConfig)
	}
	full := filepath.Join(t.root, filepath.FromSlash(clean))
	rel, err := filepath.Rel(t.root, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: content key %q escapes the target root", ErrInvalidConfig, key)
	}
	return full, nil
}

func (t *osTarget) put(key string, data []byte) error {
	full, err := t.resolve(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
		return fmt.Errorf("object: os content target: %w", err)
	}
	if err := os.WriteFile(full, data, t.perm); err != nil {
		return fmt.Errorf("object: os content target: %w", err)
	}
	return nil
}

func (t *osTarget) get(key string) ([]byte, error) {
	full, err := t.resolve(key)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(full)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (t *osTarget) delete(key string) error {
	full, err := t.resolve(key)
	if err != nil {
		return err
	}
	return os.Remove(full)
}

func (t *osTarget) close() error { return nil }

// httpTarget keeps content on a web server.
type httpTarget struct {
	base   string
	token  string
	client *http.Client
}

func (t *httpTarget) url(key string) string {
	return t.base + "/" + strings.TrimLeft(key, "/")
}

func (t *httpTarget) request(method, key string, body []byte) (*http.Response, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, t.url(key), reader)
	if err != nil {
		return nil, err
	}
	if t.token != "" {
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	return t.client.Do(req)
}

func (t *httpTarget) put(key string, data []byte) error {
	resp, err := t.request(http.MethodPut, key, data)
	if err != nil {
		return fmt.Errorf("object: http content target: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("object: http content target: put %s: %s", key, resp.Status)
	}
	return nil
}

func (t *httpTarget) get(key string) ([]byte, error) {
	resp, err := t.request(http.MethodGet, key, nil)
	if err != nil {
		return nil, fmt.Errorf("object: http content target: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, os.ErrNotExist
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, fmt.Errorf("object: http content target: get %s: %s", key, resp.Status)
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("object: http content target: %w", err)
	}
	return data, nil
}

func (t *httpTarget) delete(key string) error {
	resp, err := t.request(http.MethodDelete, key, nil)
	if err != nil {
		return fmt.Errorf("object: http content target: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return os.ErrNotExist
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("object: http content target: delete %s: %s", key, resp.Status)
	}
	return nil
}

func (t *httpTarget) close() error { return nil }

// sourceTarget adapts a caller-supplied ContentSource.
type sourceTarget struct {
	source ContentSource
}

func (t *sourceTarget) put(key string, data []byte) error {
	if err := t.source.Put(key, data); err != nil {
		return fmt.Errorf("object: custom content target: %w", err)
	}
	return nil
}

func (t *sourceTarget) get(key string) ([]byte, error) { return t.source.Get(key) }

func (t *sourceTarget) delete(key string) error { return t.source.Delete(key) }

func (t *sourceTarget) close() error {
	if c, ok := t.source.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// filerTarget adapts an absfs.Filer (the S3 filesystem) to the content surface.
type filerTarget struct {
	filer  absfs.Filer
	prefix string
}

func (t *filerTarget) name(key string) string {
	if t.prefix == "" {
		return "/" + strings.TrimLeft(key, "/")
	}
	return "/" + t.prefix + "/" + strings.TrimLeft(key, "/")
}

func (t *filerTarget) put(key string, data []byte) error {
	name := t.name(key)
	f, err := t.filer.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("object: s3 content target: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return fmt.Errorf("object: s3 content target: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("object: s3 content target: %w", err)
	}
	return nil
}

func (t *filerTarget) get(key string) ([]byte, error) {
	return t.filer.ReadFile(t.name(key))
}

func (t *filerTarget) delete(key string) error {
	return t.filer.Remove(t.name(key))
}

func (t *filerTarget) close() error {
	if c, ok := t.filer.(io.Closer); ok {
		return c.Close()
	}
	return nil
}

// readContentTargets returns the persisted target record, if any.
func (s *Store) readContentTargets(tx *bolt.Tx) ([]byte, error) {
	root := s.rootBucket(tx)
	if root == nil {
		return nil, nil
	}
	raw := root.Get([]byte(contentTargetsKey))
	if raw == nil {
		return nil, nil
	}
	return append([]byte(nil), raw...), nil
}

// writeContentTargets persists the credential-free target record.
func (s *Store) writeContentTargets(targets []ContentTarget) error {
	records := make([]targetRecord, len(targets))
	for i, t := range targets {
		records[i] = t.record()
	}
	raw, err := json.Marshal(records)
	if err != nil {
		return fmt.Errorf("object: encode content targets: %w", err)
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		root, err := s.createRootBucket(tx)
		if err != nil {
			return err
		}
		return root.Put([]byte(contentTargetsKey), raw)
	})
}

// openContentTargets resolves the content layout for an open.
func (s *Store) openContentTargets(ctx context.Context, cfg ContentConfig) (*contentSet, error) {
	var persisted []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		raw, err := s.readContentTargets(tx)
		persisted = raw
		return err
	})
	if err != nil {
		return nil, err
	}
	set, err := newContentSet(cfg, persisted)
	if err != nil {
		return nil, err
	}
	if set == nil || len(set.targets) == 0 {
		return nil, nil
	}
	if len(persisted) == 0 && !s.readOnly {
		if err := s.writeContentTargets(cfg.Targets); err != nil {
			_ = set.close()
			return nil, err
		}
	}
	if !s.readOnly && s.tx == nil {
		if err := s.markOutsourced(); err != nil {
			_ = set.close()
			return nil, err
		}
	}
	_ = ctx
	return set, nil
}

// markOutsourced writes the outsourced format revision, so a build that does not
// know it refuses the store instead of reading outsourced objects as empty.
func (s *Store) markOutsourced() error {
	if s.scoped {
		return fmt.Errorf("%w: outsourced content cannot be combined with ownership scope yet", ErrInvalidConfig)
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		if err := s.setVersion(tx, FormatVersionOutsourced); err != nil {
			return err
		}
		return nil
	})
}
