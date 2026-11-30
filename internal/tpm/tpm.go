// Package tpm seals a 32-byte secret to the local TPM.
//
// It is the only package that talks to the TPM. The store keeps the sealed blob
// in its header and never sees the TPM directly: tempest uses the package to
// seal a fresh platform secret when the platform factor is enabled and to
// unseal it on every later open.
//
// The blob is bound to the TPM that produced it, because the TPM2_Load path
// recreates the storage primary key from that TPM's primary seed. That is
// deliberate: the sealed secret is a possession factor, and the recovery phrase
// recorded when the platform factor was enabled is the substitute when the TPM
// is replaced, cleared or unavailable.
//
// Access to the device is an OS policy decision, not a library one: the client
// is pure Go and needs no daemon and no root, but the caller does need
// read/write access to the device node (on Linux typically through the `tss`
// group or a udev rule).
package tpm

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"strings"
)

// Errors returned by the package.
var (
	// ErrUnavailable reports that no usable TPM device could be opened.
	ErrUnavailable = errors.New("tpm: platform device unavailable")

	// ErrCorruptBlob reports a sealed blob this package cannot parse.
	ErrCorruptBlob = errors.New("tpm: corrupt sealed blob")
)

const (
	// DefaultDevice is the kernel resource manager. It virtualises the single
	// hardware TPM for concurrent users and is the least-privilege path.
	DefaultDevice = "/dev/tpmrm0"

	// FallbackDevice is used when the resource manager is absent.
	FallbackDevice = "/dev/tpm0"

	// blobMagic identifies a tempest sealed-platform blob.
	blobMagic = "TSEAL1"

	// secretSize is the length of a platform secret.
	secretSize = 32
)

// Seal seals secret to the TPM and returns the blob to store off-TPM. pcrs is
// an optional PCR selection: an empty selection seals with no policy, so any
// boot can unseal it, and a non-empty one binds the blob to those registers.
func Seal(device string, secret []byte, pcrs []int) ([]byte, error) {
	if len(secret) != secretSize {
		return nil, fmt.Errorf("%w: platform secret must be %d bytes, got %d", ErrCorruptBlob, secretSize, len(secret))
	}
	rw, err := open(device)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rw.Close() }()
	return sealTo(rw, secret, pcrs)
}

// Unseal opens a blob produced by Seal and returns the sealed secret.
func Unseal(device string, sealed []byte) ([]byte, error) {
	rw, err := open(device)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rw.Close() }()
	return unsealFrom(rw, sealed)
}

// Available reports whether a TPM is reachable at device without sealing or
// unsealing anything. An empty device probes the default device and its
// fallback.
func Available(device string) bool {
	rw, err := open(device)
	if err != nil {
		return false
	}
	defer func() { _ = rw.Close() }()
	_, err = GetCapability{Capability: TPMCapTPMProperties, Property: uint32(TPMPTManufacturer), PropertyCount: 1}.Execute(rw)
	return err == nil
}

// open resolves the device list and returns the first TPM that answers.
func open(device string) (TPMCloser, error) {
	var candidates []string
	if device != "" {
		candidates = []string{device}
	} else {
		candidates = []string{DefaultDevice, FallbackDevice}
	}
	var failures []string
	for _, candidate := range candidates {
		if _, err := os.Stat(candidate); err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", candidate, err))
			continue
		}
		rw, err := OpenTPM(candidate)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", candidate, err))
			continue
		}
		return rw, nil
	}
	return nil, fmt.Errorf("%w: %s", ErrUnavailable, strings.Join(failures, "; "))
}

// sealTo seals secret under a storage primary key of rw.
func sealTo(rw TPM, secret []byte, pcrs []int) ([]byte, error) {
	selection, err := pcrSelection(pcrs)
	if err != nil {
		return nil, err
	}
	policy, err := pcrPolicyDigest(rw, selection)
	if err != nil {
		return nil, err
	}

	srk, flushSRK, err := createSRK(rw)
	if err != nil {
		return nil, err
	}
	defer flushSRK()

	create, err := Create{
		ParentHandle: srk,
		InSensitive: TPM2BSensitiveCreate{
			Sensitive: &TPMSSensitiveCreate{
				Data: NewTPMUSensitiveCreate(&TPM2BSensitiveData{Buffer: secret}),
			},
		},
		InPublic: New2B(sealTemplate(policy)),
	}.Execute(rw)
	if err != nil {
		return nil, fmt.Errorf("tpm: seal platform secret: %w", err)
	}

	blob := blob{
		PCRs:    append([]int(nil), pcrs...),
		Policy:  policy,
		Private: create.OutPrivate.Buffer,
		Public:  create.OutPublic.Bytes(),
	}
	return blob.encode()
}

