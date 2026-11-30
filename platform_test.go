package tempest

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/malivvan/tempest/internal/crypto/bip39"
	"github.com/malivvan/tempest/internal/testify/require"
)

const fakeTPMMagic = "FTPM1"

// fakePlatform is an in-memory stand-in for the TPM seam. It seals by masking
// the secret, records the PCR values at seal time and refuses to unseal once a
// bound register changes, which is the property the store relies on.
type fakePlatform struct {
	mu        sync.Mutex
	available bool
	pcrs      map[int]byte
}

func newFakePlatform() *fakePlatform {
	return &fakePlatform{available: true, pcrs: map[int]byte{0: 1, 7: 2, 16: 3}}
}

// installFakePlatform swaps the TPM seam for the duration of a test.
func installFakePlatform(t *testing.T) *fakePlatform {
	t.Helper()
	f := newFakePlatform()
	oldSeal, oldUnseal := sealPlatform, unsealPlatform
	sealPlatform = f.seal
	unsealPlatform = f.unseal
	t.Cleanup(func() { sealPlatform, unsealPlatform = oldSeal, oldUnseal })
	return f
}

func (f *fakePlatform) seal(_ string, secret []byte, pcrs []int) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.available {
		return nil, errors.New("fake tpm: unavailable")
	}
	if len(secret) != 32 {
		return nil, fmt.Errorf("fake tpm: secret must be 32 bytes, got %d", len(secret))
	}
	out := []byte(fakeTPMMagic)
	out = append(out, byte(len(pcrs)))
	for _, pcr := range pcrs {
		out = append(out, byte(int8(pcr)), f.pcrs[pcr])
	}
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(len(secret)))
	out = append(out, length[:]...)
	for _, b := range secret {
		out = append(out, b^0xa5)
	}
	return out, nil
}

func (f *fakePlatform) unseal(_ string, sealed []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.available {
		return nil, errors.New("fake tpm: unavailable")
	}
	if len(sealed) < len(fakeTPMMagic)+1 || string(sealed[:len(fakeTPMMagic)]) != fakeTPMMagic {
		return nil, errors.New("fake tpm: malformed blob")
	}
	off := len(fakeTPMMagic)
	count := int(sealed[off])
	off++
	for i := 0; i < count; i++ {
		if off+2 > len(sealed) {
			return nil, errors.New("fake tpm: truncated PCR list")
		}
		pcr, want := int(int8(sealed[off])), sealed[off+1]
		off += 2
		if f.pcrs[pcr] != want {
			return nil, fmt.Errorf("fake tpm: PCR %d no longer matches", pcr)
		}
	}
	if off+2 > len(sealed) {
		return nil, errors.New("fake tpm: truncated secret")
	}
	length := int(binary.BigEndian.Uint16(sealed[off:]))
	off += 2
	if off+length != len(sealed) {
		return nil, errors.New("fake tpm: malformed secret")
	}
	secret := make([]byte, length)
	for i, b := range sealed[off:] {
		secret[i] = b ^ 0xa5
	}
	return secret, nil
}

// platformOptions is testOptions plus an optional platform factor.
func platformOptions(password string, platform *PlatformOptions) *Options {
	opts := testOptions(password)
	opts.Platform = platform
	return opts
}

func openOptions(t *testing.T, path string, opts *Options) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, 0o600, opts)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func writeProbe(t *testing.T, s *Store) {
	t.Helper()
	require.NoError(t, s.Record().Set(context.Background(), "cfg", "probe", "value"))
}

func readProbe(t *testing.T, s *Store) {
	t.Helper()
	var got string
	require.NoError(t, s.Record().Get(context.Background(), "cfg", "probe", &got))
	require.Equal(t, "value", got)
}

