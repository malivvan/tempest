package fstree

import (
	"os"
	"path"
	"strings"

	"github.com/malivvan/tempest/metrics"
	bolt "go.etcd.io/bbolt"
)

var buckets = []string{"state", "inodes", "data", "symlinks", direntsBucketName}

// 0 is nil for iNode ids
var nilIno uint64

// fsBucket provides a unified interface to a potentally nested bucket in which
// the fs buckets can be found.
type fsBucket struct {
	state     *bolt.Bucket
	inodes    *bolt.Bucket
	data      *bolt.Bucket
	symlinks  *bolt.Bucket
	chunks    *bolt.Bucket     // Optional chunked-content bucket
	chunkmap  *bolt.Bucket     // Optional content-addressed chunk lists (dedupe)
	chunkrefs *bolt.Bucket     // Optional chunk reference counts (dedupe)
	dirents   *bolt.Bucket     // Optional per-entry directory keys
	cache     *inodeCache      // Optional cache for read operations
	enc       *encState        // nil when encryption is disabled
	obs       metrics.Observer // Optional metrics sink for chunk activity
	parent    bucketer         // parent of the fs buckets, for lazy bucket creation
}

type bucketer interface {
	Bucket([]byte) *bolt.Bucket
	CreateBucketIfNotExists([]byte) (*bolt.Bucket, error)
}

// newFsBucket creats a new fsBucket without cache support.
// For cache-aware operations, use newFsBucketWithCache.
func newFsBucket(b bucketer) *fsBucket {
	return newFsBucketWithCache(b, nil)
}

// newFsBucketWithCache creates a new fsBucket with optional cache support. It
// keeps opening the chunks bucket, which generic callers may inspect.
func newFsBucketWithCache(b bucketer, cache *inodeCache) *fsBucket {
	return newFsBucketWithCacheOpts(b, cache, true)
}

// newFsBucketWithCacheOpts creates a new fsBucket, opening the chunks bucket
// only when the store actually uses chunked content. The observer is taken
// from the cache when one is present, so chunk metrics follow the same sink.
func newFsBucketWithCacheOpts(b bucketer, cache *inodeCache, withChunks bool) *fsBucket {
	state := b.Bucket([]byte("state"))
	if state == nil {
		return nil
	}
	inodes := b.Bucket([]byte("inodes"))
	if inodes == nil {
		return nil
	}
	data := b.Bucket([]byte("data"))
	if data == nil {
		return nil
	}
	symlinks := b.Bucket([]byte("symlinks"))
	if symlinks == nil {
		return nil
	}
	var chunks *bolt.Bucket
	if withChunks {
		chunks = b.Bucket([]byte("chunks"))
	}

	var obs metrics.Observer
	if cache != nil {
		obs = cache.obs
	}

	return &fsBucket{
		state:     state,
		inodes:    inodes,
		data:      data,
		symlinks:  symlinks,
		chunks:    chunks,
		chunkmap:  b.Bucket([]byte(chunkMapBucketName)),
		chunkrefs: b.Bucket([]byte(chunkRefsBucketName)),
		dirents:   b.Bucket([]byte(direntsBucketName)),
		cache:     cache,
		obs:       obs,
		parent:    b,
	}
}

// NextInode returns the next iNode id (Ino), or an error.
func (f *fsBucket) NextInode() (uint64, error) {
	return f.inodes.NextSequence()
}

// InodeInit initializes the `inodes` bucket if necessary. This is done
// because iNode 0 represents the `nil` iNode. An empty iNode is written to
// the `inodes` bucket to cause boltdb to increment the `NextSequence` counter
// to 1.
func (f *fsBucket) InodeInit() error {
	if f.state.Get([]byte("inodes_initialized")) != nil {
		return nil
	}
	node := newInode(os.ModeDir | 0755)
	node.countUp() // iNode garbage collector should not remove nil, or root
	for count := 2 - f.inodes.Stats().KeyN; count > 0; count-- {
		node.Ino = uint64(2 - count)
		err := f.PutInode(node.Ino, node)
		if err != nil {
			return err
		}
	}
	return f.state.Put([]byte("inodes_initialized"), []byte{1})
}

// bucketInit initializes the necessary buckets for fs in the possibly nested
// path defined by `bucketpath`. `bucketpath` can be an empty string, or a slash
// delimited path of nested buckets within which to create the fs buckets.
// splitBucketPath splits a slash-delimited bucket path into its non-empty
// components.
func splitBucketPath(bucketpath string) []string {
	names := strings.Split(strings.Trim(path.Clean(bucketpath), "/"), "/")
	parts := make([]string, 0, len(names))
	for _, name := range names {
		if name == "" || name == "." {
			continue
		}
		parts = append(parts, name)
	}
	return parts
}

