package system

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
)

// The schema registry and the master key are what turn a single database into
// several cryptographic namespaces.
//
// One random 32-byte master key M is generated at bootstrap. It is never stored
// in plaintext: it is wrapped by every account's key-encryption key (see
// account.go) and is used to wrap each schema's random seed. A schema seed is
// the input to DeriveFromSeed, so destroying the wrapped seed destroys every
// key the schema's sub-stores use while their bytes stay on disk.
const (
	// masterKeySize is the length of the master key and of every schema seed.
	masterKeySize = KeySize

	// schemasBucket is the sub-bucket of the system bucket that holds the
	// registry, one record per schema.
	schemasBucket = "schemas"

	// schemaRecordVersion is the persisted record revision. An unknown revision
	// is refused instead of reinterpreted.
	schemaRecordVersion = 1

	// maxSchemaNameLength bounds a schema name. The name is a bucket key in the
	// registry and a component of the SIV domain strings, so it is kept short
	// and free of separators.
	maxSchemaNameLength = 128

	// DefaultSchemaName is the schema every database creates at bootstrap.
	DefaultSchemaName = "default"
)

// AttestationPath is the SLIP-10 path of a schema's attestation keypair. The
// schema signs its registry entry and, once grants exist, the grant records.
const AttestationPath = "m/7'"

// Errors reported by the master-key and schema registry API.
var (
	// ErrSchemaNotFound reports a schema that was never created.
	ErrSchemaNotFound = errors.New("tempest: schema not found")
	// ErrSchemaExists reports Create on a schema name that is already taken.
	ErrSchemaExists = errors.New("tempest: schema already exists")
	// ErrSchemaShredded reports a schema whose seed was destroyed. Its data is
	// unreadable and the name cannot be reused.
	ErrSchemaShredded = errors.New("tempest: schema was shredded")
	// ErrInvalidSchemaName reports an unusable schema name.
	ErrInvalidSchemaName = errors.New("tempest: invalid schema name")
)

// SchemaRecord is one persisted registry entry.
type SchemaRecord struct {
	// Name is the logical schema name.
	Name string `json:"name"`
	// Version is the record revision.
	Version int `json:"version"`
	// Attestation is the schema's ed25519 public key. It is public: it verifies
	// the registry entry and any grant the schema signed.
	Attestation ed25519.PublicKey `json:"attestation"`
	// WrappedSeed is the schema seed sealed with the master key. It is present
	// only on a live record.
	WrappedSeed []byte `json:"wrapped_seed,omitempty"`
	// Path is the bucket-path prefix the schema's stores open under, or empty
	// for the conventional roots.
	Path [][]byte `json:"path,omitempty"`
	// Shredded marks a tombstone: the seed was destroyed and the data is
	// unreadable. The name cannot be reused.
	Shredded bool `json:"shredded,omitempty"`
	// CreatedAt is the creation instant in Unix nanoseconds.
	CreatedAt int64 `json:"created_at,omitempty"`
}

// ValidateSchemaName checks that name can name a schema.
func ValidateSchemaName(name string) error {
	if name == "" {
		return fmt.Errorf("%w: empty", ErrInvalidSchemaName)
	}
	if len(name) > maxSchemaNameLength {
		return fmt.Errorf("%w: longer than %d bytes", ErrInvalidSchemaName, maxSchemaNameLength)
	}
	for i := 0; i < len(name); i++ {
		switch c := name[i]; {
		case c == 0:
			return fmt.Errorf("%w: contains a NUL byte", ErrInvalidSchemaName)
		case c == '/':
			return fmt.Errorf("%w: contains a path separator", ErrInvalidSchemaName)
		}
	}
	return nil
}

// GenerateMasterKey returns a fresh random master key. The caller owns it and
// must wipe it when done.
func GenerateMasterKey() ([]byte, error) {
	key := make([]byte, masterKeySize)
	if _, err := rand.Read(key); err != nil {
		return nil, fmt.Errorf("tempest: generate master key: %w", err)
	}
	return key, nil
}

// WrapMaster seals master under kek with XChaCha20-Poly1305. A wrong kek fails
// the matching UnwrapMaster with crypto.ErrAuthFailed, which is the
// authentication primitive the account login relies on.
func WrapMaster(master, kek []byte) ([]byte, error) {
	if len(master) != masterKeySize {
		return nil, fmt.Errorf("%w: master key must be %d bytes, got %d", crypto.ErrInvalidKey, masterKeySize, len(master))
	}
	keychain, err := crypto.NewKeychain([][]byte{kek})
	if err != nil {
		return nil, err
	}
	sealed, err := keychain.Seal(master)
	if err != nil {
		return nil, fmt.Errorf("tempest: wrap master key: %w", err)
	}
	return sealed, nil
}

