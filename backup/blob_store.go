// BlobStore adapts tempest's object store to ObjectStore.
//
// The snapshotter is written against a prefix-keyed object store: List/Get/Put/
// Delete/Stat all take one key, and snapshot artifacts live under a reserved
// sub-prefix of the application's data prefix. The object store is
// bucket-scoped, so this adapter fixes the bucket and forwards keys unchanged.
//
// Keeping the adapter separate from the snapshotter means the core stays testable
// against an in-memory double and has no opinion about where bytes live.
package backup

import (
	"context"
	"io"

	"github.com/malivvan/tempest/store/object"
)

// BlobStore is a ObjectStore over one bucket of the object store.
type BlobStore struct {
	objects *object.Store
	bucket  string
}

// New returns a BlobStore bound to bucket. A nil object store is allowed; every
// method then reports an error rather than panicking, so a caller can construct
// the adapter before its database is open.
func NewBlobStore(b *object.Store, bucket string) *BlobStore {
	return &BlobStore{objects: b, bucket: bucket}
}

// Bucket reports the bucket every key is resolved in.
func (s *BlobStore) Bucket() string { return s.bucket }

// List returns every object under prefix, recursively.
func (s *BlobStore) List(ctx context.Context, prefix string) ([]ObjectInfo, error) {
	if s == nil || s.objects == nil {
		return nil, ErrNotConfigured
	}
	infos, err := s.objects.List(ctx, s.bucket, prefix)
	if err != nil {
		return nil, err
	}
	out := make([]ObjectInfo, 0, len(infos))
	for _, i := range infos {
		out = append(out, ObjectInfo{Key: i.Key, Size: i.Size, ETag: i.ETag})
	}
	return out, nil
}

// Get opens key for reading. The caller must Close the reader.
func (s *BlobStore) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	if s == nil || s.objects == nil {
		return nil, ErrNotConfigured
	}
	rc, _, err := s.objects.Get(ctx, s.bucket, key)
	return rc, err
}

// Put writes r to key.
func (s *BlobStore) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	if s == nil || s.objects == nil {
		return ErrNotConfigured
	}
	_, err := s.objects.Put(ctx, s.bucket, key, r, size, contentType)
	return err
}

// Delete removes key. A missing object is a no-op.
func (s *BlobStore) Delete(ctx context.Context, key string) error {
	if s == nil || s.objects == nil {
		return ErrNotConfigured
	}
	return s.objects.Delete(ctx, s.bucket, key)
}

// Stat reports key's metadata. The bool reports existence.
func (s *BlobStore) Stat(ctx context.Context, key string) (ObjectInfo, bool, error) {
	if s == nil || s.objects == nil {
		return ObjectInfo{}, false, ErrNotConfigured
	}
	info, ok, err := s.objects.Stat(ctx, s.bucket, key)
	if err != nil {
		return ObjectInfo{}, false, err
	}
	return ObjectInfo{Key: info.Key, Size: info.Size, ETag: info.ETag}, ok, nil
}
