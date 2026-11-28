//go:build loong64 && gc && !purego

package crypto

import "github.com/malivvan/tempest/internal/crypto/blake2b"

// init pushes the detected LoongArch features into the BLAKE2b implementation.
func init() {
	blake2b.SetLSX(Loong64.HasLSX)
}
