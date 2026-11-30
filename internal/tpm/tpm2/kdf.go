package tpm2

import (
	"crypto"
	"crypto/hmac"
	"encoding/binary"
)

// KDFa implements TPM 2.0's default key derivation function (TPM revision 2
// specification part 1, section 11.4.9.2): HMAC in counter mode over the label
// and the two optional contexts, truncated to bits.
func KDFa(h crypto.Hash, key []byte, label string, contextU, contextV []byte, bits int) []byte {
	hmacHash := hmac.New(h.New, key)

	var out []byte
	counter := uint32(0)
	for len(out)*8 < bits {
		counter++
		hmacHash.Reset()
		var word [4]byte
		binary.BigEndian.PutUint32(word[:], counter)
		hmacHash.Write(word[:])
		hmacHash.Write([]byte(label))
		hmacHash.Write([]byte{0})
		hmacHash.Write(contextU)
		hmacHash.Write(contextV)
		binary.BigEndian.PutUint32(word[:], uint32(bits))
		hmacHash.Write(word[:])
		out = hmacHash.Sum(out)
	}
	return out[:bits/8]
}

// KDFe implements TPM 2.0's ECDH key derivation function (TPM revision 2
// specification part 1, section 11.4.9.3): the hash of a counter, the shared
// point and the party info, truncated to bits.
func KDFe(h crypto.Hash, z []byte, use string, partyUInfo, partyVInfo []byte, bits int) []byte {
	newHash := h.New

	var out []byte
	counter := uint32(0)
	for len(out)*8 < bits {
		counter++
		hash := newHash()
		var word [4]byte
		binary.BigEndian.PutUint32(word[:], counter)
		hash.Write(word[:])
		hash.Write(z)
		hash.Write([]byte(use))
		hash.Write([]byte{0})
		hash.Write(partyUInfo)
		hash.Write(partyVInfo)
		binary.BigEndian.PutUint32(word[:], uint32(bits))
		hash.Write(word[:])
		out = hash.Sum(out)
	}
	return out[:bits/8]
}
