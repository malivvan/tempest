package binco

import (
	"bytes"
	"testing"
)

func TestAnyRoundTrip(t *testing.T) {
	obj := NewObject(map[string]Any{
		"z": AnyInt{V: 1},
		"a": AnyArray{V: []Any{AnyString{V: "x"}, AnyBool{V: true}, AnyNull{}, AnyFloat{V: 1.5}}},
		"b": AnyBytes{V: []byte("bytes")},
	})
	got := To(obj).(map[string]any)
	if got["z"] != int64(1) {
		t.Fatalf("z = %#v", got["z"])
	}
	if arr := got["a"].([]any); len(arr) != 4 || arr[0] != "x" {
		t.Fatalf("a = %#v", got["a"])
	}

	raw, err := Encode(AnyBinco, Any(obj))
	if err != nil {
		t.Fatal(err)
	}
	back, err := Decode(AnyBinco, raw)
	if err != nil {
		t.Fatal(err)
	}
	again, err := Encode(AnyBinco, back)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, again) {
		t.Fatalf("encoding is not deterministic:\n%v\n%v", raw, again)
	}
	if back.(AnyObject).V[0].Key != "a" {
		t.Fatalf("object keys are not sorted: %#v", back)
	}
}

func TestFromRoundTrip(t *testing.T) {
	in := map[string]any{
		"int":   42,
		"float": 4.5,
		"array": []any{"a", true, nil, map[string]any{"k": 1}},
	}
	a, err := From(in)
	if err != nil {
		t.Fatal(err)
	}
	out, ok := To(a).(map[string]any)
	if !ok {
		t.Fatalf("To = %T", To(a))
	}
	if out["int"] != int64(42) {
		t.Fatalf("int = %#v", out["int"])
	}
	if out["float"] != 4.5 {
		t.Fatalf("float = %#v", out["float"])
	}
}

func TestAnyDecodeRejectsTruncation(t *testing.T) {
	raw, err := Encode(AnyBinco, Any(AnyArray{V: []Any{AnyString{V: "hello"}}}))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(raw); i++ {
		if _, err := Decode(AnyBinco, raw[:i]); err == nil {
			t.Fatalf("prefix of length %d decoded", i)
		}
	}
}
