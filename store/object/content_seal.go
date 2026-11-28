package object

import (
	"bytes"
	"fmt"
)

// Object content that lives in a target is sealed before it leaves the store,
// exactly like the file-system store's content. The envelope is
// self-describing, so a value written before sealing existed still reads as the
// bytes the target received:
//
//	CENC | version(1) | nonce || ciphertext || tag
//
// The marker is what makes the transition possible without a store-wide flag:
// the store never has to know which objects were written before it sealed.
// It does not bump the store format, like the compression envelope.
const (
	contentEnvelopeMagic   = "CENC"
	contentEnvelopeVersion = 1
	contentEnvelopeHeader  = len(contentEnvelopeMagic) + 1
)

// sealedContent reports whether raw carries the content envelope.
func sealedContent(raw []byte) bool {
	return len(raw) >= contentEnvelopeHeader && bytes.Equal(raw[:len(contentEnvelopeMagic)], []byte(contentEnvelopeMagic))
}

// sealContentWith seals object content with enc. A store without a key cannot
// seal, and the bytes then reach the target exactly as the caller supplied
// them, which is what a plaintext store documents.
func sealContentWith(enc *encState, plain []byte) ([]byte, error) {
	if !enc.encrypted() {
		return plain, nil
	}
	sealed, err := enc.kc.Seal(plain)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, contentEnvelopeHeader+len(sealed))
	out = append(out, contentEnvelopeMagic...)
	out = append(out, contentEnvelopeVersion)
	return append(out, sealed...), nil
}

// openContentWith opens object content read from a target. Bytes without the
// envelope were written before the store sealed its content and are returned
// unchanged; an envelope this build cannot open fails closed.
func openContentWith(enc *encState, raw []byte) ([]byte, error) {
	if !sealedContent(raw) {
		return raw, nil
	}
	version := raw[len(contentEnvelopeMagic)]
	if version != contentEnvelopeVersion {
		return nil, fmt.Errorf("%w: object content envelope version %d", ErrWrongMode, version)
	}
	if !enc.encrypted() {
		return nil, fmt.Errorf("%w: object content is sealed but the store has no key", ErrWrongMode)
	}
	return enc.kc.Open(raw[contentEnvelopeHeader:])
}

// sealContent seals object content with the store's current key.
func (s *Store) sealContent(plain []byte) ([]byte, error) {
	return sealContentWith(s.encState(), plain)
}

// openContent opens object content read from a target with the store's current
// key.
func (s *Store) openContent(raw []byte) ([]byte, error) {
	return openContentWith(s.encState(), raw)
}
