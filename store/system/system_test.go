package system

import (
	"bytes"
	"errors"
	"testing"
)

func TestKDFPresets(t *testing.T) {
	if FastKDFTime != 1 || FastKDFMemory != 64*MiB || FastKDFThreads != 1 {
		t.Fatalf("fast preset = (%d, %d, %d)", FastKDFTime, FastKDFMemory, FastKDFThreads)
	}
	if DefaultKDFTime != 3 || DefaultKDFMemory != 64*MiB || DefaultKDFThreads != 4 {
		t.Fatalf("default preset = (%d, %d, %d)", DefaultKDFTime, DefaultKDFMemory, DefaultKDFThreads)
	}
	if StrongKDFTime != 4 || StrongKDFMemory != 256*MiB || StrongKDFThreads != 8 {
		t.Fatalf("strong preset = (%d, %d, %d)", StrongKDFTime, StrongKDFMemory, StrongKDFThreads)
	}

	if FastKDFTime >= DefaultKDFTime || DefaultKDFTime >= StrongKDFTime {
		t.Fatal("preset time values are not ordered")
	}
	if FastKDFMemory > DefaultKDFMemory || DefaultKDFMemory >= StrongKDFMemory {
		t.Fatal("preset memory values are not ordered")
	}
	if FastKDFThreads >= DefaultKDFThreads || DefaultKDFThreads >= StrongKDFThreads {
		t.Fatal("preset thread values are not ordered")
	}
}

func TestValidateKDFParams(t *testing.T) {
	tests := []struct {
		name    string
		time    uint32
		memory  uint32
		threads uint8
		wantErr bool
	}{
		{name: "default", time: DefaultKDFTime, memory: DefaultKDFMemory, threads: DefaultKDFThreads},
		{name: "zero time", memory: DefaultKDFMemory, threads: 1, wantErr: true},
		{name: "zero memory", time: 1, threads: 1, wantErr: true},
		{name: "zero threads", time: 1, memory: DefaultKDFMemory, wantErr: true},
		{name: "memory below 8*threads", time: 1, memory: 8, threads: 2, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateKDFParams(tt.time, tt.memory, tt.threads, ErrInvalidOptions)
			if tt.wantErr && !errors.Is(err, ErrInvalidOptions) {
				t.Fatalf("ValidateKDFParams() = %v, want ErrInvalidOptions", err)
			}
			if !tt.wantErr && err != nil {
				t.Fatalf("ValidateKDFParams() = %v, want nil", err)
			}
		})
	}
}

func TestNewSalt(t *testing.T) {
	first, err := NewSalt()
	if err != nil {
		t.Fatalf("newSalt: %v", err)
	}
	if len(first) != SaltSize {
		t.Fatalf("salt length = %d, want %d", len(first), SaltSize)
	}
	second, err := NewSalt()
	if err != nil {
		t.Fatalf("newSalt: %v", err)
	}
	if bytes.Equal(first, second) {
		t.Fatal("newSalt returned the same salt twice")
	}
}

func TestDeriveStoreSeed(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	salt := []byte("0123456789abcdef")

	first, err := DeriveStoreSeed(secret, "password", salt, FastKDFTime, FastKDFMemory, FastKDFThreads, nil)
	if err != nil {
		t.Fatalf("DeriveStoreSeed: %v", err)
	}
	if len(first) != KeySize {
		t.Fatalf("seed length = %d, want %d", len(first), KeySize)
	}
	again, err := DeriveStoreSeed(secret, "password", salt, FastKDFTime, FastKDFMemory, FastKDFThreads, nil)
	if err != nil {
		t.Fatalf("DeriveStoreSeed: %v", err)
	}
	if !bytes.Equal(first, again) {
		t.Fatal("DeriveStoreSeed is not deterministic")
	}

	other, err := DeriveStoreSeed(secret, "other", salt, FastKDFTime, FastKDFMemory, FastKDFThreads, nil)
	if err != nil {
		t.Fatalf("DeriveStoreSeed: %v", err)
	}
	if bytes.Equal(first, other) {
		t.Fatal("different passwords produced the same seed")
	}

	otherSalt, err := DeriveStoreSeed(secret, "password", []byte("fedcba9876543210"), FastKDFTime, FastKDFMemory, FastKDFThreads, nil)
	if err != nil {
		t.Fatalf("DeriveStoreSeed: %v", err)
	}
	if bytes.Equal(first, otherSalt) {
		t.Fatal("different salts produced the same seed")
	}

	// passwordless derives from the secret alone, and a different secret
	// changes the result
	passwordless, err := DeriveStoreSeed(secret, "", nil, 0, 0, 0, nil)
	if err != nil {
		t.Fatalf("DeriveStoreSeed: %v", err)
	}
	againPasswordless, err := DeriveStoreSeed(secret, "", nil, 0, 0, 0, nil)
	if err != nil {
		t.Fatalf("DeriveStoreSeed: %v", err)
	}
	if !bytes.Equal(passwordless, againPasswordless) {
		t.Fatal("passwordless derivation is not deterministic")
	}
	if bytes.Equal(passwordless, first) {
		t.Fatal("a passwordless seed must differ from a password-derived seed")
	}
	otherSecret, err := DeriveStoreSeed([]byte("abcdef0123456789abcdef0123456789"), "", nil, 0, 0, 0, nil)
	if err != nil {
		t.Fatalf("DeriveStoreSeed: %v", err)
	}
	if bytes.Equal(passwordless, otherSecret) {
		t.Fatal("different secrets produced the same seed")
	}

	// the secret must be exactly KeySize bytes
	if _, err := DeriveStoreSeed([]byte("short"), "", nil, 0, 0, 0, nil); err == nil {
		t.Fatal("DeriveStoreSeed accepted a short secret")
	}
	// a password requires stored KDF parameters
	if _, err := DeriveStoreSeed(secret, "password", nil, 0, 0, 0, nil); err == nil {
		t.Fatal("DeriveStoreSeed accepted a password without a salt")
	}
}

