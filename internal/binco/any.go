package binco

import (
	"fmt"

	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"
)

// Dynamic value tags. They are part of the persisted form: a tag is never
// reused or renumbered.
const (
	tagNull   byte = 0
	tagBool   byte = 1
	tagInt    byte = 2
	tagFloat  byte = 3
	tagString byte = 4
	tagBytes  byte = 5
	tagArray  byte = 6
	tagObject byte = 7
)

// AnyBinco is the serializer for the dynamic-value union. It is hand-written
// rather than generated because the union is recursive: an AnyArray holds
// []Any and an AnyObject holds Any values, which a generated serializer cannot
// refer to before the interface codec exists.
//
// The encoding is deterministic: object pairs are written in the order the
// value holds them, and From/NewObject keep that order sorted by key.
var AnyBinco binco.Serializer[Any] = anyCodec{}

type anyCodec struct{}

func (anyCodec) Marshal(v Any, bs []byte) (n int) {
	bs[0] = anyTag(v)
	n = 1
	switch val := v.(type) {
	case AnyNull, nil:
		return n
	case AnyBool:
		bs[n] = 0
		if val.V {
			bs[n] = 1
		}
		return n + 1
	case AnyInt:
		return n + varint.Int64.Marshal(val.V, bs[n:])
	case AnyFloat:
		return n + varint.Float64.Marshal(val.V, bs[n:])
	case AnyString:
		return n + values.String.Marshal(val.V, bs[n:])
	case AnyBytes:
		return n + values.ByteSlice.Marshal(val.V, bs[n:])
	case AnyArray:
		n += varint.PositiveInt64.Marshal(int64(len(val.V)), bs[n:])
		for _, item := range val.V {
			n += anyCodec{}.Marshal(item, bs[n:])
		}
		return n
	case AnyObject:
		n += varint.PositiveInt64.Marshal(int64(len(val.V)), bs[n:])
		for _, pair := range val.V {
			n += values.String.Marshal(pair.Key, bs[n:])
			n += anyCodec{}.Marshal(pair.Value, bs[n:])
		}
		return n
	default:
		panic(fmt.Sprintf(binco.ErrorPrefix+"unexpected dynamic type %T", v))
	}
}

func (anyCodec) Unmarshal(bs []byte) (v Any, n int, err error) {
	if len(bs) == 0 {
		return nil, 0, binco.ErrTruncated
	}
	tag := bs[0]
	n = 1
	switch tag {
	case tagNull:
		return AnyNull{}, n, nil
	case tagBool:
		if n >= len(bs) {
			return nil, 0, binco.ErrTruncated
		}
		switch bs[n] {
		case 0:
			return AnyBool{}, n + 1, nil
		case 1:
			return AnyBool{V: true}, n + 1, nil
		default:
			return nil, 0, binco.ErrWrongFormat
		}
	case tagInt:
		num, n1, err := varint.Int64.Unmarshal(bs[n:])
		if err != nil {
			return nil, 0, err
		}
		return AnyInt{V: num}, n + n1, nil
	case tagFloat:
		num, n1, err := varint.Float64.Unmarshal(bs[n:])
		if err != nil {
			return nil, 0, err
		}
		return AnyFloat{V: num}, n + n1, nil
	case tagString:
		s, n1, err := values.String.Unmarshal(bs[n:])
		if err != nil {
			return nil, 0, err
		}
		return AnyString{V: s}, n + n1, nil
	case tagBytes:
		b, n1, err := values.ByteSlice.Unmarshal(bs[n:])
		if err != nil {
			return nil, 0, err
		}
		return AnyBytes{V: b}, n + n1, nil
	case tagArray:
		count, n1, err := varint.PositiveInt64.Unmarshal(bs[n:])
		if err != nil {
			return nil, 0, err
		}
		n += n1
		if err := binco.CheckLengthElem(bs, n, int(count), 1); err != nil {
			return nil, 0, err
		}
		items := make([]Any, 0, int(count))
		for i := int64(0); i < count; i++ {
			item, n1, err := anyCodec{}.Unmarshal(bs[n:])
			if err != nil {
				return nil, 0, err
			}
			n += n1
			items = append(items, item)
		}
		return AnyArray{V: items}, n, nil
	case tagObject:
		count, n1, err := varint.PositiveInt64.Unmarshal(bs[n:])
		if err != nil {
			return nil, 0, err
		}
		n += n1
		if err := binco.CheckLengthElem(bs, n, int(count), 2); err != nil {
			return nil, 0, err
		}
		pairs := make([]AnyPair, 0, int(count))
		for i := int64(0); i < count; i++ {
			key, n1, err := values.String.Unmarshal(bs[n:])
			if err != nil {
				return nil, 0, err
			}
			n += n1
			item, n1, err := anyCodec{}.Unmarshal(bs[n:])
			if err != nil {
				return nil, 0, err
			}
			n += n1
			pairs = append(pairs, AnyPair{Key: key, Value: item})
		}
		return AnyObject{V: pairs}, n, nil
	default:
		return nil, 0, binco.ErrWrongFormat
	}
}

func (anyCodec) Size(v Any) (size int) {
	size = 1
	switch val := v.(type) {
	case AnyNull, nil:
		return size
	case AnyBool:
		return size + 1
	case AnyInt:
		return size + varint.Int64.Size(val.V)
	case AnyFloat:
		return size + varint.Float64.Size(val.V)
	case AnyString:
		return size + values.String.Size(val.V)
	case AnyBytes:
		return size + values.ByteSlice.Size(val.V)
	case AnyArray:
		size += varint.PositiveInt64.Size(int64(len(val.V)))
		for _, item := range val.V {
			size += anyCodec{}.Size(item)
		}
		return size
	case AnyObject:
		size += varint.PositiveInt64.Size(int64(len(val.V)))
		for _, pair := range val.V {
			size += values.String.Size(pair.Key)
			size += anyCodec{}.Size(pair.Value)
		}
		return size
	default:
		panic(fmt.Sprintf(binco.ErrorPrefix+"unexpected dynamic type %T", v))
	}
}

func (anyCodec) Skip(bs []byte) (n int, err error) {
	_, n, err = anyCodec{}.Unmarshal(bs)
	return n, err
}

func anyTag(v Any) byte {
	switch v.(type) {
	case nil, AnyNull:
		return tagNull
	case AnyBool:
		return tagBool
	case AnyInt:
		return tagInt
	case AnyFloat:
		return tagFloat
	case AnyString:
		return tagString
	case AnyBytes:
		return tagBytes
	case AnyArray:
		return tagArray
	case AnyObject:
		return tagObject
	default:
		panic(fmt.Sprintf(binco.ErrorPrefix+"unexpected dynamic type %T", v))
	}
}
