package system

import (
	"crypto/ed25519"
	"testing"
)

func testKeys(t *testing.T, fill byte) *Keys {
	t.Helper()
	block := func() []byte {
		b := make([]byte, KeySize)
		for i := range b {
			b[i] = fill
		}
		// Distinct per field would be nicer, but the marker only round-trips.
		return b
	}
	trace := func() ed25519.PrivateKey {
		seed := make([]byte, ed25519.SeedSize)
		for i := range seed {
			seed[i] = fill
		}
		return ed25519.NewKeyFromSeed(seed)
	}
	return &Keys{
		Canary: block(), Record: block(), FSTree: block(), Series: block(),
		Vector: block(), Search: block(), Graphs: block(), Object: block(), Events: block(),
		Queues:      block(),
		TraceRecord: trace(), TraceFSTree: trace(), TraceSeries: trace(),
		TraceVector: trace(), TraceGraphs: trace(), TraceObject: trace(), TraceSearch: trace(),
	}
}

func TestRotationRecordRoundTrip(t *testing.T) {
	current := testKeys(t, 1)
	next := testKeys(t, 2)

	md, err := NewMetadataForTest(next, 15)
	if err != nil {
		t.Fatalf("metadata: %v", err)
	}
	rot := Rotation{Metadata: md, Keys: next, Previous: current}

	raw, err := EncodeRotation(rot, next.Canary, current.Canary)
	if err != nil {
		t.Fatalf("EncodeRotation: %v", err)
	}

	// Either password must be able to finish the rotation, so either canary key
	// opens the record.
	for name, key := range map[string][]byte{"next": next.Canary, "current": current.Canary} {
		got, err := DecodeRotation(raw, key)
		if err != nil {
			t.Fatalf("DecodeRotation with %s: %v", name, err)
		}
		if got.Metadata.Time != md.Time || len(got.Metadata.Salt) != SaltSize {
			t.Fatalf("%s: metadata did not round-trip: %+v", name, got.Metadata)
		}
		if string(got.Keys.Record) != string(next.Record) {
			t.Fatalf("%s: target keys did not round-trip", name)
		}
		if string(got.Previous.Record) != string(current.Record) {
			t.Fatalf("%s: previous keys did not round-trip", name)
		}
		if string(got.Keys.TraceRecord) != string(next.TraceRecord) {
			t.Fatalf("%s: trace keys did not round-trip", name)
		}
	}
}

// NewMetadataForTest builds a valid Metadata for the supplied keys.
func NewMetadataForTest(keys *Keys, threads uint8) (Metadata, error) {
	salt, err := NewSalt()
	if err != nil {
		return Metadata{}, err
	}
	canary, err := SealCanary(keys.Canary, EncryptAll)
	if err != nil {
		return Metadata{}, err
	}
	return Metadata{
		Salt:    salt,
		Time:    FastKDFTime,
		Memory:  FastKDFMemory,
		Threads: threads,
		Flags:   EncryptAll,
		Canary:  canary,
	}, nil
}