// policyAuth carries a policy session as the authorization for one command,
// without an HMAC.
//
// A policy session authorizes a command with the policy folded into it, not with
// an auth value. This package's policySession computes an authorization HMAC over
// the empty key that results when the session is neither salted nor bound and the
// object has no auth value — and the trace of that exchange is accepted by the
// specification's formula while the TPM answers TPM_RC_BAD_AUTH (session 1) for
// it. What the TPM expects for such a session is an empty authorization, which is
// also what the legacy client and go-tpm-tools put on the wire for a PCR-policy
// unseal. So this wrapper sends the session handle and its attributes only, with
// no nonceCaller and no authorization, and takes the TPM's response authorization
// as it comes: the session authorizes this one command and is flushed afterwards,
// so there is no nonce of ours to carry forward.
type policyAuth struct {
	Session
}

// Authorize implements the Session interface.
func (s policyAuth) Authorize(TPMCC, []byte, []byte, []TPM2BName, int) (*TPMSAuthCommand, error) {
	return &TPMSAuthCommand{
		Handle:     s.Session.Handle(),
		Attributes: TPMASession{ContinueSession: true},
	}, nil
}

// Validate implements the Session interface.
func (policyAuth) Validate(TPMRC, TPMCC, []byte, []TPM2BName, int, *TPMSAuthResponse) error {
	return nil
}

// unsealFrom opens a blob under a storage primary key of rw.
func unsealFrom(rw TPM, sealed []byte) ([]byte, error) {
	b, err := decodeBlob(sealed)
	if err != nil {
		return nil, err
	}

	srk, flushSRK, err := createSRK(rw)
	if err != nil {
		return nil, err
	}
	defer flushSRK()

	loaded, err := Load{
		ParentHandle: srk,
		InPrivate:    TPM2BPrivate{Buffer: b.Private},
		InPublic:     BytesAs2B[TPMTPublic](b.Public),
	}.Execute(rw)
	if err != nil {
		return nil, fmt.Errorf("tpm: load sealed platform secret: %w", err)
	}
	defer func() {
		_, _ = FlushContext{FlushHandle: loaded.ObjectHandle}.Execute(rw)
	}()

	// The sealed object is authorized either with its auth value (empty, so an
	// empty password session) or with the PCR policy. The two are exclusive: the
	// handle carries one session, not both. Unseal takes its authorization from
	// the handle tagged "auth", so the policy session belongs in the AuthHandle
	// itself — passing it as an extra session instead leaves the handle's own
	// empty password session in place, the auth area then holds two sessions for
	// one authorized handle, and the TPM rejects the extra one as an inconsistent
	// session (TPM_RC_ATTRIBUTES, session 2).
	var item handle = NamedHandle{Handle: loaded.ObjectHandle, Name: nameOf(b.Public)}
	if len(b.PCRs) != 0 {
		selection, err := pcrSelection(b.PCRs)
		if err != nil {
			return nil, err
		}
		session, closeSession, err := PolicySession(rw, TPMAlgSHA256, 16)
		if err != nil {
			return nil, fmt.Errorf("tpm: open policy session: %w", err)
		}
		defer func() { _ = closeSession() }()
		// PolicyPCR takes the digest of the selected PCR values in PcrDigest, not
		// the policy digest; the object's AuthPolicy is what binds the seal to
		// that policy. Extending with the current values and then comparing the
		// resulting policy against the one the blob was sealed under is what
		// reports a changed PCR set here, rather than as an opaque unseal
		// failure later.
		if _, err := (PolicyPCR{
			PolicySession: session.Handle(),
			Pcrs:          selection,
		}).Execute(rw); err != nil {
			return nil, fmt.Errorf("tpm: platform PCR policy not satisfied: %w", err)
		}
		digest, err := PolicyGetDigest{PolicySession: session.Handle()}.Execute(rw)
		if err != nil {
			return nil, fmt.Errorf("tpm: read PCR policy digest: %w", err)
		}
		if !bytes.Equal(digest.PolicyDigest.Buffer, b.Policy) {
			return nil, fmt.Errorf("%w: platform PCRs changed since the secret was sealed", ErrCorruptBlob)
		}
		item = AuthHandle{Handle: loaded.ObjectHandle, Name: nameOf(b.Public), Auth: policyAuth{session}}
	}

	unsealed, err := UnsealCommand{ItemHandle: item}.Execute(rw)
	if err != nil {
		return nil, fmt.Errorf("tpm: unseal platform secret: %w", err)
	}
	secret := TPM2BSensitiveData(unsealed.OutData)
	if len(secret.Buffer) != secretSize {
		return nil, fmt.Errorf("%w: unsealed %d bytes, want %d", ErrCorruptBlob, len(secret.Buffer), secretSize)
	}
	return secret.Buffer, nil
}

