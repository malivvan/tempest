//go:build amd64 && gc && !purego

package crypto

import "github.com/malivvan/tempest/internal/crypto/blake2b"

// init pushes the detected x86 features into the BLAKE2b implementation, which
// cannot read them itself without importing this package.
func init() {
	blake2b.SetCPUFeatures(X86.HasAVX, X86.HasAVX2, X86.HasSSE41)
}
