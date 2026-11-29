package system

import (
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"fmt"

	"github.com/malivvan/tempest/internal/crypto"
	"github.com/malivvan/tempest/internal/crypto/slip21"
	"github.com/malivvan/tempest/store/ledger"
	bolt "go.etcd.io/bbolt"
)

// Accounts are how more than one credential opens the same database.
//
// Every account record has a plaintext head and a sealed body. The head carries
// what is needed before any key exists — the Argon2id salt and costs, the
// username, the public identity and the origin rules. The body carries the
// master key wrapped under the account's key-encryption key. A wrong password
// therefore fails the XChaCha20 open of the body: authentication and
// decryption are the same operation, and a correct password is proof of
// possession rather than a comparison against a stored hash.
const (
	// accountsBucket is the sub-bucket of the system bucket that holds one
	// record per account.
	accountsBucket = "accounts"

	// accountRecordVersion is the persisted record revision.
	accountRecordVersion = 1

	// maxUsernameLength bounds a username.
	maxUsernameLength = 128

	// accountKEKLabel is the SLIP-0021 label for the key-encryption key.
	accountKEKLabel = "tempest/account/kek/v1"

	// IdentityPath is the SLIP-10 path of an account's ed25519 identity key.
	// The same password always derives the same identity, so changing the
	// password changes it (the ledger records that boundary).
	IdentityPath = "m/0'"
)

// dummySalt and dummyWrapped make a login for an unknown username cost the same
// work as a wrong password. The wrapped value is not a valid ciphertext, so the
// open always fails after the KDF has run.
var (
	dummySalt    = []byte("tempest-dummy-01")
	dummyWrapped = []byte("tempest-dummy-wrapped-master-value-0123456789")
)

// OriginRule is one allow/deny rule for a caller-supplied origin label. The
// label is opaque to tempest: a process, host or deployment tag the caller
// chooses.
type OriginRule struct {
	// Label is the exact label, or the prefix when Suffix is true.
	Label string `json:"label"`
	// Suffix matches Label as a prefix instead of an exact value.
	Suffix bool `json:"suffix,omitempty"`
	// Deny makes this a deny-list entry.
	Deny bool `json:"deny,omitempty"`
}

// Matches reports whether rule matches label.
func (r OriginRule) Matches(label string) bool {
	if r.Suffix {
		return len(label) >= len(r.Label) && label[:len(r.Label)] == r.Label
	}
	return label == r.Label
}

// OriginAllowed reports whether label passes the rule set. No rules means every
// origin is allowed. Deny rules win; when an allow rule exists, the label must
// match one of them.
func OriginAllowed(label string, rules []OriginRule) bool {
	if len(rules) == 0 {
		return true
	}
	allowed := false
	for _, rule := range rules {
		if !rule.Matches(label) {
			continue
		}
		if rule.Deny {
			return false
		}
		allowed = true
	}
	for _, rule := range rules {
		if !rule.Deny {
			return allowed
		}
	}
	return true
}

// Account is one persisted account. Wrapped is the sealed master key and is
// required; every other field is part of the plaintext head.
type Account struct {
	Username   string
	Salt       []byte
	KDFTime    uint32
	KDFMemory  uint32
	KDFThreads uint8
	Identity   ed25519.PublicKey
	Origins    []OriginRule
	Wrapped    []byte
	// PreviousIdentities holds the identities this account used before its
	// current password. The ledger keeps the identity each event was signed
	// with, so an old event stays verifiable after a password change.
	PreviousIdentities [][]byte
}

// KDFParams groups the Argon2id cost settings of an account.
type KDFParams struct {
	Time    uint32
	Memory  uint32
	Threads uint8
}

// DefaultKDFParams returns the Argon2id cost of a new account.
func DefaultKDFParams() KDFParams {
	return KDFParams{Time: DefaultKDFTime, Memory: DefaultKDFMemory, Threads: DefaultKDFThreads}
}