// UnwrapMaster opens wrapped with kek. It returns crypto.ErrAuthFailed when kek
// is wrong or the payload is malformed.
func UnwrapMaster(wrapped, kek []byte) ([]byte, error) {
	keychain, err := crypto.NewKeychain([][]byte{kek})
	if err != nil {
		return nil, err
	}
	master, err := keychain.Open(wrapped)
	if err != nil {
		return nil, fmt.Errorf("tempest: unwrap master key: %w", err)
	}
	if len(master) != masterKeySize {
		wipe(master)
		return nil, fmt.Errorf("%w: unwrapped master key has %d bytes", crypto.ErrInvalidKey, len(master))
	}
	return master, nil
}

// CreateSchema generates a fresh seed for name, wraps it with master and stores
// the registry record. Optional path segments place the schema's stores under
// that bucket path instead of the conventional roots.
func CreateSchema(bdb *bolt.DB, master []byte, name string, path ...[]byte) (SchemaRecord, error) {
	if err := ValidateSchemaName(name); err != nil {
		return SchemaRecord{}, err
	}
	if len(master) != masterKeySize {
		return SchemaRecord{}, fmt.Errorf("%w: master key must be %d bytes, got %d", crypto.ErrInvalidKey, masterKeySize, len(master))
	}

	seed, err := newSchemaSeed()
	if err != nil {
		return SchemaRecord{}, err
	}
	defer wipe(seed)

	wrapped, err := WrapMaster(seed, master)
	if err != nil {
		return SchemaRecord{}, err
	}
	_, attestation, err := deriveSchemaKeys(seed)
	if err != nil {
		return SchemaRecord{}, err
	}
	segments := make([][]byte, len(path))
	for i, part := range path {
		segments[i] = append([]byte(nil), part...)
	}
	rec := SchemaRecord{
		Name:        name,
		Version:     schemaRecordVersion,
		Attestation: attestation,
		WrappedSeed: wrapped,
		Path:        segments,
		CreatedAt:   time.Now().UnixNano(),
	}

	err = bdb.Update(func(tx *bolt.Tx) error {
		b, err := schemasBucketFor(tx, true)
		if err != nil || b == nil {
			return err
		}
		if raw := b.Get([]byte(name)); raw != nil {
			existing, derr := decodeSchemaRecord(master, name, raw)
			if derr != nil {
				return derr
			}
			if existing.Shredded {
				return fmt.Errorf("%w: %s was shredded", ErrSchemaExists, name)
			}
			return fmt.Errorf("%w: %s", ErrSchemaExists, name)
		}
		return putSchemaRecord(b, master, rec)
	})
	if err != nil {
		return SchemaRecord{}, err
	}
	return rec, nil
}

// LoadSchema reads one registry entry. found is false when the schema was never
// created. A shredded schema returns found=true with Shredded set; callers must
// treat its seed as unusable.
func LoadSchema(bdb *bolt.DB, master []byte, name string) (SchemaRecord, bool, error) {
	if err := ValidateSchemaName(name); err != nil {
		return SchemaRecord{}, false, err
	}
	var (
		rec   SchemaRecord
		found bool
	)
	err := bdb.View(func(tx *bolt.Tx) error {
		b, err := schemasBucketFor(tx, false)
		if err != nil || b == nil {
			return err
		}
		raw := b.Get([]byte(name))
		if raw == nil {
			return nil
		}
		decoded, err := decodeSchemaRecord(master, name, raw)
		if err != nil {
			return err
		}
		rec, found = decoded, true
		return nil
	})
	if err != nil {
		return SchemaRecord{}, false, err
	}
	return rec, found, nil
}