// openBucketParts opens a pre-split bucket path. FS keeps its components once
// instead of re-splitting the path in every transaction.
func openBucketParts(tx *bolt.Tx, parts []string) (bucketer, error) {
	var b bucketer = tx
	for _, name := range parts {
		bucket := b.Bucket([]byte(name))
		if bucket == nil {
			return nil, os.ErrNotExist
		}
		b = bucket
	}
	return b, nil
}

func bucketInit(tx *bolt.Tx, bucketpath string) error {
	// create top level buckets
	/*
		if bucketpath == "" {
			for _, name := range buckets {
				_, err := tx.CreateBucketIfNotExists([]byte(name))
				if err != nil {
					return err
				}
			}
			return nil
		}
	*/

	var err error
	var b bucketer
	b = tx

	// create nested buckets
	for _, name := range splitBucketPath(bucketpath) {
		b, err = b.CreateBucketIfNotExists([]byte(name))
		if err != nil {
			return err
		}
	}

	for _, name := range buckets {
		_, err := b.CreateBucketIfNotExists([]byte(name))
		if err != nil {
			return err
		}
	}

	return nil
}

// openBucket opens a possibly nested bucket defined as a slash delimited path
// in bucketpath.
func openBucket(tx *bolt.Tx, bucketpath string) (bucketer, error) {
	return openBucketParts(tx, splitBucketPath(bucketpath))
}

// LoadOrSet loads the value stored in `key` from the `state` bucket, or sets
// it to `value` if `key` is empty.
func (f *fsBucket) LoadOrSet(key string, value []byte) ([]byte, error) {
	data := f.state.Get([]byte(key))
	if data != nil {
		return data, nil
	}

	err := f.state.Put([]byte(key), value)
	return value, err
}

// PutInode stores an iNode to the given `ino`. If `ino` is `nilIno` then the
// node is saved as the next ino. `node.Ino` will be set to the ino underwhich
// the node is saved, wether that be the `ino` argument or a newly generated
// id. The node is also updated in the cache if available.
func (f *fsBucket) PutInode(ino uint64, node *iNode) error {
	var err error
	if ino == 0 {
		ino, err = f.NextInode()
		if err != nil {
			return err
		}
	}
	node.Ino = ino
	err = f.encodeNode(ino, node)
	if err != nil {
		return err
	}

	// Update cache with clean node (since we just persisted it)
	if f.cache != nil {
		f.cache.Put(ino, node, false)
	}

	return nil
}

// GetInode returns the stored iNode for the given `ino` id, or an error.
// It first checks the cache if available, and falls back to loading from disk.
func (f *fsBucket) GetInode(ino uint64) (*iNode, error) {
	if ino == nilIno {
		return nil, errInvalidIno
	}

	// Try to get from cache first
	if f.cache != nil {
		if node := f.cache.Get(ino); node != nil {
			return node, nil
		}
	}

	// Load from disk
	node := newInode(0)
	err := f.decodeNode(ino, node)
	if err != nil {
		return nil, err
	}

	// Cache the loaded node
	if f.cache != nil {
		f.cache.Put(ino, node, false)
	}

	return node, nil
}

// getInodeShared returns a cached inode without copying it. The caller must
// not mutate the returned node.
func (f *fsBucket) getInodeShared(ino uint64) (*iNode, error) {
	if ino == nilIno {
		return nil, errInvalidIno
	}

	if f.cache != nil {
		if node := f.cache.GetShared(ino); node != nil {
			return node, nil
		}
	}

	node := newInode(0)
	if err := f.decodeNode(ino, node); err != nil {
		return nil, err
	}
	if f.cache != nil {
		f.cache.Put(ino, node, false)
	}
	return node, nil
}

// Get returns the state value for the given` key`.
func (f *fsBucket) Get(key string) ([]byte, error) {
	data := f.state.Get([]byte(key))
	if data == nil {
		return nil, os.ErrNotExist
	}
	return data, nil
}

// Put sets the state value for the given` key`.
func (f *fsBucket) Put(key string, data []byte) error {
	return f.state.Put([]byte(key), data)
}

// Symlink creates or replaces the relative or absolute path associated with
// `ino`. The node identified by `ino` is not evaluated so care must be taken
// to only create symlinks to iNodes that already exist and have a Mode set to
// os.ModeSymlink.
//
// To remove a symlink set the path to an empty string"".
func (f *fsBucket) Symlink(ino uint64, path string) error {
	if ino == 0 {
		return errNilNode
	}
	if path == "" {
		return f.symlinks.Delete(i2b(ino))
	}
	data, err := f.enc.sealContent([]byte(path))
	if err != nil {
		return err
	}
	return f.symlinks.Put(i2b(ino), data)
}

// Readlink reads the symbolic link string associated with `ino`. or an empty
// string.
func (f *fsBucket) Readlink(ino uint64) string {
	if ino == 0 {
		return ""
	}

	data := f.symlinks.Get(i2b(ino))
	if data == nil {
		return ""
	}

	plain, err := f.enc.openContent(data)
	if err != nil {
		return ""
	}
	return string(plain)
}