// TestPlatformFactorModes covers the four factor combinations end to end: each
// one creates, reports its mode and reopens with the same factors.
func TestPlatformFactorModes(t *testing.T) {
	for _, tc := range []struct {
		name     string
		password string
		platform bool
	}{
		{"header", "", false},
		{"header and password", "pw", false},
		{"header and platform", "", true},
		{"header, platform and password", "pw", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installFakePlatform(t)
			path := filepath.Join(t.TempDir(), "modes.db")

			var mnemonic string
			opts := testOptions(tc.password)
			if tc.platform {
				opts.Platform = &PlatformOptions{Enabled: true, Mnemonic: func(phrase string) error {
					mnemonic = phrase
					return nil
				}}
			}
			s := openOptions(t, path, opts)
			writeProbe(t, s)

			mode, err := s.Mode()
			require.NoError(t, err)
			require.Equal(t, Mode{Password: tc.password != "", Platform: tc.platform}, mode)

			if tc.platform {
				require.Len(t, strings.Fields(mnemonic), 24, "a platform store shows a 24-word phrase")
				// The phrase maps back to the secret the store derived from.
				secret, err := bip39.EntropyFromMnemonic(mnemonic)
				require.NoError(t, err)
				require.Equal(t, s.platform, secret)
			} else {
				require.Empty(t, mnemonic, "a store without the factor generates no phrase")
			}
			require.NoError(t, s.Close())

			reopts := testOptions(tc.password)
			if tc.platform {
				reopts.Platform = &PlatformOptions{Enabled: true}
			}
			reopened := openOptions(t, path, reopts)
			readProbe(t, reopened)
			again, err := reopened.Mode()
			require.NoError(t, err)
			require.Equal(t, mode, again)
		})
	}
}

// TestPlatformNeedsTheTPMOrThePhrase proves the two ways to open a platform
// store: the TPM that sealed the secret, or the recovery phrase.
func TestPlatformNeedsTheTPMOrThePhrase(t *testing.T) {
	f := installFakePlatform(t)
	path := filepath.Join(t.TempDir(), "recover.db")

	var mnemonic string
	s := openOptions(t, path, platformOptions("pw", &PlatformOptions{Enabled: true, Mnemonic: func(phrase string) error {
		mnemonic = phrase
		return nil
	}}))
	writeProbe(t, s)
	secret := append([]byte(nil), s.platform...)
	require.NoError(t, s.Close())

	// The TPM is gone and no recovery input was supplied.
	f.mu.Lock()
	f.available = false
	f.mu.Unlock()
	_, err := Open(context.Background(), path, 0o600, platformOptions("pw", &PlatformOptions{Enabled: true}))
	require.ErrorIs(t, err, ErrPlatformUnavailable)

	// The phrase reproduces the secret without the TPM.
	recovered := openOptions(t, path, platformOptions("pw", &PlatformOptions{Recovery: mnemonic}))
	readProbe(t, recovered)
	require.Equal(t, secret, recovered.platform)
	require.NoError(t, recovered.Close())

	// So does the raw secret.
	raw := openOptions(t, path, platformOptions("pw", &PlatformOptions{RecoverySecret: secret}))
	readProbe(t, raw)
	require.NoError(t, raw.Close())

	// A phrase with a wrong word is refused, and a wrong secret fails the canary.
	fields := strings.Fields(mnemonic)
	fields[0] = "zoo"
	_, err = Open(context.Background(), path, 0o600, platformOptions("pw", &PlatformOptions{Recovery: strings.Join(fields, " ")}))
	require.ErrorIs(t, err, ErrInvalidPassword)

	wrong := bytes.Repeat([]byte{0x11}, 32)
	require.NotEqual(t, secret, wrong)
	_, err = Open(context.Background(), path, 0o600, platformOptions("pw", &PlatformOptions{RecoverySecret: wrong}))
	require.ErrorIs(t, err, ErrInvalidPassword)
}

// TestPlatformPCRChangeRequiresRecovery covers the tamper-evidence path: a
// changed register stops the TPM unsealing, and the recovery phrase plus a
// re-seal restores normal operation.
func TestPlatformPCRChangeRequiresRecovery(t *testing.T) {
	f := installFakePlatform(t)
	path := filepath.Join(t.TempDir(), "pcr.db")

	var mnemonic string
	s := openOptions(t, path, platformOptions("", &PlatformOptions{
		Enabled: true,
		PCRs:    []int{16},
		Mnemonic: func(phrase string) error {
			mnemonic = phrase
			return nil
		},
	}))
	writeProbe(t, s)
	require.NoError(t, s.Close())

	// The bound register changes, so the sealed blob no longer unseals.
	f.mu.Lock()
	f.pcrs[16] = 99
	f.mu.Unlock()
	_, err := Open(context.Background(), path, 0o600, platformOptions("", &PlatformOptions{Enabled: true}))
	require.ErrorIs(t, err, ErrPlatformUnavailable)

	// Recover with the phrase and re-seal without PCR binding.
	recovered := openOptions(t, path, platformOptions("", &PlatformOptions{Recovery: mnemonic}))
	readProbe(t, recovered)
	require.NoError(t, recovered.ReSealPlatform(context.Background(), ReSealPlatformOptions{}))
	require.Empty(t, recovered.header.PlatformPCRs, "re-sealing without PCRs drops the binding")
	require.NoError(t, recovered.Close())

	// The TPM works again.
	reopened := openOptions(t, path, platformOptions("", &PlatformOptions{Enabled: true}))
	readProbe(t, reopened)
}

