package fstree

import (
	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"
)

// chunkHashesBinco encodes an ordered content-hash list. Each hash is a
// fixed-width 32-byte array, so the list stays compact; the count is a varint.
var chunkHashesBinco = values.NewSliceSerializer(
	values.NewArraySerializer[[32]byte, byte](varint.Byte, nil),
	nil,
)

func encodeChunkHashes(hashes [][32]byte) []byte {
	return binco.Encode(chunkHashesBinco, hashes)
}

func decodeChunkHashes(plain []byte) ([][32]byte, error) {
	return binco.DecodeExact(chunkHashesBinco, plain)
}
