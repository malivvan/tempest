// Package crypto provides the authenticated-encryption primitives shared
// by the ts time-series store, the fstree package and the db and vec
// stores.
//
// Every encrypted store uses XChaCha20-Poly1305; keys are always raw 32-byte
// (256-bit) values.
//
// This package also owns the pieces every store shares: key resolution, the
// Keychain (seal/open with rotation fallbacks), the deterministic SIV name
// cipher, the marker framing with its canary, the rotation rewrite helpers and
// the encryption sentinels.
//
// Error convention: the sentinels in this package (ErrAuthFailed, ErrInvalidKey,
// ErrInvalidConfig, ErrWrongMode, ErrEncryptedOrdering) are returned unwrapped.
// Callers may add operation context around them with fmt.Errorf("...: %w", err),
// which keeps errors.Is and errors.As working; the stores in this repository do
// exactly that.
package crypto

import (
	"crypto/cipher"
	"fmt"

	"github.com/malivvan/tempest/internal/crypto/chacha20poly1305"
)

// KeySize is the required key length in bytes (256 bits).
const KeySize = 32

// AEADEngine performs authenticated encryption with XChaCha20-Poly1305.
type AEADEngine struct {
	aead cipher.AEAD
}

// NewAEADEngine creates an XChaCha20-Poly1305 engine for a 32-byte key.
func NewAEADEngine(key []byte) (*AEADEngine, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("%w: XChaCha20-Poly1305 requires a %d-byte key, got %d bytes", ErrInvalidKey, KeySize, len(key))
	}

	aead, err := chacha20poly1305.NewX(key)
	if err != nil {
		return nil, fmt.Errorf("failed to create XChaCha20-Poly1305: %w", err)
	}

	return &AEADEngine{aead: aead}, nil
}

// Encrypt encrypts plaintext using XChaCha20-Poly1305.
func (e *AEADEngine) Encrypt(nonce, plaintext []byte) ([]byte, error) {
	if len(nonce) != e.NonceSize() {
		return nil, fmt.Errorf("nonce must be %d bytes, got %d", e.NonceSize(), len(nonce))
	}
	return e.aead.Seal(nil, nonce, plaintext, nil), nil
}

// SealInto appends the ciphertext for plaintext to dst, using nonce. It lets
// callers lay out nonce||ciphertext in one buffer.
func (e *AEADEngine) SealInto(dst, nonce, plaintext []byte) ([]byte, error) {
	if len(nonce) != e.NonceSize() {
		return nil, fmt.Errorf("nonce must be %d bytes, got %d", e.NonceSize(), len(nonce))
	}
	return e.aead.Seal(dst, nonce, plaintext, nil), nil
}

// Decrypt decrypts ciphertext using XChaCha20-Poly1305.
func (e *AEADEngine) Decrypt(nonce, ciphertext []byte) ([]byte, error) {
	if len(nonce) != e.NonceSize() {
		return nil, fmt.Errorf("nonce must be %d bytes, got %d", e.NonceSize(), len(nonce))
	}

	plaintext, err := e.aead.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, ErrAuthFailed
	}
	return plaintext, nil
}

// NonceSize returns the nonce size for XChaCha20-Poly1305 (24 bytes).
func (e *AEADEngine) NonceSize() int {
	return e.aead.NonceSize()
}

// Overhead returns the authentication tag size (16 bytes).
func (e *AEADEngine) Overhead() int {
	return e.aead.Overhead()
}

// ResolveKey validates the master key and returns a copy of it. Every store
// takes a single raw 32-byte key; rotation is handled by the store's keychain,
// which keeps previous keys as decryption fallbacks.
func ResolveKey(key []byte) ([]byte, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("%w: key must be %d bytes, got %d", ErrInvalidKey, KeySize, len(key))
	}
	return append([]byte(nil), key...), nil
}