// TestReSealPlatformKeepsSeed proves a re-seal rewrites only the header.
func TestReSealPlatformKeepsSeed(t *testing.T) {
	installFakePlatform(t)
	path := filepath.Join(t.TempDir(), "reseal.db")

	s := openOptions(t, path, platformOptions("pw", &PlatformOptions{Enabled: true}))
	writeProbe(t, s)
	seedBefore := append([]byte(nil), s.seed...)
	identityBefore := s.header.PreviousIdentities

	require.NoError(t, s.ReSealPlatform(context.Background(), ReSealPlatformOptions{PCRs: []int{0, 7}}))
	require.Equal(t, seedBefore, s.seed, "a re-seal must not change the seed")
	require.Equal(t, []int{0, 7}, s.header.PlatformPCRs)
	require.Equal(t, identityBefore, s.header.PreviousIdentities)
	readProbe(t, s)

	// A secret that is not the store's would strand the header.
	wrong := bytes.Repeat([]byte{0x22}, 32)
	require.ErrorIs(t, s.ReSealPlatform(context.Background(), ReSealPlatformOptions{Secret: wrong}), ErrInvalidPassword)
	require.ErrorIs(t, s.ReSealPlatform(context.Background(), ReSealPlatformOptions{Secret: []byte("short")}), ErrInvalidOptions)
	require.NoError(t, s.Close())

	reopened := openOptions(t, path, platformOptions("pw", &PlatformOptions{Enabled: true}))
	readProbe(t, reopened)
}

// TestReSealPlatformRequiresPlatformFactor keeps the API honest on a store that
// has no sealed secret to replace.
func TestReSealPlatformRequiresPlatformFactor(t *testing.T) {
	installFakePlatform(t)
	path := filepath.Join(t.TempDir(), "plain.db")
	s := openOptions(t, path, testOptions("pw"))
	require.ErrorIs(t, s.ReSealPlatform(context.Background(), ReSealPlatformOptions{}), ErrInvalidOptions)
}

// TestRotateAcrossPlatformModes covers every transition the factor allows.
func TestRotateAcrossPlatformModes(t *testing.T) {
	ctx := context.Background()
	installFakePlatform(t)
	path := filepath.Join(t.TempDir(), "rotate.db")

	// header -> header+platform
	s := openOptions(t, path, testOptions("pw"))
	writeProbe(t, s)
	var mnemonic string
	require.NoError(t, s.Rotate(ctx, RotateOptions{
		CurrentPassword: "pw",
		NewPassword:     "pw",
		Platform: &PlatformOptions{Enabled: true, Mnemonic: func(phrase string) error {
			mnemonic = phrase
			return nil
		}},
	}))
	require.NotEmpty(t, mnemonic)
	mode, err := s.Mode()
	require.NoError(t, err)
	require.Equal(t, Mode{Password: true, Platform: true}, mode)
	readProbe(t, s)

	// A second rotation that only changes the PCR binding keeps the seed and
	// the ledger identities: nothing is re-keyed.
	seedBefore := append([]byte(nil), s.seed...)
	identitiesBefore := len(s.header.PreviousIdentities)
	require.NoError(t, s.Rotate(ctx, RotateOptions{
		CurrentPassword: "pw",
		NewPassword:     "pw",
		Platform:        &PlatformOptions{Enabled: true, PCRs: []int{7}},
	}))
	require.Equal(t, seedBefore, s.seed, "a seal-only rotation must not re-key")
	require.Len(t, s.header.PreviousIdentities, identitiesBefore)
	require.Equal(t, []int{7}, s.header.PlatformPCRs)
	readProbe(t, s)
	require.NoError(t, s.Close())

	// The platform factor survives a reopen.
	reopened := openOptions(t, path, platformOptions("pw", &PlatformOptions{Enabled: true}))
	readProbe(t, reopened)

	// header+platform -> header: removing the factor drops the sealed blob.
	require.NoError(t, reopened.Rotate(ctx, RotateOptions{
		CurrentPassword: "pw",
		NewPassword:     "pw",
		Platform:        &PlatformOptions{Enabled: false},
	}))
	dropped, err := reopened.Mode()
	require.NoError(t, err)
	require.Equal(t, Mode{Password: true, Platform: false}, dropped)
	require.Empty(t, reopened.header.PlatformSealed)
	require.Empty(t, reopened.header.PlatformPCRs)
	readProbe(t, reopened)
	require.NoError(t, reopened.Close())

	// A store without the factor opens without any platform options.
	final := openOptions(t, path, testOptions("pw"))
	readProbe(t, final)
	finalMode, err := final.Mode()
	require.NoError(t, err)
	require.Equal(t, Mode{Password: true, Platform: false}, finalMode)
}

