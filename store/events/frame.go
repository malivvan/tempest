package events

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"time"

	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"
	bolt "go.etcd.io/bbolt"

	binco2 "github.com/malivvan/tempest/internal/binco"
)

// canaryPlaintext is sealed with the event-store key so a wrong key or a wrong
// mode fails the open instead of returning undecryptable frames.
const canaryPlaintext = "tempest/events/v1/canary"

// isEntryKey reports whether a bucket key addresses an entry frame rather than a
// metadata record.
func isEntryKey(k []byte) bool {
	return len(k) == 9 && k[0] == entryPrefix
}

// seqKey encodes a sequence number as its bucket key. The prefix separates entry
// keys from metadata keys; big-endian keeps the cursor in append order.
func seqKey(seq uint64) []byte {
	buf := make([]byte, 9)
	buf[0] = entryPrefix
	binary.BigEndian.PutUint64(buf[1:], seq)
	return buf
}

// readUint reads a big-endian uint64 metadata value; a missing key reads as 0.
func readUint(b *bolt.Bucket, key string) (uint64, error) {
	raw := b.Get([]byte(key))
	if raw == nil {
		return 0, nil
	}
	if len(raw) != 8 {
		return 0, fmt.Errorf("%w: metadata %q is %d bytes", ErrCorrupt, key, len(raw))
	}
	return binary.BigEndian.Uint64(raw), nil
}

// writeUint writes a big-endian uint64 metadata value.
func writeUint(b *bolt.Bucket, key string, value uint64) error {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], value)
	return b.Put([]byte(key), buf[:])
}

// entryFrame is the binco body of one stored entry.
type entryFrame struct {
	At      int64
	Kind    string
	Key     string
	Payload []byte
}

// entryFrameBinco serializes one entry frame body. It is hand-written because
// the frame is unexported and small.
var entryFrameBinco binco.Serializer[entryFrame] = entryFrameCodec{}

type entryFrameCodec struct{}

func (entryFrameCodec) Size(v entryFrame) int {
	return varint.Int64.Size(v.At) + values.String.Size(v.Kind) + values.String.Size(v.Key) +
		values.ByteSlice.Size(v.Payload)
}

func (entryFrameCodec) Marshal(v entryFrame, bs []byte) int {
	n := varint.Int64.Marshal(v.At, bs)
	n += values.String.Marshal(v.Kind, bs[n:])
	n += values.String.Marshal(v.Key, bs[n:])
	n += values.ByteSlice.Marshal(v.Payload, bs[n:])
	return n
}

func (entryFrameCodec) Unmarshal(bs []byte) (v entryFrame, n int, err error) {
	var n1 int
	if v.At, n1, err = varint.Int64.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Kind, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Key, n1, err = values.String.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	if v.Payload, n1, err = values.ByteSlice.Unmarshal(bs[n:]); err != nil {
		return v, n, err
	}
	n += n1
	return v, n, nil
}

func (c entryFrameCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// encodeFrame lays out crc(4) | binco(entryFrame). The CRC covers the encoded
// body, so a plaintext store still detects a torn or edited frame.
func encodeFrame(at time.Time, kind, key string, payload []byte) []byte {
	body, err := binco2.Encode(entryFrameBinco, entryFrame{
		At:      at.UnixNano(),
		Kind:    kind,
		Key:     key,
		Payload: payload,
	})
	if err != nil {
		// binco.Encode cannot fail for this codec; a panic here is a bug.
		panic(err)
	}
	buf := make([]byte, frameCRCSize+len(body))
	binary.BigEndian.PutUint32(buf[:frameCRCSize], crc32.ChecksumIEEE(body))
	copy(buf[frameCRCSize:], body)
	return buf
}

// decodeEntry opens and parses one stored frame.
func (s *Store) decodeEntry(seq uint64, raw []byte) (Entry, error) {
	plain, err := s.open(raw)
	if err != nil {
		return Entry{}, err
	}
	if len(plain) < frameCRCSize {
		return Entry{}, fmt.Errorf("%w: sequence %d is truncated", ErrCorrupt, seq)
	}
	want := binary.BigEndian.Uint32(plain[:frameCRCSize])
	body := plain[frameCRCSize:]
	if got := crc32.ChecksumIEEE(body); got != want {
		return Entry{}, fmt.Errorf("%w: sequence %d checksum %#x, want %#x", ErrCorrupt, seq, got, want)
	}
	frame, err := binco2.Decode(entryFrameBinco, body)
	if err != nil {
		return Entry{}, fmt.Errorf("%w: sequence %d: %v", ErrCorrupt, seq, err)
	}
	return Entry{
		Seq:     seq,
		At:      time.Unix(0, frame.At).UTC(),
		Kind:    frame.Kind,
		Key:     frame.Key,
		Payload: frame.Payload,
	}, nil
}

// checkMeta validates, or on a fresh log writes, the version, mode and canary.
func (s *Store) checkMeta(b *bolt.Bucket, readOnly bool) error {
	raw := b.Get([]byte(versionKey))
	switch {
	case raw == nil && readOnly:
		return fmt.Errorf("%w: missing version record", ErrIncompatibleVersion)
	case raw == nil:
		var buf [8]byte
		binary.BigEndian.PutUint64(buf[:], FormatVersion)
		if err := b.Put([]byte(versionKey), buf[:]); err != nil {
			return err
		}
	default:
		if len(raw) != 8 {
			return fmt.Errorf("%w: malformed version record", ErrIncompatibleVersion)
		}
		if got := binary.BigEndian.Uint64(raw); got != FormatVersion {
			return fmt.Errorf("%w: log format %d, this build supports %d", ErrIncompatibleVersion, got, FormatVersion)
		}
	}

	want := byte(0)
	if s.enc.encrypted() {
		want = modeEncrypted
	}
	mode := b.Get([]byte(modeKey))
	switch {
	case mode == nil && readOnly:
		return ErrWrongMode
	case mode == nil:
		if err := b.Put([]byte(modeKey), []byte{want}); err != nil {
			return err
		}
	case len(mode) != 1:
		return fmt.Errorf("%w: malformed mode record", ErrWrongMode)
	case mode[0] != want:
		return fmt.Errorf("%w: stored mode %#x, configured %#x", ErrWrongMode, mode[0], want)
	}

	if !s.enc.encrypted() {
		return nil
	}
	sealed := b.Get([]byte(canaryKey))
	if sealed == nil {
		if readOnly {
			return ErrInvalidKey
		}
		value, err := s.seal([]byte(canaryPlaintext))
		if err != nil {
			return err
		}
		return b.Put([]byte(canaryKey), value)
	}
	plain, err := s.open(sealed)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidKey, err)
	}
	if string(plain) != canaryPlaintext {
		return fmt.Errorf("%w: canary mismatch", ErrInvalidKey)
	}
	return nil
}