// createSRK creates the storage primary key and returns it with a flush
// function. Every seal and unseal recreates it, so the sealed blob never
// depends on a persisted handle.
func createSRK(rw TPM) (NamedHandle, func(), error) {
	primary, err := CreatePrimary{
		PrimaryHandle: TPMRHOwner,
		InPublic:      New2B(ECCSRKTemplate),
	}.Execute(rw)
	if err != nil {
		return NamedHandle{}, nil, fmt.Errorf("tpm: create storage primary key: %w", err)
	}
	flush := func() {
		_, _ = FlushContext{FlushHandle: primary.ObjectHandle}.Execute(rw)
	}
	return NamedHandle{Handle: primary.ObjectHandle, Name: nameOf(primary.OutPublic.Bytes())}, flush, nil
}

// nameOf returns the TPM Name of an object: the nameAlg hash (SHA-256 for
// every template this package builds) of its public area.
func nameOf(public []byte) TPM2BName {
	sum := sha256.Sum256(public)
	return TPM2BName{Buffer: sum[:]}
}

// sealTemplate is the public area of the sealed object. A keyed-hash object
// with no signing scheme holds arbitrary data, and its policy is the PCR digest
// (empty when no PCRs are bound).
func sealTemplate(policy []byte) TPMTPublic {
	// How the object may be authorized follows from whether it has a policy, and
	// the two attributes are alternatives, not additions. Part 1, table "Role and
	// authorization": an object without a policy is authorized by its auth value,
	// so it needs UserWithAuth; an object with one is authorized by that policy,
	// so it needs AdminWithPolicy — and must not keep UserWithAuth, because this
	// object's auth value is empty and an empty password session would then
	// authorize TPM2_Unseal on any boot, making the PCR binding advisory. A policy
	// session on an object that only carries UserWithAuth is not an acceptable
	// authorization either; the TPM answers TPM_RC_BAD_AUTH (session 1) for it.
	attributes := TPMAObject{
		FixedTPM:    true,
		FixedParent: true,
		NoDA:        true,
	}
	if len(policy) == 0 {
		attributes.UserWithAuth = true
	} else {
		attributes.AdminWithPolicy = true
	}
	return TPMTPublic{
		Type:             TPMAlgKeyedHash,
		NameAlg:          TPMAlgSHA256,
		ObjectAttributes: attributes,
		AuthPolicy:       TPM2BDigest{Buffer: policy},
		Parameters: NewTPMUPublicParms(TPMAlgKeyedHash, &TPMSKeyedHashParms{
			Scheme: TPMTKeyedHashScheme{Scheme: TPMAlgNull},
		}),
		Unique: NewTPMUPublicID(TPMAlgKeyedHash, &TPM2BDigest{}),
	}
}

// pcrPolicyDigest computes the policy digest the given selection produces for
// the current PCR values. An empty selection yields an empty policy, which seals
// with no PCR requirement.
func pcrPolicyDigest(rw TPM, selection TPMLPCRSelection) ([]byte, error) {
	if len(selection.PCRSelections) == 0 {
		return nil, nil
	}
	// This runs in a real policy session, not a trial one, and with an empty
	// pcrDigest, so that the TPM itself computes the digest of the selected PCR
	// values and folds it. A trial session would fold whatever pcrDigest the
	// caller passed instead of computing one, so the policy it produced could
	// not be satisfied by a real session extending the same registers: the
	// seal would succeed and every unseal would then fail the policy check.
	// Letting the TPM compute both sides is what makes them agree, and it keeps
	// this package out of the business of reproducing the TPM's digest layout.
	session, closeSession, err := PolicySession(rw, TPMAlgSHA256, 16)
	if err != nil {
		return nil, fmt.Errorf("tpm: open policy session: %w", err)
	}
	defer func() { _ = closeSession() }()
	if _, err := (PolicyPCR{
		PolicySession: session.Handle(),
		Pcrs:          selection,
	}).Execute(rw); err != nil {
		return nil, fmt.Errorf("tpm: compute PCR policy: %w", err)
	}
	digest, err := PolicyGetDigest{PolicySession: session.Handle()}.Execute(rw)
	if err != nil {
		return nil, fmt.Errorf("tpm: read PCR policy digest: %w", err)
	}
	return digest.PolicyDigest.Buffer, nil
}