// TestEnablePlatform covers the one-shot API: it returns the phrase once and
// refuses a store that already has the factor.
func TestEnablePlatform(t *testing.T) {
	ctx := context.Background()
	installFakePlatform(t)
	path := filepath.Join(t.TempDir(), "enable.db")

	s := openOptions(t, path, testOptions("pw"))
	writeProbe(t, s)
	mnemonic, err := s.EnablePlatform(ctx, EnablePlatformOptions{CurrentPassword: "pw"})
	require.NoError(t, err)
	require.Len(t, strings.Fields(mnemonic), 24)
	mode, err := s.Mode()
	require.NoError(t, err)
	require.True(t, mode.Platform)
	readProbe(t, s)

	_, err = s.EnablePlatform(ctx, EnablePlatformOptions{CurrentPassword: "pw"})
	require.ErrorIs(t, err, ErrInvalidOptions)
	require.NoError(t, s.Close())

	// The returned phrase opens the store without the TPM.
	recovered := openOptions(t, path, platformOptions("pw", &PlatformOptions{Recovery: mnemonic}))
	readProbe(t, recovered)
}

// TestPlatformOptionsValidation pins the option checks.
func TestPlatformOptionsValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "invalid.db")
	tests := []struct {
		name     string
		platform *PlatformOptions
	}{
		{"recovery and secret", &PlatformOptions{Recovery: "phrase", RecoverySecret: make([]byte, 32)}},
		{"short secret", &PlatformOptions{RecoverySecret: make([]byte, 16)}},
		{"pcr out of range", &PlatformOptions{PCRs: []int{24}}},
		{"duplicate pcr", &PlatformOptions{PCRs: []int{7, 7}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Open(context.Background(), path, 0o600, platformOptions("pw", tt.platform))
			require.ErrorIs(t, err, ErrInvalidOptions)
		})
	}
}

// TestPlatformRecoveryRefusedWithoutFactor keeps a recovery input from being
// silently ignored on a store that has nothing to recover.
func TestPlatformRecoveryRefusedWithoutFactor(t *testing.T) {
	installFakePlatform(t)
	path := filepath.Join(t.TempDir(), "no-factor.db")
	s := openOptions(t, path, testOptions("pw"))
	require.NoError(t, s.Close())

	_, err := Open(context.Background(), path, 0o600,
		platformOptions("pw", &PlatformOptions{RecoverySecret: make([]byte, 32)}))
	require.ErrorIs(t, err, ErrInvalidOptions)

	// Asking to enable the factor on an existing store is a rotation, not an open.
	_, err = Open(context.Background(), path, 0o600, platformOptions("pw", &PlatformOptions{Enabled: true}))
	require.ErrorIs(t, err, ErrInvalidOptions)
}

// TestPlatformFactorComesFromTheHeader pins the open contract: the header
// decides the factor, so a platform store opens from the TPM even when the
// caller passes no PlatformOptions, and fails once the TPM is gone. The canary
// binds the combination, so a store cannot be opened by simply omitting a
// factor the header requires.
func TestPlatformFactorComesFromTheHeader(t *testing.T) {
	f := installFakePlatform(t)
	path := filepath.Join(t.TempDir(), "bind.db")
	s := openOptions(t, path, platformOptions("pw", &PlatformOptions{Enabled: true}))
	writeProbe(t, s)
	require.NoError(t, s.Close())

	// No platform options at all: the TPM supplies the factor.
	plain := openOptions(t, path, testOptions("pw"))
	readProbe(t, plain)
	require.NoError(t, plain.Close())

	// Without the TPM the same open cannot derive the seed.
	f.mu.Lock()
	f.available = false
	f.mu.Unlock()
	_, err := Open(context.Background(), path, 0o600, testOptions("pw"))
	require.ErrorIs(t, err, ErrPlatformUnavailable)
}