func TestDeriveStoreSeedPlatformFactor(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	salt := []byte("0123456789abcdef")
	platform := []byte("fedcba9876543210fedcba9876543210")
	factors := func(password, platform []byte) []byte {
		t.Helper()
		pw := ""
		if len(password) != 0 {
			pw = "password"
		}
		seed, err := DeriveStoreSeed(secret, pw, salt, FastKDFTime, FastKDFMemory, FastKDFThreads, platform)
		if err != nil {
			t.Fatalf("DeriveStoreSeed: %v", err)
		}
		return seed
	}

	// Every factor combination derives a seed of its own.
	seen := map[string]string{}
	for _, tc := range []struct {
		name              string
		password, platSec []byte
	}{
		{"header", nil, nil},
		{"header+password", []byte("1"), nil},
		{"header+platform", nil, platform},
		{"header+platform+password", []byte("1"), platform},
	} {
		seed := factors(tc.password, tc.platSec)
		if len(seed) != KeySize {
			t.Fatalf("%s: seed length = %d", tc.name, len(seed))
		}
		if other, dup := seen[string(seed)]; dup {
			t.Fatalf("%s and %s derived the same seed", tc.name, other)
		}
		seen[string(seed)] = tc.name
	}

	// A wrong-length platform secret is rejected, and the same inputs stay
	// deterministic.
	if _, err := DeriveStoreSeed(secret, "", nil, 0, 0, 0, []byte("short")); err == nil {
		t.Fatal("DeriveStoreSeed accepted a short platform secret")
	}
	if !bytes.Equal(factors(nil, platform), factors(nil, platform)) {
		t.Fatal("platform derivation is not deterministic")
	}
}

func TestCanaryBindsFactorMode(t *testing.T) {
	seed, err := DeriveStoreSeed([]byte("0123456789abcdef0123456789abcdef"), "password", []byte("0123456789abcdef"),
		FastKDFTime, FastKDFMemory, FastKDFThreads, nil)
	if err != nil {
		t.Fatalf("DeriveStoreSeed: %v", err)
	}

	sealed, err := SealStoreCanary(seed, true, false)
	if err != nil {
		t.Fatalf("SealStoreCanary: %v", err)
	}
	if err := VerifyStoreCanary(seed, true, false, sealed); err != nil {
		t.Fatalf("VerifyStoreCanary: %v", err)
	}
	// The same seed with a different factor claim cannot open the canary.
	if err := VerifyStoreCanary(seed, true, true, sealed); err == nil {
		t.Fatal("canary accepted a different platform claim")
	}
	if err := VerifyStoreCanary(seed, false, false, sealed); err == nil {
		t.Fatal("canary accepted a different password claim")
	}
	if CanaryPlaintext(true, true) == CanaryPlaintext(true, false) {
		t.Fatal("canary plaintext does not bind the platform flag")
	}
}

