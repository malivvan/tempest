package system

import (
	"crypto/ed25519"
	"fmt"

	"github.com/malivvan/tempest/internal"
	"github.com/malivvan/tempest/internal/crypto"
	"github.com/malivvan/tempest/store/ledger"
)

// Schema is one database namespace: a bucket path and the cryptographic keys
// derived for it.
//
// A schema seed is the input to DeriveFromSeed. It yields the per-store
// symmetric secret that seals that store's values and the per-store ed25519
// keypair that attests schema-scoped records (the registry entry and, once
// grants exist, the grant records). Two schemas share no key material, so one
// schema's data cannot be read with another's keys even inside the same bbolt
// file.
//
// The type is aliased as tempest.Schema by the root package; callers should use
// the root name.
type Schema struct {
	// Name is the logical schema name.
	Name string

	attestationPrivate ed25519.PrivateKey
	attestationPublic  ed25519.PublicKey

	path [][]byte
	keys map[string]SchemaKey
}

// SchemaKey is the key material derived for one store inside a schema.
type SchemaKey struct {
	// Public and Private are the store's SLIP-10 ed25519 keypair. Private is
	// nil for stores that never sign (events and queues).
	Public  ed25519.PublicKey
	Private ed25519.PrivateKey
	// Secret is the SLIP-21 symmetric AEAD key for the store's values.
	Secret []byte
}

// DeriveSchema builds a schema value from its seed. path is the bucket-path
// suffix every store of the schema is opened under; it may be nil for the
// conventional roots.
//
// The caller owns seed and may wipe it after DeriveSchema returns: every key in
// the returned value is a copy.
func DeriveSchema(seed []byte, name string, path [][]byte) (*Schema, error) {
	if err := ValidateSchemaName(name); err != nil {
		return nil, err
	}
	if len(seed) != masterKeySize {
		return nil, fmt.Errorf("%w: schema seed must be %d bytes, got %d", crypto.ErrInvalidKey, masterKeySize, len(seed))
	}

	keys, err := DeriveFromSeed(seed)
	if err != nil {
		return nil, err
	}
	defer keys.Wipe()

	attestPriv, attestPub, err := deriveSchemaKeys(seed)
	if err != nil {
		return nil, err
	}

	s := &Schema{
		Name:               name,
		attestationPrivate: attestPriv,
		attestationPublic:  attestPub,
		path:               clonePath(path),
		keys:               make(map[string]SchemaKey, 9),
	}
	// The symmetric secret is copied out of Keys because the deferred Wipe
	// clears the derived buffers.
	set := func(store string, secret []byte, priv ed25519.PrivateKey) {
		key := SchemaKey{Secret: append([]byte(nil), secret...)}
		if len(priv) == ed25519.PrivateKeySize {
			key.Private = append(ed25519.PrivateKey(nil), priv...)
			if pub, ok := priv.Public().(ed25519.PublicKey); ok {
				key.Public = append(ed25519.PublicKey(nil), pub...)
			}
		}
		s.keys[store] = key
	}

	set(internal.RECORD, keys.Record, keys.LedgerRecord)
	set(internal.FSTREE, keys.FSTree, keys.LedgerFSTree)
	set(internal.SERIES, keys.Series, keys.LedgerSeries)
	set(internal.VECTOR, keys.Vector, keys.LedgerVector)
	set(internal.SEARCH, keys.Search, keys.LedgerSearch)
	set(internal.GRAPHS, keys.Graphs, keys.LedgerGraphs)
	set(internal.OBJECT, keys.Object, keys.LedgerObject)
	set(internal.EVENTS, keys.Events, nil)
	set(internal.QUEUES, keys.Queues, nil)

	return s, nil
}

// Path returns a copy of the bucket-path suffix the schema's stores open under.
func (s *Schema) Path() [][]byte {
	if s == nil {
		return nil
	}
	return clonePath(s.path)
}

// Secret returns a copy of the store's symmetric AEAD key, or nil when the
// store has none.
func (s *Schema) Secret(store string) []byte {
	if s == nil {
		return nil
	}
	return append([]byte(nil), s.keys[store].Secret...)
}

// SigningKey returns the store's ed25519 private key, or nil when the store
// never signs.
func (s *Schema) SigningKey(store string) ed25519.PrivateKey {
	if s == nil {
		return nil
	}
	return append(ed25519.PrivateKey(nil), s.keys[store].Private...)
}

// PublicKey returns the store's ed25519 public key, or nil when the store never
// signs.
func (s *Schema) PublicKey(store string) ed25519.PublicKey {
	if s == nil {
		return nil
	}
	return append(ed25519.PublicKey(nil), s.keys[store].Public...)
}

// Attestation returns the schema's ed25519 public key. Every party may verify
// it; only the schema seed holder can sign with the matching private key.
func (s *Schema) Attestation() ed25519.PublicKey {
	if s == nil {
		return nil
	}
	return append(ed25519.PublicKey(nil), s.attestationPublic...)
}

// AttestationKey returns the schema's ed25519 private key. It signs the
// registry entry and the grant records.
func (s *Schema) AttestationKey() ed25519.PrivateKey {
	if s == nil {
		return nil
	}
	return append(ed25519.PrivateKey(nil), s.attestationPrivate...)
}

// SIVInfo returns the domain string for the store's deterministic AES-SIV name
// cipher. It binds the schema, the store and the caller's sub-domain, so a name
// ciphertext can never collide across schemas, stores or sub-domains.
func (s *Schema) SIVInfo(store, domain string) string {
	name := ""
	if s != nil {
		name = s.Name
	}
	if domain == "" {
		return fmt.Sprintf("tempest/%s/siv/%s/v1", store, name)
	}
	return fmt.Sprintf("tempest/%s/siv/%s/%s/v1", store, name, domain)
}

// deriveSchemaKeys derives the attestation keypair from a schema seed.
func deriveSchemaKeys(seed []byte) (ed25519.PrivateKey, ed25519.PublicKey, error) {
	pub, priv, err := ledger.DeriveKey(seed, AttestationPath)
	if err != nil {
		return nil, nil, fmt.Errorf("tempest: derive schema attestation key: %w", err)
	}
	return priv, pub, nil
}

func clonePath(path [][]byte) [][]byte {
	if len(path) == 0 {
		return nil
	}
	out := make([][]byte, len(path))
	for i, part := range path {
		out[i] = append([]byte(nil), part...)
	}
	return out
}
