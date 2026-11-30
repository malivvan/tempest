package object

import (
	"math"
	"time"

	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"

	binco2 "github.com/malivvan/tempest/internal/binco"
)

// The object record codecs are hand-written: the record carries a metadata map
// that must be encoded in sorted order, and a zero time.Time has to round-trip
// exactly, which the binco time codecs cannot represent in nanoseconds.
const zeroTime = math.MinInt64

func encodeTime(t time.Time) int64 {
	if t.IsZero() {
		return zeroTime
	}
	return t.UnixNano()
}

func decodeTime(n int64) time.Time {
	if n == zeroTime {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

var (
	objectStrings = binco2.NilEmptySlice(values.NewSliceSerializer(values.String, nil))
	objectMeta    = binco2.SortedStringMap(values.String)
)

// recordBinco serializes one persisted object record.
var recordBinco binco.Serializer[record] = recordCodec{}

type recordCodec struct{}

func (recordCodec) Size(v record) int {
	return values.String.Size(v.SHA256) + varint.Int64.Size(v.Size) + values.ByteSlice.Size(v.Data) +
		values.String.Size(v.ContentType) + objectMeta.Size(v.Metadata) + varint.Int64.Size(encodeTime(v.CreatedAt)) +
		varint.Int.Size(v.ChunkSize) + objectStrings.Size(v.Chunks) + values.String.Size(v.Content) +
		values.String.Size(v.Tenant) + values.String.Size(v.Subject) + values.String.Size(v.Visible)
}

func (recordCodec) Marshal(v record, bs []byte) int {
	n := values.String.Marshal(v.SHA256, bs)
	n += varint.Int64.Marshal(v.Size, bs[n:])
	n += values.ByteSlice.Marshal(v.Data, bs[n:])
	n += values.String.Marshal(v.ContentType, bs[n:])
	n += objectMeta.Marshal(v.Metadata, bs[n:])
	n += varint.Int64.Marshal(encodeTime(v.CreatedAt), bs[n:])
	n += varint.Int.Marshal(v.ChunkSize, bs[n:])
	n += objectStrings.Marshal(v.Chunks, bs[n:])
	n += values.String.Marshal(v.Content, bs[n:])
	n += values.String.Marshal(v.Tenant, bs[n:])
	n += values.String.Marshal(v.Subject, bs[n:])
	n += values.String.Marshal(v.Visible, bs[n:])
	return n
}

func (recordCodec) Unmarshal(bs []byte) (v record, n int, err error) {
	var n1 int
	if v.SHA256, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Size, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Data, n1, err = values.ByteSlice.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.ContentType, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Metadata, n1, err = objectMeta.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	var created int64
	if created, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	v.CreatedAt = decodeTime(created)
	if v.ChunkSize, n1, err = varint.Int.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Chunks, n1, err = objectStrings.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Content, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Tenant, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Subject, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Visible, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	return v, n, nil
}

func (c recordCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// targetRecordBinco serializes one credential-free content target.
var targetRecordBinco binco.Serializer[targetRecord] = targetRecordCodec{}

type targetRecordCodec struct{}

func (targetRecordCodec) Size(v targetRecord) int {
	return values.String.Size(string(v.Kind)) + values.String.Size(v.Root) + varint.Uint32.Size(v.Perm) +
		values.String.Size(v.Bucket) + values.String.Size(v.Region) + values.String.Size(v.Endpoint) +
		values.String.Size(v.Prefix) + 1 + values.String.Size(v.BaseURL) + varint.Int64.Size(v.TimeoutNanos)
}

func (targetRecordCodec) Marshal(v targetRecord, bs []byte) int {
	n := values.String.Marshal(string(v.Kind), bs)
	n += values.String.Marshal(v.Root, bs[n:])
	n += varint.Uint32.Marshal(v.Perm, bs[n:])
	n += values.String.Marshal(v.Bucket, bs[n:])
	n += values.String.Marshal(v.Region, bs[n:])
	n += values.String.Marshal(v.Endpoint, bs[n:])
	n += values.String.Marshal(v.Prefix, bs[n:])
	if v.UsePathStyle {
		bs[n] = 1
	} else {
		bs[n] = 0
	}
	n++
	n += values.String.Marshal(v.BaseURL, bs[n:])
	n += varint.Int64.Marshal(v.TimeoutNanos, bs[n:])
	return n
}

func (targetRecordCodec) Unmarshal(bs []byte) (v targetRecord, n int, err error) {
	var n1 int
	var kind string
	if kind, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	v.Kind = ContentKind(kind)
	if v.Root, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Perm, n1, err = varint.Uint32.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Bucket, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Region, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Endpoint, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Prefix, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if n >= len(bs) {
		return v, n, binco.ErrTruncated
	}
	v.UsePathStyle = bs[n] == 1
	n++
	if v.BaseURL, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.TimeoutNanos, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	return v, n, nil
}

func (c targetRecordCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// targetRecordsBinco serializes the persisted target list.
var targetRecordsBinco = binco2.NilEmptySlice(values.NewSliceSerializer(targetRecordBinco, nil))

// encodeRecord encodes an object record.
func encodeRecord(rec record) ([]byte, error) {
	return binco2.Encode(recordBinco, rec)
}

// decodeRecord decodes an object record.
func decodeRecord(raw []byte, dest *record) error {
	return binco2.DecodeInto(recordBinco, raw, dest)
}
