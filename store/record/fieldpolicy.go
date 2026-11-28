package record

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"github.com/malivvan/tempest/internal/crypto"
	bolt "go.etcd.io/bbolt"
	bolterrors "go.etcd.io/bbolt/errors"
)

// FieldPolicy controls how one struct field is stored. It is a field-level
// primitive for regulated data: a field can be sealed on its own, rewritten
// before it reaches the store, and kept out of the indexes.
//
// A policy applies by field name to every mapped type that has a field with that
// name. A store without policies is byte-identical to one written before this
// existed: nothing is applied and no marker is written.
type FieldPolicy struct {
	// Sealed seals this field's value on its own, before the record value is
	// encoded. The field is unreadable in a raw dump even when the store itself
	// is plaintext, and only a store opened with the same key can restore it.
	// Sealing needs a key (Config.Secret) and a string field, and it implies
	// that the field is not indexed: ciphertext would either leak equality or
	// never match.
	Sealed bool
	// Indexable keeps this field in the store's index buckets. A policy that
	// sets it to false drops the field from every index, so a lookup by it is
	// refused instead of scanning values it cannot interpret.
	Indexable bool
	// Redact rewrites the value before it is stored, sealed or indexed. It is
	// lossy and one-way: a read returns the redacted value, not the original.
	Redact func(string) string
}

// sealedFieldsConfigured reports whether any policy seals a field, which is what
// makes the store need a keychain even when no encryption flag is set.
func sealedFieldsConfigured(fields map[string]FieldPolicy) bool {
	for _, p := range fields {
		if p.Sealed {
			return true
		}
	}
	return false
}

// sealedFieldPrefix marks a stored field value that was sealed on its own. It
// starts with a NUL byte so no ordinary value can be mistaken for one.
const sealedFieldPrefix = "\x00tempest:sealed:v1:"

// WithFieldPolicy returns a copy of the configuration with the policy for one
// field set. The receiver is not modified, so a shared Config stays reusable.
func (c Config) WithFieldPolicy(field string, p FieldPolicy) Config {
	fields := make(map[string]FieldPolicy, len(c.Fields)+1)
	for name, existing := range c.Fields {
		fields[name] = existing
	}
	fields[field] = p
	c.Fields = fields
	return c
}

// sealed reports whether the policy stores its value as ciphertext.
func (p FieldPolicy) sealed() bool { return p.Sealed }

// indexed reports whether the policy keeps the field in the indexes.
func (p FieldPolicy) indexed() bool { return p.Indexable && !p.Sealed }

// validateFieldPolicies checks the policy set against the configuration it will
// run with. A sealed field needs a key and cannot be indexed; an empty field
// name can never match a struct field.
func validateFieldPolicies(cfg Config, fields map[string]FieldPolicy) error {
	for name, p := range fields {
		if name == "" {
			return fmt.Errorf("%w: empty field name in Config.Fields", ErrInvalidConfig)
		}
		if !p.Sealed && !p.Indexable && p.Redact == nil {
			continue
		}
		if p.Sealed {
			if len(cfg.Secret) == 0 {
				return fmt.Errorf("%w: field %q is sealed, so the store needs Config.Secret", ErrInvalidConfig, name)
			}
			if p.Indexable {
				return fmt.Errorf("%w: field %q is sealed and cannot be indexed", ErrInvalidConfig, name)
			}
		}
	}
	return nil
}

// fieldPolicyFor returns the policy for a field, and whether one is configured.
func (s *Store) fieldPolicyFor(field string) (FieldPolicy, bool) {
	if s == nil || len(s.fields) == 0 {
		return FieldPolicy{}, false
	}
	p, ok := s.fields[field]
	return p, ok
}

// sealedField reports whether a field is sealed under the store's policy.
func (s *Store) sealedField(field string) bool {
	p, ok := s.fieldPolicyFor(field)
	return ok && p.Sealed
}

// fieldIndexable reports whether a field may be written to an index bucket. A
// field without a policy keeps whatever its struct tag asks for.
func (s *Store) fieldIndexable(field string) bool {
	p, ok := s.fieldPolicyFor(field)
	if !ok {
		return true
	}
	return p.indexed()
}

// applyFieldPolicies returns the value to encode for data. It never mutates the
// caller's value: the seals and redactions are applied to a copy of the struct, so
// Save leaves the pointer it was given untouched.
//
// forTrace replaces a sealed value with a stable marker instead of ciphertext, so
// the ledger digest is deterministic and still never covers the plaintext.
func (n *node) applyFieldPolicies(data any, forTrace bool) (any, error) {
	if n == nil || n.s == nil || len(n.s.fields) == 0 {
		return data, nil
	}
	v := reflect.ValueOf(data)
	if !v.IsValid() || v.Kind() != reflect.Pointer || v.IsNil() {
		return data, nil
	}
	elem := v.Elem()
	if elem.Kind() != reflect.Struct {
		return data, nil
	}

	copied := false
	out := reflect.New(elem.Type())
	out.Elem().Set(elem)
	for name, policy := range n.s.fields {
		if !policy.Sealed && policy.Redact == nil {
			continue
		}
		field := out.Elem().FieldByName(name)
		if !field.IsValid() {
			continue
		}
		if field.Kind() != reflect.String {
			return nil, fmt.Errorf("%w: field %q must be a string to be sealed or redacted", ErrInvalidConfig, name)
		}
		if !field.CanSet() {
			return nil, fmt.Errorf("%w: field %q is not settable", ErrInvalidConfig, name)
		}
		value := field.String()
		if policy.Redact != nil {
			value = policy.Redact(value)
		}
		if policy.Sealed {
			if forTrace {
				value = sealedFieldPrefix + "trace"
			} else {
				sealed, err := n.sealField(name, value)
				if err != nil {
					return nil, err
				}
				value = sealed
			}
		}
		field.SetString(value)
		copied = true
	}
	if !copied {
		return data, nil
	}
	return out.Interface(), nil
}

