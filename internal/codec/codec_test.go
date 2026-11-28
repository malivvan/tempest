package codec

import (
	"bytes"
	"testing"
	"time"
)

type chatty struct {
	Name string            `json:"name"`
	Tags map[string]string `json:"tags,omitempty"`
	Age  int               `json:"age"`
}

// TestMarshalIsDeterministic pins the reason the profile exists: the same value
// encodes to the same bytes every time, whatever order a map was built in.
func TestMarshalIsDeterministic(t *testing.T) {
	first := chatty{Name: "a", Age: 3, Tags: map[string]string{"z": "1", "a": "2", "m": "3"}}
	second := chatty{Name: "a", Age: 3, Tags: map[string]string{"m": "3", "z": "1", "a": "2"}}

	a, err := Marshal(first)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	b, err := Marshal(second)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if !bytes.Equal(a, b) {
		t.Fatalf("map key order leaked into the encoding:\n%x\n%x", a, b)
	}
	for i := 0; i < 3; i++ {
		again, err := Marshal(first)
		if err != nil {
			t.Fatalf("Marshal: %v", err)
		}
		if !bytes.Equal(a, again) {
			t.Fatalf("encoding is not stable across calls")
		}
	}
}

// TestJSONTagFallback pins the field-naming rule: the json tag names the field
// when there is no msgpack tag.
func TestJSONTagFallback(t *testing.T) {
	raw, err := Marshal(&chatty{Name: "alice", Age: 30})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var decoded map[string]any
	if err := Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	for _, key := range []string{"name", "age"} {
		if _, ok := decoded[key]; !ok {
			t.Fatalf("encoded keys = %v, want %q", decoded, key)
		}
	}
}

// TestRoundTrip covers values the record store persists: scalars, slices, maps
// and timestamps.
func TestRoundTrip(t *testing.T) {
	type value struct {
		At    time.Time         `json:"at"`
		Names []string          `json:"names"`
		Meta  map[string]string `json:"meta"`
		Count int64             `json:"count"`
	}
	in := value{
		At:    time.Unix(1700000000, 0).UTC(),
		Names: []string{"a", "b"},
		Meta:  map[string]string{"k": "v"},
		Count: -42,
	}
	raw, err := Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var out value
	if err := Unmarshal(raw, &out); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !in.At.Equal(out.At) {
		t.Fatalf("At = %v, want %v", out.At, in.At)
	}
	if out.Count != in.Count || len(out.Names) != 2 || out.Meta["k"] != "v" {
		t.Fatalf("round trip = %+v, want %+v", out, in)
	}
}

// TestRawMessage pins the deferred-decoding helper used by projections.
func TestRawMessage(t *testing.T) {
	raw, err := Marshal(&chatty{Name: "alice", Age: 30})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var fields map[string]RawMessage
	if err := Unmarshal(raw, &fields); err != nil {
		t.Fatalf("Unmarshal into RawMessage map: %v", err)
	}
	var name string
	if err := Unmarshal(fields["name"], &name); err != nil {
		t.Fatalf("Unmarshal field: %v", err)
	}
	if name != "alice" {
		t.Fatalf("name = %q", name)
	}
}

// TestStreamMatchesMarshal pins that the stream helpers use the same profile as
// the slice helpers.
func TestStreamMatchesMarshal(t *testing.T) {
	in := chatty{Name: "a", Age: 1, Tags: map[string]string{"z": "1", "a": "2"}}
	want, err := Marshal(in)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	var buf bytes.Buffer
	if err := NewEncoder(&buf).Encode(in); err != nil {
		t.Fatalf("Encode: %v", err)
	}
	if !bytes.Equal(want, buf.Bytes()) {
		t.Fatalf("stream bytes differ from Marshal bytes")
	}
	var out chatty
	if err := NewDecoder(bytes.NewReader(buf.Bytes())).Decode(&out); err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if out.Name != "a" || out.Tags["a"] != "2" {
		t.Fatalf("decoded = %+v", out)
	}
}
