package events

import (
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"time"

	bolt "go.etcd.io/bbolt"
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

// encodeFrame lays out crc(4) | at(8) | kindLen(2) | kind | keyLen(2) | key |
// payload. The CRC covers the payload, so a plaintext store still detects a torn
// or edited frame.
func encodeFrame(at time.Time, kind, key string, payload []byte) []byte {
	if len(kind) > 0xffff {
		kind = kind[:0xffff]
	}
	if len(key) > 0xffff {
		key = key[:0xffff]
	}
	buf := make([]byte, frameFixedSize+len(kind)+len(key)+len(payload))
	binary.BigEndian.PutUint32(buf[0:], crc32.ChecksumIEEE(payload))
	binary.BigEndian.PutUint64(buf[4:], uint64(at.UnixNano()))
	binary.BigEndian.PutUint16(buf[12:], uint16(len(kind)))
	off := 14
	copy(buf[off:], kind)
	off += len(kind)
	binary.BigEndian.PutUint16(buf[off:], uint16(len(key)))
	off += 2
	copy(buf[off:], key)
	off += len(key)
	copy(buf[off:], payload)
	return buf
}

// decodeEntry opens and parses one stored frame.
func (s *Store) decodeEntry(seq uint64, raw []byte) (Entry, error) {
	plain, err := s.open(raw)
	if err != nil {
		return Entry{}, err
	}
	if len(plain) < frameFixedSize {
		return Entry{}, fmt.Errorf("%w: sequence %d is truncated", ErrCorrupt, seq)
	}
	want := binary.BigEndian.Uint32(plain[0:])
	at := int64(binary.BigEndian.Uint64(plain[4:]))
	kindLen := int(binary.BigEndian.Uint16(plain[12:]))
	off := 14
	if off+kindLen+2 > len(plain) {
		return Entry{}, fmt.Errorf("%w: sequence %d has a bad header", ErrCorrupt, seq)
	}
	kind := string(plain[off : off+kindLen])
	off += kindLen
	keyLen := int(binary.BigEndian.Uint16(plain[off:]))
	off += 2
	if off+keyLen > len(plain) {
		return Entry{}, fmt.Errorf("%w: sequence %d has a bad header", ErrCorrupt, seq)
	}
	key := string(plain[off : off+keyLen])
	off += keyLen
	payload := plain[off:]
	if got := crc32.ChecksumIEEE(payload); got != want {
		return Entry{}, fmt.Errorf("%w: sequence %d checksum %#x, want %#x", ErrCorrupt, seq, got, want)
	}
	return Entry{
		Seq:     seq,
		At:      time.Unix(0, at).UTC(),
		Kind:    kind,
		Key:     key,
		Payload: append([]byte(nil), payload...),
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