func TestHeaderPlatformValidation(t *testing.T) {
	base := Header{
		Secret: [KeySize]byte{1},
		Canary: []byte("canary"),
	}
	if err := base.Validate(); err != nil {
		t.Fatalf("plain header: %v", err)
	}

	// Platform fields without the flag are refused.
	noFlag := base
	noFlag.PlatformSealed = []byte("sealed")
	if err := noFlag.Validate(); err == nil {
		t.Fatal("Validate accepted platform fields without the flag")
	}

	// The flag requires a sealed blob.
	noBlob := base
	noBlob.Platform = true
	if err := noBlob.Validate(); err == nil {
		t.Fatal("Validate accepted a platform header without a sealed secret")
	}

	// PCRs must be inside the TPM range and unique.
	for _, pcr := range []int{-1, MaxPCR + 1} {
		bad := base
		bad.Platform = true
		bad.PlatformSealed = []byte("sealed")
		bad.PlatformPCRs = []int{pcr}
		if err := bad.Validate(); err == nil {
			t.Fatalf("Validate accepted PCR %d", pcr)
		}
	}
	dup := base
	dup.Platform = true
	dup.PlatformSealed = []byte("sealed")
	dup.PlatformPCRs = []int{7, 7}
	if err := dup.Validate(); err == nil {
		t.Fatal("Validate accepted a duplicate PCR")
	}

	good := base
	good.Platform = true
	good.PlatformSealed = []byte("sealed")
	good.PlatformPCRs = []int{0, 7}
	if err := good.Validate(); err != nil {
		t.Fatalf("valid platform header: %v", err)
	}
}

func TestHeaderPlatformRoundTrip(t *testing.T) {
	h := Header{
		Secret:         [KeySize]byte{1, 2, 3},
		Platform:       true,
		PlatformSealed: []byte("sealed-blob"),
		PlatformPCRs:   []int{0, 7, 23},
		Canary:         []byte("canary"),
	}
	raw, err := encodeHeader(h)
	if err != nil {
		t.Fatalf("encodeHeader: %v", err)
	}
	decoded, err := decodeHeader(raw)
	if err != nil {
		t.Fatalf("decodeHeader: %v", err)
	}
	if !decoded.Platform || !bytes.Equal(decoded.PlatformSealed, h.PlatformSealed) {
		t.Fatal("platform fields did not round-trip")
	}
	if len(decoded.PlatformPCRs) != 3 || decoded.PlatformPCRs[2] != 23 {
		t.Fatalf("PCRs did not round-trip: %v", decoded.PlatformPCRs)
	}
	if !bytes.Equal(decoded.Canary, h.Canary) {
		t.Fatal("canary did not round-trip after the platform fields")
	}
}

func TestHasFlag(t *testing.T) {
	flags := EncryptRecordKeys | EncryptFSTreeContent
	if !HasFlag(flags, EncryptRecordKeys) || !HasFlag(flags, EncryptFSTreeContent) || !HasFlag(flags, EncryptRecordKeys|EncryptFSTreeContent) {
		t.Fatal("Has did not report set flags")
	}
	if HasFlag(flags, EncryptRecordValues) {
		t.Fatal("Has reported an unset flag")
	}
	if HasFlag(flags, EncryptRecordKeys|EncryptRecordValues) {
		t.Fatal("Has must require all requested bits")
	}
}

func TestKDFParametersAreCapped(t *testing.T) {
	tests := []struct {
		name    string
		time    uint32
		memory  uint32
		threads uint8
	}{
		{"time", MaxKDFTime + 1, FastKDFMemory, 1},
		{"memory", 1, MaxKDFMemory + 1, 1},
		{"threads", 1, 64 * MiB, MaxKDFThreads + 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateKDFParams(tt.time, tt.memory, tt.threads, ErrInvalidOptions)
			if !errors.Is(err, ErrInvalidOptions) {
				t.Fatalf("ValidateKDFParams() = %v, want ErrInvalidOptions", err)
			}
		})
	}
}

// TestLedgerAllIncludesSearch pins the appended ledger bit: it must follow
// LedgerObject so existing flag values are never renumbered.
func TestLedgerAllIncludesSearch(t *testing.T) {
	if LedgerSearch != LedgerObject<<1 {
		t.Fatalf("LedgerSearch = %#x, want the next bit after LedgerObject (%#x)", LedgerSearch, LedgerObject<<1)
	}
	if !HasFlag(LedgerMask(LedgerAll), LedgerSearch) {
		t.Fatal("LedgerMask(LedgerAll) must include LedgerSearch")
	}
	if LedgerSelection(LedgerMask(LedgerAll)) != LedgerAll {
		t.Fatal("LedgerSelection must map every bit back to LedgerAll")
	}
}
