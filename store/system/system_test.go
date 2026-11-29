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
		flags   uint16
		wantErr bool
	}{
		{name: "default", time: DefaultKDFTime, memory: DefaultKDFMemory, threads: DefaultKDFThreads, flags: EncryptAll},
		{name: "zero time", memory: DefaultKDFMemory, threads: 1, wantErr: true},
		{name: "zero memory", time: 1, threads: 1, wantErr: true},
		{name: "zero threads", time: 1, memory: DefaultKDFMemory, wantErr: true},
		{name: "memory below 8*threads", time: 1, memory: 8, threads: 2, wantErr: true},
		{name: "unknown flag", time: 1, memory: 64, threads: 1, flags: uint16(1) << 15, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateKDFParams(tt.time, tt.memory, tt.threads, tt.flags, ErrInvalidOptions)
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

func TestDeriveSeed(t *testing.T) {
	salt := []byte("0123456789abcdef")
	first := DeriveSeed([]byte("password"), salt, FastKDFTime, FastKDFMemory, FastKDFThreads)
	if len(first) != KeySize {
		t.Fatalf("seed length = %d, want %d", len(first), KeySize)
	}
	again := DeriveSeed([]byte("password"), salt, FastKDFTime, FastKDFMemory, FastKDFThreads)
	if !bytes.Equal(first, again) {
		t.Fatal("deriveSeed is not deterministic")
	}
	if bytes.Equal(first, DeriveSeed([]byte("other"), salt, FastKDFTime, FastKDFMemory, FastKDFThreads)) {
		t.Fatal("different passwords produced the same seed")
	}
	if bytes.Equal(first, DeriveSeed([]byte("password"), []byte("fedcba9876543210"), FastKDFTime, FastKDFMemory, FastKDFThreads)) {
		t.Fatal("different salts produced the same seed")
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
			err := ValidateKDFParams(tt.time, tt.memory, tt.threads, EncryptAll, ErrInvalidOptions)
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
	if LedgerAll&LedgerSearch == 0 {
		t.Fatal("LedgerAll must include LedgerSearch")
	}
}