// resolve fills zero fields with the defaults and rejects partial settings.
func (p KDFParams) resolve() (KDFParams, error) {
	switch {
	case p.Time == 0 && p.Memory == 0 && p.Threads == 0:
		return DefaultKDFParams(), nil
	case p.Time == 0 || p.Memory == 0 || p.Threads == 0:
		return KDFParams{}, fmt.Errorf("%w: incomplete KDF parameters", ErrInvalidAccount)
	}
	if err := ValidateKDFParams(p.Time, p.Memory, p.Threads, 0, ErrInvalidAccount); err != nil {
		return KDFParams{}, err
	}
	return p, nil
}

// ValidateUsername checks that name can name an account.
func ValidateUsername(name string) error {
	if name == "" {
		return fmt.Errorf("%w: empty username", ErrInvalidAccount)
	}
	if len(name) > maxUsernameLength {
		return fmt.Errorf("%w: username longer than %d bytes", ErrInvalidAccount, maxUsernameLength)
	}
	for i := 0; i < len(name); i++ {
		switch c := name[i]; {
		case c == 0:
			return fmt.Errorf("%w: username contains a NUL byte", ErrInvalidAccount)
		case c == '/':
			return fmt.Errorf("%w: username contains a path separator", ErrInvalidAccount)
		}
	}
	return nil
}

// DeriveAccountKeys stretches password with the account's Argon2id parameters
// and derives the key-encryption key and the ed25519 identity key. A wrong
// password yields a different KEK, which is what UnwrapMaster detects.
func DeriveAccountKeys(password string, salt []byte, time, memory uint32, threads uint8) (kek []byte, identity ed25519.PrivateKey, err error) {
	if password == "" {
		return nil, nil, fmt.Errorf("%w: password is required", ErrInvalidAccount)
	}
	if len(salt) < SaltSize {
		return nil, nil, fmt.Errorf("%w: salt must be at least %d bytes", ErrInvalidAccount, SaltSize)
	}
	if err := ValidateKDFParams(time, memory, threads, 0, ErrInvalidAccount); err != nil {
		return nil, nil, err
	}
	passwordBytes := []byte(password)
	defer wipe(passwordBytes)
	seed := DeriveSeed(passwordBytes, salt, time, memory, threads)
	defer wipe(seed)

	node, err := slip21.New(seed)
	if err != nil {
		return nil, nil, fmt.Errorf("tempest: derive account key: %w", err)
	}
	child, err := node.Derive([]byte(accountKEKLabel))
	node.Destroy()
	if err != nil {
		return nil, nil, fmt.Errorf("tempest: derive account key: %w", err)
	}
	defer child.Destroy()
	kek = append([]byte(nil), child.Key()...)

	_, identity, err = ledger.DeriveKey(seed, IdentityPath)
	if err != nil {
		wipe(kek)
		return nil, nil, fmt.Errorf("tempest: derive account identity: %w", err)
	}
	return kek, identity, nil
}

// NewAccount builds a live account record for username, wrapping master under a
// key derived from password. The caller passes the record to CreateAccount.
func NewAccount(username, password string, master []byte, kdf KDFParams, origins []OriginRule) (Account, error) {
	if err := ValidateUsername(username); err != nil {
		return Account{}, err
	}
	resolved, err := kdf.resolve()
	if err != nil {
		return Account{}, err
	}
	salt, err := NewSalt()
	if err != nil {
		return Account{}, err
	}
	kek, identity, err := DeriveAccountKeys(password, salt, resolved.Time, resolved.Memory, resolved.Threads)
	if err != nil {
		return Account{}, err
	}
	defer wipe(kek)
	wrapped, err := WrapMaster(master, kek)
	if err != nil {
		return Account{}, err
	}
	return Account{
		Username:   username,
		Salt:       salt,
		KDFTime:    resolved.Time,
		KDFMemory:  resolved.Memory,
		KDFThreads: resolved.Threads,
		Identity:   append(ed25519.PublicKey(nil), identity.Public().(ed25519.PublicKey)...),
		Origins:    append([]OriginRule(nil), origins...),
		Wrapped:    wrapped,
	}, nil
}

