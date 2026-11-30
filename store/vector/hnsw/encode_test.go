package hnsw

import (
	"bytes"
	"math/rand"
	"testing"

	"github.com/malivvan/binco"
)

// TestImportRejectsMissingNeighbor is a regression test for Import wiring
// neighbor pointers to nil when the encoded graph references a key that is not
// present in the layer. The nil pointer used to panic on the first search.
func TestImportRejectsMissingNeighbor(t *testing.T) {
	node := nodeWire[int]{Key: 1, Value: Vector{0, 0}, Neighbors: []int{2}}
	wire := graphWire[int]{
		Version:  exportVersion,
		M:        4,
		Ml:       0.25,
		EfSearch: 20,
		Distance: "euclidean",
		Layers:   []layerWire[int]{{Nodes: []nodeWire[int]{node}}},
	}
	raw := binco.Encode(graphSerializer[int](), wire)
	g := NewGraph[int]()
	if err := g.Import(bytes.NewReader(raw)); err == nil {
		t.Fatal("expected Import to reject a dangling neighbor reference")
	}
}

// TestImportRejectsMalformedInput covers empty, truncated and random input: the
// decoder must return an error rather than panic.
func TestImportRejectsMalformedInput(t *testing.T) {
	node := nodeWire[int]{Key: 1, Value: Vector{0, 0}}
	valid := binco.Encode(graphSerializer[int](), graphWire[int]{
		Version: exportVersion, M: 4, Ml: 0.25, EfSearch: 20, Distance: "euclidean",
		Layers: []layerWire[int]{{Nodes: []nodeWire[int]{node}}},
	})
	cases := map[string][]byte{
		"empty":     nil,
		"truncated": valid[:len(valid)-3],
		"trailing":  append(append([]byte(nil), valid...), 0),
		"random":    []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff},
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			g := NewGraph[int]()
			if err := g.Import(bytes.NewReader(raw)); err == nil {
				t.Fatal("expected Import to reject malformed input")
			}
		})
	}
}

func TestImportRejectsUnknownVersionAndDistance(t *testing.T) {
	node := nodeWire[int]{Key: 1, Value: Vector{0, 0}}
	base := graphWire[int]{
		Version: exportVersion + 1, M: 4, Ml: 0.25, EfSearch: 20, Distance: "euclidean",
		Layers: []layerWire[int]{{Nodes: []nodeWire[int]{node}}},
	}
	if err := NewGraph[int]().Import(bytes.NewReader(binco.Encode(graphSerializer[int](), base))); err == nil {
		t.Fatal("expected Import to reject an unknown version")
	}
	base.Version = exportVersion
	base.Distance = "no-such-distance"
	if err := NewGraph[int]().Import(bytes.NewReader(binco.Encode(graphSerializer[int](), base))); err == nil {
		t.Fatal("expected Import to reject an unknown distance function")
	}
}

// TestExportImportRoundTrip makes sure the validation above did not break the
// happy path.
func TestExportImportRoundTrip(t *testing.T) {
	g := NewGraph[int]()
	g.M = 4
	g.EfSearch = 20
	g.Distance = EuclideanDistance
	g.Rng = rand.New(rand.NewSource(3))
	for i := 0; i < 20; i++ {
		g.Add(MakeNode(i, Vector{float32(i), float32(i % 3)}))
	}

	var buf bytes.Buffer
	if err := g.Export(&buf); err != nil {
		t.Fatalf("Export: %v", err)
	}

	imported := NewGraph[int]()
	if err := imported.Import(&buf); err != nil {
		t.Fatalf("Import: %v", err)
	}
	if imported.Len() != g.Len() {
		t.Fatalf("imported graph has %d nodes, want %d", imported.Len(), g.Len())
	}

	got := imported.Search(Vector{3, 0}, 3)
	if len(got) != 3 {
		t.Fatalf("search on the imported graph returned %d nodes, want 3", len(got))
	}
	for _, node := range got {
		if _, ok := imported.Lookup(node.Key); !ok {
			t.Fatalf("imported graph returned unknown node %d", node.Key)
		}
	}
}

// TestExportIsDeterministic pins that map iteration order does not leak into the
// persisted graph bytes.
func TestExportIsDeterministic(t *testing.T) {
	g := NewGraph[string]()
	g.Distance = EuclideanDistance
	g.Rng = rand.New(rand.NewSource(7))
	for i := 0; i < 30; i++ {
		g.Add(MakeNode(string(rune('a'+i%26))+string(rune('0'+i%10)), Vector{float32(i), 1}))
	}
	var first bytes.Buffer
	if err := g.Export(&first); err != nil {
		t.Fatalf("Export: %v", err)
	}
	for i := 0; i < 10; i++ {
		var again bytes.Buffer
		if err := g.Export(&again); err != nil {
			t.Fatalf("Export: %v", err)
		}
		if !bytes.Equal(first.Bytes(), again.Bytes()) {
			t.Fatalf("export %d differs", i)
		}
	}
}
