package fstree

import (
	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"

	binco2 "github.com/malivvan/tempest/internal/binco"
)

// snapshotManifestBinco serializes one durable snapshot manifest. The type stays
// unexported, so the codec is hand-written; it has no maps and the timestamps
// are already Unix nanoseconds.
var snapshotManifestBinco binco.Serializer[snapshotManifest] = snapshotManifestCodec{}

type snapshotManifestCodec struct{}

func (snapshotManifestCodec) Size(v snapshotManifest) int {
	return varint.Int.Size(v.Version) + values.String.Size(v.ID) + values.String.Size(v.Name) +
		values.String.Size(v.From) + varint.Int64.Size(v.CreatedAt) + varint.Int64.Size(v.ExpiresAt) +
		varint.Int.Size(v.Inodes) + varint.Int.Size(v.Chunks)
}

func (snapshotManifestCodec) Marshal(v snapshotManifest, bs []byte) int {
	n := varint.Int.Marshal(v.Version, bs)
	n += values.String.Marshal(v.ID, bs[n:])
	n += values.String.Marshal(v.Name, bs[n:])
	n += values.String.Marshal(v.From, bs[n:])
	n += varint.Int64.Marshal(v.CreatedAt, bs[n:])
	n += varint.Int64.Marshal(v.ExpiresAt, bs[n:])
	n += varint.Int.Marshal(v.Inodes, bs[n:])
	n += varint.Int.Marshal(v.Chunks, bs[n:])
	return n
}

func (snapshotManifestCodec) Unmarshal(bs []byte) (v snapshotManifest, n int, err error) {
	var n1 int
	if v.Version, n1, err = varint.Int.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.ID, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Name, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.From, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.CreatedAt, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.ExpiresAt, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Inodes, n1, err = varint.Int.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Chunks, n1, err = varint.Int.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	return v, n, nil
}

func (c snapshotManifestCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

func encodeSnapshotManifest(m snapshotManifest) ([]byte, error) {
	return binco2.Encode(snapshotManifestBinco, m)
}

func decodeSnapshotManifest(raw []byte, m *snapshotManifest) error {
	return binco2.DecodeInto(snapshotManifestBinco, raw, m)
}
