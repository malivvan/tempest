package record

import (
	"errors"

	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

// createBucketIfNotExists creates the bucket below the current node if it doesn't
// already exist.
func (n *node) createBucketIfNotExists(tx *bolt.Tx, bucket string) (*bolt.Bucket, error) {
	var b *bolt.Bucket
	var err error
	named := false

	walk := func(name []byte) error {
		if b == nil {
			b, err = tx.CreateBucketIfNotExists(name)
		} else {
			b, err = b.CreateBucketIfNotExists(name)
		}
		return err
	}

	for _, name := range n.root {
		if len(name) == 0 {
			continue
		}
		if err := walk(name); err != nil {
			return nil, err
		}
		named = true
	}

	if bucket != "" {
		if err := walk([]byte(bucket)); err != nil {
			return nil, err
		}
		named = true
	}

	// If there were no valid bucket names at all, fall back to the tx root
	if !named || b == nil {
		return nil, ErrNoName
	}

	return b, nil
}

// getBucket returns the given bucket below the current node.
func (n *node) getBucket(tx *bolt.Tx, children ...string) *bolt.Bucket {
	var b *bolt.Bucket

	for _, name := range n.root {
		if len(name) == 0 {
			continue
		}
		if b == nil {
			b = tx.Bucket(name)
		} else {
			b = b.Bucket(name)
		}
		if b == nil {
			return nil
		}
	}

	for _, child := range children {
		if child == "" {
			continue
		}
		name := []byte(child)
		if b == nil {
			b = tx.Bucket(name)
		} else {
			b = b.Bucket(name)
		}
		if b == nil {
			return nil
		}
	}

	return b
}

// deleteBucket removes the named bucket below the current node, if it exists.
func (n *node) deleteBucket(tx *bolt.Tx, bucket string) error {
	if bucket == "" {
		return ErrNoName
	}
	var parent *bolt.Bucket
	for _, name := range n.root {
		if len(name) == 0 {
			continue
		}
		if parent == nil {
			parent = tx.Bucket(name)
		} else {
			parent = parent.Bucket(name)
		}
		if parent == nil {
			return nil
		}
	}
	var err error
	if parent == nil {
		err = tx.DeleteBucket([]byte(bucket))
	} else {
		err = parent.DeleteBucket([]byte(bucket))
	}
	if errors.Is(err, bolterrors.ErrBucketNotFound) {
		return nil
	}
	return err
}

// errBucketNotEmpty stops the bucket scan as soon as it finds data.
var errBucketNotEmpty = errors.New("bucket not empty")

// bucketHasData reports whether a mapped bucket holds any record or derived
// data (index or history entries). The metadata bucket a previous Init created
// is scaffolding, not data: a bucket that holds nothing else can be dropped and
// re-created without losing anything.
func bucketHasData(b *bolt.Bucket) bool {
	err := b.ForEach(func(k, v []byte) error {
		if v != nil {
			return errBucketNotEmpty
		}
		if string(k) == metadataBucket {
			return nil
		}
		if child := b.Bucket(k); child != nil && bucketHasEntries(child) {
			return errBucketNotEmpty
		}
		return nil
	})
	return errors.Is(err, errBucketNotEmpty)
}

// bucketHasEntries reports whether b or any bucket below it holds a key.
func bucketHasEntries(b *bolt.Bucket) bool {
	err := b.ForEach(func(k, v []byte) error {
		if v != nil {
			return errBucketNotEmpty
		}
		if child := b.Bucket(k); child != nil && bucketHasEntries(child) {
			return errBucketNotEmpty
		}
		return nil
	})
	return errors.Is(err, errBucketNotEmpty)
}
