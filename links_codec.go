package tempest

import (
	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
)

// persistedLinkBinco serializes one registered forget link. The record is
// unexported and has only strings, so the codec is hand-written.
var persistedLinkBinco binco.Serializer[persistedLink] = persistedLinkCodec{}

type persistedLinkCodec struct{}

func (persistedLinkCodec) Size(v persistedLink) int {
	return values.String.Size(v.Store) + values.String.Size(v.IDField) + values.String.Size(v.Name) +
		values.String.Size(v.Bucket) + values.String.Size(v.Prefix)
}

func (persistedLinkCodec) Marshal(v persistedLink, bs []byte) int {
	n := values.String.Marshal(v.Store, bs)
	n += values.String.Marshal(v.IDField, bs[n:])
	n += values.String.Marshal(v.Name, bs[n:])
	n += values.String.Marshal(v.Bucket, bs[n:])
	n += values.String.Marshal(v.Prefix, bs[n:])
	return n
}

func (persistedLinkCodec) Unmarshal(bs []byte) (v persistedLink, n int, err error) {
	var n1 int
	if v.Store, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.IDField, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Name, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Bucket, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Prefix, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	return v, n, nil
}

func (c persistedLinkCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}
