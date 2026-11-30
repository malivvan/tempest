package tpm

import (
	"bytes"
	"errors"
	"testing"
)

func TestBlobRoundTrip(t *testing.T) {
	want := blob{
		PCRs:    []int{0, 7, 23},
		Policy:  []byte("policy"),
		Private: []byte("private-half"),
		Public:  []byte("public-half"),
	}
	raw, err := want.encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	got, err := decodeBlob(raw)
	if err != nil {
		t.Fatalf("decodeBlob: %v", err)
	}
	if len(got.PCRs) != 3 || got.PCRs[0] != 0 || got.PCRs[1] != 7 || got.PCRs[2] != 23 {
		t.Fatalf("PCRs = %v", got.PCRs)
	}
	if !bytes.Equal(got.Policy, want.Policy) || !bytes.Equal(got.Private, want.Private) || !bytes.Equal(got.Public, want.Public) {
		t.Fatal("blob fields did not round-trip")
	}
}

func TestDecodeBlobRejectsCorruption(t *testing.T) {
	good, err := blob{Private: []byte("p"), Public: []byte("q")}.encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	tests := []struct {
		name string
		raw  []byte
	}{
		{"empty", nil},
		{"bad magic", []byte("NOPE")},
		{"truncated", good[:len(good)-1]},
		{"trailing bytes", append(append([]byte(nil), good...), 0)},
		{"no sealed object", mustEncode(t, blob{})},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := decodeBlob(tt.raw); !errors.Is(err, ErrCorruptBlob) {
				t.Fatalf("decodeBlob() = %v, want ErrCorruptBlob", err)
			}
		})
	}
}

func mustEncode(t *testing.T, b blob) []byte {
	t.Helper()
	raw, err := b.encode()
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return raw
}

func TestPCRSelectionBitmap(t *testing.T) {
	selection, err := pcrSelection([]int{0, 7, 8, 23})
	if err != nil {
		t.Fatalf("pcrSelection: %v", err)
	}
	if len(selection.PCRSelections) != 1 {
		t.Fatalf("selections = %d, want 1", len(selection.PCRSelections))
	}
	sel := selection.PCRSelections[0]
	// PCR 0 -> byte 0 bit 0, PCR 7 -> byte 0 bit 7, PCR 8 -> byte 1 bit 0,
	// PCR 23 -> byte 2 bit 7.
	want := []byte{0x81, 0x01, 0x80}
	if !bytes.Equal(sel.PCRSelect, want) {
		t.Fatalf("bitmap = %x, want %x", sel.PCRSelect, want)
	}

	// An empty selection means "no PCR policy", not a zero-bit selection.
	empty, err := pcrSelection(nil)
	if err != nil {
		t.Fatalf("pcrSelection(nil): %v", err)
	}
	if len(empty.PCRSelections) != 0 {
		t.Fatalf("empty selection = %+v", empty)
	}

	for _, pcr := range []int{-1, 24} {
		if _, err := pcrSelection([]int{pcr}); err == nil {
			t.Fatalf("pcrSelection accepted PCR %d", pcr)
		}
	}
}

func TestSealRejectsWrongSecretLength(t *testing.T) {
	if _, err := Seal("", make([]byte, 16), nil); err == nil {
		t.Fatal("Seal accepted a 16-byte secret")
	}
}

func TestAvailableRejectsMissingDevice(t *testing.T) {
	if Available("/nonexistent/tempest-tpm") {
		t.Fatal("Available reported a TPM at a missing device")
	}
}

func TestSealReportsUnavailable(t *testing.T) {
	_, err := Seal("/nonexistent/tempest-tpm", make([]byte, secretSize), nil)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Seal() = %v, want ErrUnavailable", err)
	}
	_, err = Unseal("/nonexistent/tempest-tpm", []byte("blob"))
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("Unseal() = %v, want ErrUnavailable", err)
	}
}

// TestSealTemplateAttributes pins the object shape a sealed secret is created
// with: a keyed-hash object, not a signing key, with no dictionary-attack
// protection because the secret is random.
func TestSealTemplateAttributes(t *testing.T) {
	policy := []byte{1, 2, 3}
	tmpl := sealTemplate(policy)
	if !tmpl.ObjectAttributes.FixedTPM || !tmpl.ObjectAttributes.FixedParent {
		t.Fatal("sealed object must be fixed to the TPM and its parent")
	}
	if !bytes.Equal(tmpl.AuthPolicy.Buffer, policy) {
		t.Fatal("sealed template did not carry the PCR policy")
	}
}

// TestSealTemplateAuthorization pins which authorization a sealed object accepts,
// because the two are exclusive and the wrong one is not caught on a machine
// without a TPM. A policy-bound object must be authorized by its policy alone: it
// has an empty auth value, so leaving UserWithAuth set would let an empty password
// session unseal it on any boot and make the PCR binding advisory, and a policy
// session would be refused with TPM_RC_BAD_AUTH. An object sealed without a policy
// has nothing else to go on, so it needs UserWithAuth.
func TestSealTemplateAuthorization(t *testing.T) {
	bound := sealTemplate([]byte{1, 2, 3}).ObjectAttributes
	if !bound.AdminWithPolicy {
		t.Fatal("policy-bound sealed object must be authorized by its policy")
	}
	if bound.UserWithAuth {
		t.Fatal("policy-bound sealed object must not be unsealable with its empty auth value")
	}

	unbound := sealTemplate(nil).ObjectAttributes
	if !unbound.UserWithAuth {
		t.Fatal("sealed object without a policy must allow its auth value")
	}
	if unbound.AdminWithPolicy {
		t.Fatal("sealed object without a policy must not require a policy")
	}
}

// TestPolicyAuthSendsEmptyAuthorization pins the wire shape of a policy session
// used as a command's authorization. The TPM answers TPM_RC_BAD_AUTH (session 1)
// for an authorization HMAC computed over the empty key a session without salt,
// bind or auth value has, so this session has to go out as its handle and
// attributes alone: no nonceCaller, no authorization.
func TestPolicyAuthSendsEmptyAuthorization(t *testing.T) {
	session := &policySession{handle: TPMHandle(0x03000000)}

	auth, err := policyAuth{session}.Authorize(TPMCCUnseal, nil, nil, nil, 0)
	if err != nil {
		t.Fatalf("Authorize: %v", err)
	}
	if got := auth.Handle.HandleValue(); got != 0x03000000 {
		t.Fatalf("session handle = %#08x, want the policy session's", got)
	}
	if len(auth.Nonce.Buffer) != 0 {
		t.Fatalf("sent a %d-byte nonceCaller, want none", len(auth.Nonce.Buffer))
	}
	if len(auth.Authorization.Buffer) != 0 {
		t.Fatalf("sent a %d-byte authorization, want none", len(auth.Authorization.Buffer))
	}
	if !auth.Attributes.ContinueSession {
		t.Fatal("session must be asked to continue")
	}
	if err := (policyAuth{session}).Validate(TPMRCSuccess, TPMCCUnseal, nil, nil, 0, &TPMSAuthResponse{}); err != nil {
		t.Fatalf("Validate rejected the TPM's response authorization: %v", err)
	}
}