// CreateAccount persists rec. The record must already carry the wrapped master,
// which NewAccount produces.
func CreateAccount(bdb *bolt.DB, master []byte, rec Account) error {
	if len(master) != masterKeySize {
		return fmt.Errorf("%w: master key must be %d bytes, got %d", crypto.ErrInvalidKey, masterKeySize, len(master))
	}
	if err := validateAccount(rec); err != nil {
		return err
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := accountsBucketFor(tx, true)
		if err != nil || b == nil {
			return err
		}
		if b.Get([]byte(rec.Username)) != nil {
			return fmt.Errorf("%w: %s", ErrAccountExists, rec.Username)
		}
		return putAccountRecord(b, rec)
	})
}

// LoadAccount reads the plaintext head of one account. found is false when the
// username is unknown. The returned record's Wrapped field is the sealed body.
func LoadAccount(bdb *bolt.DB, username string) (Account, bool, error) {
	if err := ValidateUsername(username); err != nil {
		return Account{}, false, err
	}
	var (
		rec   Account
		found bool
	)
	err := bdb.View(func(tx *bolt.Tx) error {
		b, err := accountsBucketFor(tx, false)
		if err != nil || b == nil {
			return err
		}
		raw := b.Get([]byte(username))
		if raw == nil {
			return nil
		}
		decoded, err := decodeAccountRecord(username, raw)
		if err != nil {
			return err
		}
		rec, found = decoded, true
		return nil
	})
	if err != nil {
		return Account{}, false, err
	}
	return rec, found, nil
}

