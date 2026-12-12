package record

import (
	"errors"
	"fmt"
	"github.com/malivvan/tempest/internal"

	"github.com/malivvan/tempest/internal/crypto"
	"github.com/malivvan/tempest/store/record/index"
)

// Errors
var (
	// ErrNoID is returned when no ID field or id tag is found in the struct.
	ErrNoID = errors.New("missing struct tag id or ID field")

	// ErrZeroID is returned when the ID field is a zero value.
	ErrZeroID = errors.New("id field must not be a zero value")

	// ErrBadType is returned when a method receives an unexpected value type.
	ErrBadType = errors.New("provided data must be a struct or a pointer to struct")

	// ErrAlreadyExists is returned when trying to set an existing value on a field that has a unique index.
	ErrAlreadyExists = index.ErrAlreadyExists

	// ErrNilParam is returned when the specified param is expected to be not nil.
	ErrNilParam = index.ErrNilParam

	// ErrNilContext is returned when a nil context.Context is passed to an operation that requires a context.
	ErrNilContext = index.ErrNilContext

	// ErrUnknownTag is returned when an unexpected tag is specified.
	ErrUnknownTag = errors.New("unknown tag")

	// ErrIdxNotFound is returned when the specified index is not found.
	ErrIdxNotFound = errors.New("index not found")

	// ErrSlicePtrNeeded is returned when an unexpected value is given, instead of a pointer to slice.
	ErrSlicePtrNeeded = errors.New("provided target must be a pointer to slice")

	// ErrStructPtrNeeded is returned when an unexpected value is given, instead of a pointer to struct.
	ErrStructPtrNeeded = errors.New("provided target must be a pointer to struct")

	// ErrPtrNeeded is returned when an unexpected value is given, instead of a pointer.
	ErrPtrNeeded = errors.New("provided target must be a pointer to a valid variable")

	// ErrNoName is returned when the specified struct has no name.
	ErrNoName = errors.New("provided target must have a name")

	// ErrNotFound is returned when the specified record is not saved in the bucket.
	ErrNotFound = index.ErrNotFound

	// ErrIncompatibleValue is returned when trying to set a value with a different type than the chosen field
	ErrIncompatibleValue = errors.New("incompatible value")

	// ErrImmutableID is returned when UpdateField targets the primary key.
	// Changing a primary key would leave the old record and its index entries
	// behind; delete and re-save instead.
	ErrImmutableID = errors.New("the primary key cannot be updated")

	// ErrNoFields is returned by UpdateFields with an empty field set: a write
	// with nothing to write is a caller mistake, not a no-op.
	ErrNoFields = errors.New("no fields to update")

	// ErrSampleRequired is returned by Raw/RawEach/Iter when a nil sample is
	// used together with matchers or ordering, because the query cannot decode
	// the records needed to evaluate them.
	ErrSampleRequired = errors.New("a sample record is required for matchers or ordering")

	// ErrStreamOrdered is returned by Iter when the query has an OrderBy
	// clause. Ordered results require materializing the whole result set, so
	// they cannot be streamed.
	ErrStreamOrdered = errors.New("streaming queries do not support OrderBy")

	// ErrSchemaMismatch is returned when a bucket was written with a different
	// type layout than the one this build uses.
	ErrSchemaMismatch = errors.New("the persisted schema is incompatible with this type")

	// ErrIncompatibleVersion is returned when the on-disk format version is
	// not the one this build understands. A first release refuses unknown
	// (including newer) versions instead of misinterpreting their data.
	ErrIncompatibleVersion = errors.New("incompatible on-disk format version")

	// ErrTxFromDifferentDB is returned when Attach receives a bbolt transaction
	// that belongs to a different database.
	ErrTxFromDifferentDB = errors.New("transaction belongs to a different database")

	// ErrAuthFailed is returned when encrypted data fails authentication.
	ErrAuthFailed = crypto.ErrAuthFailed

	// ErrInvalidKey is returned for a missing or malformed encryption key.
	ErrInvalidKey = crypto.ErrInvalidKey

	// ErrInvalidConfig is returned for an inconsistent encryption config.
	ErrInvalidConfig = crypto.ErrInvalidConfig

	// ErrScopeRequired is returned when a store was written with scoping but
	// opened without Config.ScopeFields: without the field names the reads
	// cannot filter, so the store refuses to serve data.
	ErrScopeRequired = errors.New("record: store is scoped; Config.ScopeFields is required")

	// ErrScopeConfig reports an unusable scope configuration: missing or
	// non-string scope fields on a mapped type, or partial ScopeFields.
	ErrScopeConfig = errors.New("record: invalid scope configuration")

	// ErrNoScope is returned by a scoped store when the context carries no
	// usable scope. It is the fail-closed default: an unscoped read would
	// return every tenant's rows.
	ErrNoScope = internal.ErrMissing

	// ErrScopeDenied is returned when a write targets a record that belongs to
	// another scope. A caller that cannot read a record cannot overwrite or
	// delete it.
	ErrScopeDenied = internal.ErrDenied

	// ErrWrongMode is returned when a store is opened with an encryption mode
	// that does not match what is stored on disk.
	ErrWrongMode = crypto.ErrWrongMode

	// ErrProjectionUnsupported reports Query.Project combined with matchers or
	// ordering, which need fields the projection may remove.
	ErrProjectionUnsupported = errors.New("record: projection is not supported with matchers or ordering")

	// ErrDanglingReference reports a save whose reference field names a record
	// that does not exist.
	ErrDanglingReference = errors.New("record: referenced record does not exist")

	// ErrReferenceViolation reports a delete or drop blocked by a restrict
	// reference.
	ErrReferenceViolation = errors.New("record: referenced record is still in use")

	// ErrReferenceTargetMissing reports a reference to a bucket that does not
	// exist.
	ErrReferenceTargetMissing = errors.New("record: reference target bucket does not exist")

	// ErrReferenceCycle reports a cascade deeper than the guard allows.
	ErrReferenceCycle = errors.New("record: reference cascade is too deep")

	// ErrPolicyConflict is returned when a store is opened with a field policy
	// other than the one its values were written under. Applying a different
	// policy would leave sealed values unread and redacted values unredacted.
	ErrPolicyConflict = errors.New("record: store was written with a different field policy")

	// ErrFieldNotQueryable is returned by a lookup on a field whose policy keeps
	// it out of the indexes (a sealed or explicitly non-indexable field).
	// Scanning would compare against a value the store cannot interpret.
	ErrFieldNotQueryable = errors.New("record: field is not queryable under its policy")

	// ErrEncryptedOrdering is returned by ordered or prefix lookups on a store
	// that encrypts keys: ciphertext ordering is meaningless, so these queries
	// fail loud instead of silently returning wrong results.
	ErrEncryptedOrdering = crypto.ErrEncryptedOrdering

	// ErrConflict is returned by UpdateIf and DeleteIf when the stored record
	// revision does not satisfy the caller's precondition. The wrapped error
	// names the current and expected revisions.
	ErrConflict = errors.New("record: revision conflict")
)

// wrapError adds operation context to an error while preserving classification.
// It returns nil when err is nil.
func wrapError(operation string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("tempest %s: %w", operation, err)
}
