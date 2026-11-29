// Package index contains Index engines used to store values and their corresponding IDs.
//
// The Get/All/AllRecords/Range/Prefix methods return byte slices that may alias
// the underlying bbolt transaction. They are only valid until that transaction
// ends; callers that retain them must copy them.
package index

import (
	"context"
	"errors"
)

// Index maps encoded field values to encoded record IDs.
type Index interface {
	// Add associates value with targetID.
	Add(ctx context.Context, value []byte, targetID []byte) error
	// Remove deletes all index entries for value.
	Remove(ctx context.Context, value []byte) error
	// RemoveID deletes index entries that reference id.
	RemoveID(ctx context.Context, id []byte) error
	// Get returns the first ID associated with value.
	Get(ctx context.Context, value []byte) ([]byte, error)
	// All returns IDs associated with value using opts.
	All(ctx context.Context, value []byte, opts *Options) ([][]byte, error)
	// AllRecords returns all indexed IDs using opts.
	AllRecords(ctx context.Context, opts *Options) ([][]byte, error)
	// Range returns IDs whose values fall within the inclusive range.
	Range(ctx context.Context, min []byte, max []byte, opts *Options) ([][]byte, error)
	// Prefix returns IDs whose values begin with prefix.
	Prefix(ctx context.Context, prefix []byte, opts *Options) ([][]byte, error)
}

var (
	// ErrNotFound is returned when the specified record is not saved in the bucket.
	ErrNotFound = errors.New("not found")

	// ErrAlreadyExists is returned when trying to set an existing value on a field that has a unique index.
	ErrAlreadyExists = errors.New("already exists")

	// ErrNilParam is returned when the specified param is expected to be not nil.
	ErrNilParam = errors.New("param must not be nil")

	// ErrNilContext is returned when a nil context.Context is passed to an operation that requires a context.
	ErrNilContext = errors.New("context must not be nil")
)