// ListAccounts returns every username, sorted by bbolt's key order.
func ListAccounts(bdb *bolt.DB) ([]string, error) {
	var out []string
	err := bdb.View(func(tx *bolt.Tx) error {
		b, err := accountsBucketFor(tx, false)
		if err != nil || b == nil {
			return err
		}
		return b.ForEach(func(k, v []byte) error {
			if v != nil {
				out = append(out, string(k))
			}
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// DeleteAccount removes an account and its grant record. It refuses to remove
// the last account: a database with no credential could never be opened again.
func DeleteAccount(bdb *bolt.DB, username string) error {
	if err := ValidateUsername(username); err != nil {
		return err
	}
	return bdb.Update(func(tx *bolt.Tx) error {
		b, err := accountsBucketFor(tx, false)
		if err != nil || b == nil {
			return fmt.Errorf("%w: %s", ErrAccountNotFound, username)
		}
		if b.Get([]byte(username)) == nil {
			return fmt.Errorf("%w: %s", ErrAccountNotFound, username)
		}
		remaining := 0
		if err := b.ForEach(func(k, v []byte) error {
			if v != nil && string(k) != username {
				remaining++
			}
			return nil
		}); err != nil {
			return err
		}
		if remaining == 0 {
			return fmt.Errorf("%w: cannot delete the last account", ErrInvalidAccount)
		}
		if err := b.Delete([]byte(username)); err != nil {
			return err
		}
		if gb, err := grantsBucketFor(tx, false); err != nil {
			return err
		} else if gb != nil {
			return gb.Delete([]byte(username))
		}
		return nil
	})
}

// Session is an authenticated account: the unwrapped master key, the account's
// signing identity and the grants the administrator signed for it. Close wipes
// the master.
type Session struct {
	username    string
	identity    ed25519.PublicKey
	identityKey ed25519.PrivateKey
	master      []byte
	grants      GrantRecord
}

// Username returns the authenticated username.
func (s *Session) Username() string {
	if s == nil {
		return ""
	}
	return s.username
}

// Identity returns the account's ed25519 public key.
func (s *Session) Identity() ed25519.PublicKey {
	if s == nil {
		return nil
	}
	return append(ed25519.PublicKey(nil), s.identity...)
}

// IdentityKey returns the account's ed25519 private key. It signs the ledger
// events and any grant change the account makes as administrator.
func (s *Session) IdentityKey() ed25519.PrivateKey {
	if s == nil {
		return nil
	}
	return append(ed25519.PrivateKey(nil), s.identityKey...)
}

// SetGrants installs an already verified grant record for this session. The
// caller obtains it from SetGrants or LoadGrants, both of which verify the
// administrator signature.
func (s *Session) SetGrants(rec GrantRecord) {
	if s == nil {
		return
	}
	s.grants = rec
}

// Master returns a copy of the unwrapped master key.
func (s *Session) Master() []byte {
	if s == nil {
		return nil
	}
	return append([]byte(nil), s.master...)
}

// CanRead reports whether the account was granted read access to schema.
func (s *Session) CanRead(schema string) bool {
	if s == nil {
		return false
	}
	g, ok := s.grants.GrantFor(schema)
	return ok && g.Read
}

// CanWrite reports whether the account was granted write access to schema.
func (s *Session) CanWrite(schema string) bool {
	if s == nil {
		return false
	}
	g, ok := s.grants.GrantFor(schema)
	return ok && g.Write
}

// Grants returns a copy of the account's grants.
func (s *Session) Grants() []Grant {
	if s == nil {
		return nil
	}
	return append([]Grant(nil), s.grants.Grants...)
}

// Close wipes the session's master key.
func (s *Session) Close() {
	if s == nil {
		return
	}
	wipe(s.master)
	s.master = nil
}

// Authenticate proves the password and returns an unlocked session. An unknown
// username runs the same KDF and a failing open, so the caller cannot tell the
// two cases apart. A wrong password and an unknown user both report
// ErrAuthFailed; a denied origin reports ErrOriginDenied.
func Authenticate(bdb *bolt.DB, username, password, originLabel string) (*Session, error) {
	head, found, err := loadAccountHead(bdb, username)
	if err != nil {
		return nil, err
	}
	if !found {
		dummyAuthenticate(password)
		return nil, ErrAuthFailed
	}

	kek, identity, err := DeriveAccountKeys(password, head.Salt, head.KDFTime, head.KDFMemory, head.KDFThreads)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrAuthFailed, err)
	}
	defer wipe(kek)
	master, err := UnwrapMaster(head.Wrapped, kek)
	if err != nil {
		return nil, ErrAuthFailed
	}
	if subtle.ConstantTimeCompare(identity.Public().(ed25519.PublicKey), head.Identity) != 1 {
		wipe(master)
		return nil, ErrAuthFailed
	}
	if !OriginAllowed(originLabel, head.Origins) {
		wipe(master)
		return nil, ErrOriginDenied
	}

	grants, _, err := LoadGrants(bdb, master, username)
	if err != nil {
		wipe(master)
		return nil, err
	}
	return &Session{
		username:    username,
		identity:    append(ed25519.PublicKey(nil), head.Identity...),
		identityKey: append(ed25519.PrivateKey(nil), identity...),
		master:      master,
		grants:      grants,
	}, nil
}

// dummyAuthenticate runs the KDF and one failing open for an unknown username.
func dummyAuthenticate(password string) {
	kek, _, err := DeriveAccountKeys(password, dummySalt, DefaultKDFTime, DefaultKDFMemory, DefaultKDFThreads)
	if err != nil {
		return
	}
	defer wipe(kek)
	_, _ = UnwrapMaster(dummyWrapped, kek)
}

// loadAccountHead reads and decodes one account record.
func loadAccountHead(bdb *bolt.DB, username string) (Account, bool, error) {
	if err := ValidateUsername(username); err != nil {
		return Account{}, false, err
	}
	return LoadAccount(bdb, username)
}

// validateAccount checks the fields a caller supplies.
func validateAccount(rec Account) error {
	if err := ValidateUsername(rec.Username); err != nil {
		return err
	}
	if err := ValidateKDFParams(rec.KDFTime, rec.KDFMemory, rec.KDFThreads, 0, ErrInvalidAccount); err != nil {
		return err
	}
	if len(rec.Salt) < SaltSize {
		return fmt.Errorf("%w: salt must be at least %d bytes", ErrInvalidAccount, SaltSize)
	}
	if len(rec.Identity) != ed25519.PublicKeySize {
		return fmt.Errorf("%w: identity key must be %d bytes", ErrInvalidAccount, ed25519.PublicKeySize)
	}
	if len(rec.Wrapped) == 0 {
		return fmt.Errorf("%w: wrapped master key is required", ErrInvalidAccount)
	}
	return nil
}

// accountHead is the plaintext prefix of an account record.
type accountHead struct {
	Version    int          `json:"version"`
	Username   string       `json:"username"`
	Salt       []byte       `json:"salt"`
	KDFTime    uint32       `json:"kdf_time"`
	KDFMemory  uint32       `json:"kdf_memory"`
	KDFThreads uint8        `json:"kdf_threads"`
	Identity   []byte       `json:"identity"`
	Origins    []OriginRule `json:"origins,omitempty"`
	Previous   [][]byte     `json:"previous_identities,omitempty"`
}

// accountBody is the sealed part of an account record.
type accountBody struct {
	Wrapped []byte `json:"wrapped"`
}

// putAccountRecord writes the plaintext head and the sealed body.
func putAccountRecord(b *bolt.Bucket, rec Account) error {
	if err := validateAccount(rec); err != nil {
		return err
	}
	head, err := json.Marshal(accountHead{
		Version:    accountRecordVersion,
		Username:   rec.Username,
		Salt:       rec.Salt,
		KDFTime:    rec.KDFTime,
		KDFMemory:  rec.KDFMemory,
		KDFThreads: rec.KDFThreads,
		Identity:   rec.Identity,
		Origins:    rec.Origins,
		Previous:   rec.PreviousIdentities,
	})
	if err != nil {
		return fmt.Errorf("tempest: encode account head: %w", err)
	}
	// The head length is framed in four bytes. Compare in uint64 so the guard
	// compiles and means the same thing on a 32-bit build, where int cannot
	// represent 0xffffffff.
	if uint64(len(head)) > 0xffffffff {
		return fmt.Errorf("%w: account head too large", ErrInvalidAccount)
	}

	body, err := json.Marshal(accountBody{Wrapped: rec.Wrapped})
	if err != nil {
		return fmt.Errorf("tempest: encode account body: %w", err)
	}

	// The body carries the master key already sealed under the account's KEK,
	// so it is ciphertext and needs no second seal. CreateAccount does not take
	// the password, and re-sealing here would require it; the wrapped value is
	// exactly the authentication primitive Authenticate opens.
	value := make([]byte, 0, 4+len(head)+len(body))
	var n [4]byte
	binary.BigEndian.PutUint32(n[:], uint32(len(head)))
	value = append(value, n[:]...)
	value = append(value, head...)
	value = append(value, body...)
	return b.Put([]byte(rec.Username), value)
}

// decodeAccountRecord parses the head and body of one record.
func decodeAccountRecord(username string, raw []byte) (Account, error) {
	if len(raw) < 4 {
		return Account{}, fmt.Errorf("%w: %s is truncated", ErrCorruptStore, username)
	}
	headLen := int(binary.BigEndian.Uint32(raw[:4]))
	if headLen < 0 || 4+headLen > len(raw) {
		return Account{}, fmt.Errorf("%w: %s has a malformed head", ErrCorruptStore, username)
	}
	var head accountHead
	if err := json.Unmarshal(raw[4:4+headLen], &head); err != nil {
		return Account{}, fmt.Errorf("%w: decode %s: %v", ErrCorruptStore, username, err)
	}
	if head.Version != accountRecordVersion {
		return Account{}, fmt.Errorf("%w: account %q has record version %d, this build reads %d",
			ErrCorruptStore, username, head.Version, accountRecordVersion)
	}
	if head.Username != username {
		return Account{}, fmt.Errorf("%w: account record %q names %q", ErrCorruptStore, username, head.Username)
	}
	var body accountBody
	if err := json.Unmarshal(raw[4+headLen:], &body); err != nil {
		return Account{}, fmt.Errorf("%w: decode %s body: %v", ErrCorruptStore, username, err)
	}
	rec := Account{
		Username:           head.Username,
		Salt:               head.Salt,
		KDFTime:            head.KDFTime,
		KDFMemory:          head.KDFMemory,
		KDFThreads:         head.KDFThreads,
		Identity:           head.Identity,
		Origins:            head.Origins,
		Wrapped:            body.Wrapped,
		PreviousIdentities: head.Previous,
	}
	if err := validateAccount(rec); err != nil {
		return Account{}, fmt.Errorf("%w: %s: %v", ErrCorruptStore, username, err)
	}
	return rec, nil
}

// accountsBucketFor returns the account registry bucket, creating it when asked.
func accountsBucketFor(tx *bolt.Tx, create bool) (*bolt.Bucket, error) {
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
		return sys.Bucket([]byte(accountsBucket)), nil
	}
	return sys.CreateBucketIfNotExists([]byte(accountsBucket))
}

// BootstrapOptions configures the first account of a database.
type BootstrapOptions struct {
	Username      string
	Password      string
	KDF           KDFParams
	Origins       []OriginRule
	DefaultSchema string
}

// Bootstrap initializes a database: it generates the master key, creates the
// default schema, writes the header, creates the owner account and grants it
// read+write on the default schema. It returns the owner's session.
func Bootstrap(bdb *bolt.DB, opts BootstrapOptions) (*Session, error) {
	if bdb == nil {
		return nil, fmt.Errorf("%w: database is required", ErrInvalidAccount)
	}
	if _, initialized, err := openOrInit(bdb); err != nil {
		return nil, err
	} else if initialized {
		return nil, ErrAlreadyInitialized
	}
	if err := ValidateUsername(opts.Username); err != nil {
		return nil, err
	}
	schema := opts.DefaultSchema
	if schema == "" {
		schema = DefaultSchemaName
	}
	if err := ValidateSchemaName(schema); err != nil {
		return nil, err
	}
	kdf, err := opts.KDF.resolve()
	if err != nil {
		return nil, err
	}

	master, err := GenerateMasterKey()
	if err != nil {
		return nil, err
	}
	defer wipe(master)

	if _, err := CreateSchema(bdb, master, schema); err != nil {
		return nil, err
	}
	owner, err := NewAccount(opts.Username, opts.Password, master, kdf, opts.Origins)
	if err != nil {
		return nil, err
	}
	if err := CreateAccount(bdb, master, owner); err != nil {
		return nil, err
	}
	if err := WriteHeader(bdb, Header{DefaultSchema: schema, Admin: owner.Identity}); err != nil {
		return nil, err
	}

	kek, identity, err := DeriveAccountKeys(opts.Password, owner.Salt, owner.KDFTime, owner.KDFMemory, owner.KDFThreads)
	if err != nil {
		return nil, err
	}
	wipe(kek)
	grants := GrantRecord{
		Identity: owner.Identity,
		Grants:   []Grant{{Schema: schema, Read: true, Write: true}},
	}
	if err := SetGrants(bdb, master, identity, opts.Username, grants); err != nil {
		return nil, err
	}
	return &Session{
		username:    opts.Username,
		identity:    append(ed25519.PublicKey(nil), owner.Identity...),
		identityKey: append(ed25519.PrivateKey(nil), identity...),
		master:      append([]byte(nil), master...),
		grants:      grants,
	}, nil
}