// pcrSelection builds the TPM PCR selection for a list of indices.
func pcrSelection(pcrs []int) (TPMLPCRSelection, error) {
	if len(pcrs) == 0 {
		return TPMLPCRSelection{}, nil
	}
	bitmap := make([]byte, 3) // PCR 0..23
	for _, pcr := range pcrs {
		if pcr < 0 || pcr > 23 {
			return TPMLPCRSelection{}, fmt.Errorf("%w: PCR %d out of range 0-23", ErrCorruptBlob, pcr)
		}
		bitmap[pcr/8] |= 1 << (pcr % 8)
	}
	return TPMLPCRSelection{
		PCRSelections: []TPMSPCRSelection{{
			Hash:      TPMAlgSHA256,
			PCRSelect: bitmap,
		}},
	}, nil
}

// blob is the self-describing container stored in the header. It carries the
// private and public halves TPM2_Load needs, plus the policy the object was
// sealed under so an unseal can satisfy it without a separate record.
type blob struct {
	PCRs    []int
	Policy  []byte
	Private []byte
	Public  []byte
}

// encode serializes the blob.
func (b blob) encode() ([]byte, error) {
	if len(b.PCRs) > 255 {
		return nil, fmt.Errorf("%w: too many PCRs", ErrCorruptBlob)
	}
	if len(b.Policy) > 0xffff || len(b.Private) > 0xffff || len(b.Public) > 0xffff {
		return nil, fmt.Errorf("%w: sealed blob field too long", ErrCorruptBlob)
	}
	out := make([]byte, 0, len(blobMagic)+1+len(b.PCRs)+2+len(b.Policy)+2+len(b.Private)+2+len(b.Public))
	out = append(out, blobMagic...)
	out = append(out, byte(len(b.PCRs)))
	for _, pcr := range b.PCRs {
		out = append(out, byte(int8(pcr)))
	}
	for _, field := range [][]byte{b.Policy, b.Private, b.Public} {
		var length [2]byte
		binary.BigEndian.PutUint16(length[:], uint16(len(field)))
		out = append(out, length[:]...)
		out = append(out, field...)
	}
	return out, nil
}

// decodeBlob parses a blob produced by encode.
func decodeBlob(raw []byte) (blob, error) {
	if len(raw) < len(blobMagic)+1 || string(raw[:len(blobMagic)]) != blobMagic {
		return blob{}, fmt.Errorf("%w: bad magic", ErrCorruptBlob)
	}
	off := len(blobMagic)
	count := int(raw[off])
	off++
	if off+count > len(raw) {
		return blob{}, fmt.Errorf("%w: truncated PCR list", ErrCorruptBlob)
	}
	var b blob
	if count > 0 {
		b.PCRs = make([]int, count)
		for i := 0; i < count; i++ {
			b.PCRs[i] = int(int8(raw[off+i]))
		}
		off += count
	}
	for i, dst := range []*[]byte{&b.Policy, &b.Private, &b.Public} {
		if off+2 > len(raw) {
			return blob{}, fmt.Errorf("%w: truncated field %d length", ErrCorruptBlob, i)
		}
		length := int(binary.BigEndian.Uint16(raw[off:]))
		off += 2
		if off+length > len(raw) {
			return blob{}, fmt.Errorf("%w: truncated field %d", ErrCorruptBlob, i)
		}
		*dst = append([]byte(nil), raw[off:off+length]...)
		off += length
	}
	if off != len(raw) {
		return blob{}, fmt.Errorf("%w: trailing bytes", ErrCorruptBlob)
	}
	if len(b.Private) == 0 || len(b.Public) == 0 {
		return blob{}, fmt.Errorf("%w: empty sealed object", ErrCorruptBlob)
	}
	return b, nil
}
