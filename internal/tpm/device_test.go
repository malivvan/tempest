package tpm

import (
	"bytes"
	"os"
	"testing"
)

// device returns a TPM device to exercise end to end. The test suite must run
// without hardware, so it skips unless a device is present: TEMPTEST_TPM_DEVICE
// names one explicitly, otherwise the default device and its fallback are
// probed. This is the closest substitute for the cgo simulator, which needs the
// Microsoft reference TPM plus OpenSSL headers and therefore cannot be a
// CI-wide dependency.
func device(t *testing.T) string {
	t.Helper()
	if env := os.Getenv("TEMPTEST_TPM_DEVICE"); env != "" {
		return env
	}
	for _, candidate := range []string{DefaultDevice, FallbackDevice} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	t.Skip("no TPM device available; set TEMPTEST_TPM_DEVICE to run this test")
	return ""
}

func TestSealUnsealOnDevice(t *testing.T) {
	dev := device(t)
	if !Available(dev) {
		t.Skipf("TPM at %s did not answer", dev)
	}
	secret := bytes.Repeat([]byte{0x42}, secretSize)

	for _, tc := range []struct {
		name string
		pcrs []int
	}{
		{"no PCR policy", nil},
		{"PCR bound", []int{16}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sealed, err := Seal(dev, secret, tc.pcrs)
			if err != nil {
				t.Fatalf("Seal: %v", err)
			}
			opened, err := Unseal(dev, sealed)
			if err != nil {
				t.Fatalf("Unseal: %v", err)
			}
			if !bytes.Equal(opened, secret) {
				t.Fatal("unsealed secret differs from the sealed one")
			}
		})
	}
}