// ListSchemas returns the names of the live schemas, sorted by bbolt's key
// order. A shredded schema is omitted: its data is unreadable.
func ListSchemas(bdb *bolt.DB, master []byte) ([]string, error) {
	var out []string
	err := bdb.View(func(tx *bolt.Tx) error {
		b, err := schemasBucketFor(tx, false)
		if err != nil || b == nil {
			return err
		}
		return b.ForEach(func(k, v []byte) error {
			if v == nil {
				return nil
			}
			rec, err := decodeSchemaRecord(master, string(k), v)
			if err != nil {
				return err
			}
			if rec.Shredded {
				return nil
			}
			out = append(out, rec.Name)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DropSchema removes a schema from the registry. With shred set the record
// becomes a tombstone that keeps the name, the attestation key and no seed, so
// every value written under the schema is permanently unreadable while its
// bytes stay on disk, and the name cannot be reused. Without shred the record
// is deleted so the name may be used again; the caller is responsible for
// deleting the schema's data.
func DropSchema(bdb *bolt.DB, master []byte, name string, shred bool) error {
	if err := ValidateSchemaName(name); err != nil {
		return err
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := schemasBucketFor(tx, false)
		if err != nil || b == nil {
			return fmt.Errorf("%w: %s", ErrSchemaNotFound, name)
		}
		raw := b.Get([]byte(name))
		if raw == nil {
			return fmt.Errorf("%w: %s", ErrSchemaNotFound, name)
		}
		if !shred {
			return b.Delete([]byte(name))
		}
		rec, err := decodeSchemaRecord(master, name, raw)
		if err != nil {
			return err
		}
		if rec.Shredded {
			return nil
		}
		wiped := SchemaRecord{
			Name:        rec.Name,
			Version:     schemaRecordVersion,
			Attestation: rec.Attestation,
			Shredded:    true,
			CreatedAt:   rec.CreatedAt,
		}
		return putSchemaRecord(b, master, wiped)
	})
}

// OpenSchema loads name, unwraps its seed with master and derives the schema.
// It is the common case behind Store.Schema: a caller that authenticated holds
// the master and asks for one granted schema.
func OpenSchema(bdb *bolt.DB, master []byte, name string) (*Schema, error) {
	rec, found, err := LoadSchema(bdb, master, name)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%w: %s", ErrSchemaNotFound, name)
	}
	if rec.Shredded {
		return nil, fmt.Errorf("%w: %s", ErrSchemaShredded, name)
	}
	seed, err := UnwrapMaster(rec.WrappedSeed, master)
	if err != nil {
		return nil, err
	}
	defer wipe(seed)
	return DeriveSchema(seed, name, rec.Path)
}

// newSchemaSeed returns a fresh random schema seed.
func newSchemaSeed() ([]byte, error) {
	seed := make([]byte, masterKeySize)
	if _, err := rand.Read(seed); err != nil {
		return nil, fmt.Errorf("tempest: generate schema seed: %w", err)
	}
	return seed, nil
}

// putSchemaRecord seals and writes one record.
func putSchemaRecord(b *bolt.Bucket, master []byte, rec SchemaRecord) error {
	if err := ValidateSchemaName(rec.Name); err != nil {
		return err
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("tempest: encode schema record: %w", err)
	}
	keychain, err := crypto.NewKeychain([][]byte{master})
	if err != nil {
		return err
	}
	sealed, err := keychain.Seal(raw)
	if err != nil {
		return fmt.Errorf("tempest: seal schema record: %w", err)
	}
	return b.Put([]byte(rec.Name), sealed)
}

// decodeSchemaRecord opens and validates one record.
func decodeSchemaRecord(master []byte, name string, raw []byte) (SchemaRecord, error) {
	keychain, err := crypto.NewKeychain([][]byte{master})
	if err != nil {
		return SchemaRecord{}, err
	}
	plain, err := keychain.Open(raw)
	if err != nil {
		return SchemaRecord{}, fmt.Errorf("tempest: open schema record %q: %w", name, err)
	}
	var rec SchemaRecord
	if err := json.Unmarshal(plain, &rec); err != nil {
		return SchemaRecord{}, fmt.Errorf("tempest: decode schema record %q: %w", name, err)
	}
	if rec.Version != schemaRecordVersion {
		return SchemaRecord{}, fmt.Errorf("%w: schema %q has record version %d, this build reads %d",
			ErrCorruptStore, name, rec.Version, schemaRecordVersion)
	}
	if rec.Name != name {
		return SchemaRecord{}, fmt.Errorf("%w: schema record %q names %q", ErrCorruptStore, name, rec.Name)
	}
	if !rec.Shredded && len(rec.WrappedSeed) == 0 {
		return SchemaRecord{}, fmt.Errorf("%w: schema %q has no usable seed", ErrCorruptStore, name)
	}
	return rec, nil
}

// schemasBucketFor returns the registry bucket, creating it when asked.
func schemasBucketFor(tx *bolt.Tx, create bool) (*bolt.Bucket, error) {
	sys := tx.Bucket(metadataBucket)
	if sys == nil {
		if !create {
			return nil, nil
		}
		var err error
		sys, err = tx.CreateBucketIfNotExists(metadataBucket)
		if err != nil {
			return nil, err
		}
	}
	if !create {
		return sys.Bucket([]byte(schemasBucket)), nil
	}
	return sys.CreateBucketIfNotExists([]byte(schemasBucket))
}