// traceFieldValue returns the value whose digest identifies a write in the trace
// log: redacted fields carry the stored value and sealed fields a stable marker,
// so the digest never covers a sealed plaintext.
func (n *node) traceFieldValue(data any) (any, error) {
	if n == nil || n.s == nil {
		return data, nil
	}
	return n.applyFieldPolicies(data, true)
}

// restoreFieldPolicies unseals the fields of a decoded record in place. Redaction
// is one-way, so a redacted-but-not-sealed field keeps the redacted value.
func (n *node) restoreFieldPolicies(data any) error {
	if n == nil || n.s == nil || len(n.s.fields) == 0 {
		return nil
	}
	v := reflect.ValueOf(data)
	if !v.IsValid() || v.Kind() != reflect.Pointer || v.IsNil() {
		return nil
	}
	elem := v.Elem()
	if elem.Kind() != reflect.Struct {
		return nil
	}
	for name, policy := range n.s.fields {
		if !policy.Sealed {
			continue
		}
		field := elem.FieldByName(name)
		if !field.IsValid() || field.Kind() != reflect.String || !field.CanSet() {
			continue
		}
		stored := field.String()
		if !strings.HasPrefix(stored, sealedFieldPrefix) {
			continue
		}
		plain, err := n.openField(name, stored)
		if err != nil {
			return err
		}
		field.SetString(plain)
	}
	return nil
}

// sealField seals one field value with the store's field key. The field name is
// bound into the ciphertext, so a sealed value cannot be moved to another field.
func (n *node) sealField(field, plain string) (string, error) {
	kc := n.fieldKeychain()
	if kc == nil {
		return "", fmt.Errorf("%w: field %q is sealed, so the store needs a key", ErrInvalidConfig, field)
	}
	sealed, err := kc.Seal([]byte(field + "\x00" + plain))
	if err != nil {
		return "", fmt.Errorf("record: seal field %q: %w", field, err)
	}
	return sealedFieldPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// openField reverses sealField.
func (n *node) openField(field, stored string) (string, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(stored, sealedFieldPrefix))
	if err != nil {
		return "", fmt.Errorf("record: field %q has a malformed sealed value: %w", field, err)
	}
	kc := n.fieldKeychain()
	if kc == nil {
		return "", fmt.Errorf("%w: field %q is sealed, so the store needs a key", ErrInvalidConfig, field)
	}
	plain, err := kc.Open(raw)
	if err != nil {
		return "", fmt.Errorf("record: open field %q: %w", field, err)
	}
	prefix := field + "\x00"
	if !strings.HasPrefix(string(plain), prefix) {
		return "", fmt.Errorf("%w: field %q holds a value sealed for another field", ErrAuthFailed, field)
	}
	return strings.TrimPrefix(string(plain), prefix), nil
}

// fieldKeychain returns the cipher that seals individual fields, or nil when the
// store has no field policies that need one.
func (n *node) fieldKeychain() *crypto.Keychain {
	if n == nil || n.s == nil {
		return nil
	}
	return n.s.fieldKC
}

// fieldKey derives the key a store seals its fields with. It is domain-separated
// from the store's value keys, so a field is sealed under a key of its own even
// when the store also encrypts its values.
func fieldKey(secret []byte) []byte {
	sum := sha256.Sum256(append([]byte("tempest/db/field/v1\x00"), secret...))
	return sum[:]
}

// fieldPolicyDigest identifies the policy set, so a store cannot be reopened with
// a different one and silently serve values that were stored under the old rules.
func fieldPolicyDigest(fields map[string]FieldPolicy) string {
	if len(fields) == 0 {
		return ""
	}
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)

	h := sha256.New()
	for _, name := range names {
		p := fields[name]
		flags := []string{name}
		if p.Sealed {
			flags = append(flags, "sealed")
		}
		if p.Indexable {
			flags = append(flags, "indexed")
		}
		if p.Redact != nil {
			flags = append(flags, "redacted")
		}
		_, _ = h.Write([]byte(strings.Join(flags, ":")))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ensureFieldPolicy records the policy digest in the store header and refuses a
// store whose values were written under a different one. Only the digest is
// stored: the field names never reach the database.
//
// The header is read first and written only when the policy set is new, so a
// read-only handle (backup verification) can still open a store that already
// carries the digest.
func (n *node) ensureFieldPolicy(bdb *bolt.DB) error {
	digest := fieldPolicyDigest(n.s.fields)
	var stored string
	if err := bdb.View(func(tx *bolt.Tx) error {
		if b := n.getBucket(tx, databaseInfo); b != nil {
			stored = string(b.Get([]byte(fieldPolicyKey)))
		}
		return nil
	}); err != nil {
		return err
	}
	if stored != "" {
		if stored != digest {
			return fmt.Errorf("%w: the store was written with a different field policy", ErrPolicyConflict)
		}
		return nil
	}
	if digest == "" {
		return nil
	}
	err := bdb.Update(func(tx *bolt.Tx) error {
		b, err := n.createBucketIfNotExists(tx, databaseInfo)
		if err != nil {
			return err
		}
		return b.Put([]byte(fieldPolicyKey), []byte(digest))
	})
	if errors.Is(err, bolterrors.ErrDatabaseReadOnly) {
		// A read-only handle cannot record the digest; the next writable open
		// writes it.
		return nil
	}
	return err
}
