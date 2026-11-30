package hnsw

import (
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"sort"

	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/scalar"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"

	binco2 "github.com/malivvan/tempest/internal/binco"
)

// maxKeysPerNode is a sanity bound on a decoded neighbor list. binco itself
// bounds lengths by the remaining input, so this only rejects absurd values
// before the maps are allocated.
const maxKeysPerNode = 1 << 20

// exportVersion is the persisted graph layout revision.
const exportVersion = 2

// graphWire is the persisted graph. Nodes and neighbors are sorted by their
// encoded keys, so the same graph always exports to the same bytes.
type graphWire[K cmp.Ordered] struct {
	Version  int
	M        int
	Ml       float64
	EfSearch int
	Distance string
	Layers   []layerWire[K]
}

type layerWire[K cmp.Ordered] struct {
	Nodes []nodeWire[K]
}

type nodeWire[K cmp.Ordered] struct {
	Key       K
	Value     []float32
	Neighbors []K
}

// graphSerializer returns the serializer for the graph wire type. A function is
// used because the type depends on K.
func graphSerializer[K cmp.Ordered]() binco.Serializer[graphWire[K]] {
	return graphWireCodec[K]{}
}

var float32Slice = values.NewSliceSerializer(scalar.Float32, nil)

// keyAny converts a graph key to the dynamic union. It accepts the ordered
// kinds a Graph can use, including defined numeric types.
func keyAny[K cmp.Ordered](key K) (binco2.Any, error) {
	v := reflect.ValueOf(key)
	switch v.Kind() {
	case reflect.String:
		return binco2.AnyString{V: v.String()}, nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return binco2.AnyInt{V: v.Int()}, nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		u := v.Uint()
		if u > math.MaxInt64 {
			return nil, fmt.Errorf("graph key %v overflows int64", key)
		}
		return binco2.AnyInt{V: int64(u)}, nil
	case reflect.Float32, reflect.Float64:
		return binco2.AnyFloat{V: v.Float()}, nil
	default:
		return nil, fmt.Errorf("unsupported graph key kind %s", v.Kind())
	}
}

// keyFromAny converts a decoded dynamic value back to K with range checks.
func keyFromAny[K cmp.Ordered](dynamic binco2.Any) (K, error) {
	var zero K
	value := binco2.To(dynamic)
	target := reflect.TypeFor[K]()
	rv := reflect.ValueOf(value)
	if !rv.IsValid() {
		return zero, fmt.Errorf("graph key is nil")
	}
	out := reflect.New(target).Elem()
	switch target.Kind() {
	case reflect.String:
		if rv.Kind() != reflect.String {
			return zero, fmt.Errorf("graph key %T is not a string", value)
		}
		out.SetString(rv.String())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		if rv.Kind() != reflect.Int64 {
			return zero, fmt.Errorf("graph key %T is not an integer", value)
		}
		n := rv.Int()
		if out.OverflowInt(n) {
			return zero, fmt.Errorf("graph key %d overflows %s", n, target)
		}
		out.SetInt(n)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		if rv.Kind() != reflect.Int64 {
			return zero, fmt.Errorf("graph key %T is not an unsigned integer", value)
		}
		n := rv.Int()
		if n < 0 || out.OverflowUint(uint64(n)) {
			return zero, fmt.Errorf("graph key %d overflows %s", n, target)
		}
		out.SetUint(uint64(n))
	case reflect.Float32, reflect.Float64:
		if rv.Kind() != reflect.Float64 {
			return zero, fmt.Errorf("graph key %T is not a float", value)
		}
		out.SetFloat(rv.Float())
	default:
		return zero, fmt.Errorf("unsupported graph key type %s", target)
	}
	return out.Interface().(K), nil
}

func keySize[K cmp.Ordered](key K) (int, error) {
	dynamic, err := keyAny(key)
	if err != nil {
		return 0, err
	}
	return binco2.AnyBinco.Size(dynamic), nil
}

func marshalKey[K cmp.Ordered](key K, bs []byte) (int, error) {
	dynamic, err := keyAny(key)
	if err != nil {
		return 0, err
	}
	return binco2.AnyBinco.Marshal(dynamic, bs), nil
}

func unmarshalKey[K cmp.Ordered](bs []byte) (K, int, error) {
	dynamic, n, err := binco2.AnyBinco.Unmarshal(bs)
	if err != nil {
		return *new(K), 0, err
	}
	key, err := keyFromAny[K](dynamic)
	return key, n, err
}

// encodedKeyBytes returns the canonical key bytes used for sorting.
func encodedKeyBytes[K cmp.Ordered](key K) ([]byte, error) {
	dynamic, err := keyAny(key)
	if err != nil {
		return nil, err
	}
	return binco2.Encode(binco2.AnyBinco, dynamic)
}

type graphWireCodec[K cmp.Ordered] struct{}

func (graphWireCodec[K]) Size(v graphWire[K]) int {
	size := varint.Int.Size(v.Version) + varint.Int.Size(v.M) + scalar.Float64.Size(v.Ml) +
		varint.Int.Size(v.EfSearch) + values.String.Size(v.Distance) +
		varint.Uint64.Size(uint64(len(v.Layers)))
	for _, layer := range v.Layers {
		size += varint.Uint64.Size(uint64(len(layer.Nodes)))
		for _, node := range layer.Nodes {
			ks, err := keySize(node.Key)
			if err != nil {
				panic(err)
			}
			size += ks + float32Slice.Size(node.Value) + varint.Uint64.Size(uint64(len(node.Neighbors)))
			for _, neighbor := range node.Neighbors {
				ns, err := keySize(neighbor)
				if err != nil {
					panic(err)
				}
				size += ns
			}
		}
	}
	return size
}

func (graphWireCodec[K]) Marshal(v graphWire[K], bs []byte) int {
	n := varint.Int.Marshal(v.Version, bs)
	n += varint.Int.Marshal(v.M, bs[n:])
	n += scalar.Float64.Marshal(v.Ml, bs[n:])
	n += varint.Int.Marshal(v.EfSearch, bs[n:])
	n += values.String.Marshal(v.Distance, bs[n:])
	n += varint.Uint64.Marshal(uint64(len(v.Layers)), bs[n:])
	for _, layer := range v.Layers {
		n += varint.Uint64.Marshal(uint64(len(layer.Nodes)), bs[n:])
		for _, node := range layer.Nodes {
			written, err := marshalKey(node.Key, bs[n:])
			if err != nil {
				panic(err)
			}
			n += written
			n += float32Slice.Marshal(node.Value, bs[n:])
			n += varint.Uint64.Marshal(uint64(len(node.Neighbors)), bs[n:])
			for _, neighbor := range node.Neighbors {
				written, err := marshalKey(neighbor, bs[n:])
				if err != nil {
					panic(err)
				}
				n += written
			}
		}
	}
	return n
}

func (graphWireCodec[K]) Unmarshal(bs []byte) (v graphWire[K], used int, err error) {
	var n int
	if v.Version, n, err = varint.Int.Unmarshal(bs); err != nil {
		return v, 0, err
	}
	used = n
	if v.M, n, err = varint.Int.Unmarshal(bs[used:]); err != nil {
		return v, 0, err
	}
	used += n
	if v.Ml, n, err = scalar.Float64.Unmarshal(bs[used:]); err != nil {
		return v, 0, err
	}
	used += n
	if v.EfSearch, n, err = varint.Int.Unmarshal(bs[used:]); err != nil {
		return v, 0, err
	}
	used += n
	if v.Distance, n, err = values.String.Unmarshal(bs[used:]); err != nil {
		return v, 0, err
	}
	used += n
	layers, n, err := varint.Uint64.Unmarshal(bs[used:])
	if err != nil {
		return v, 0, err
	}
	used += n
	if layers > uint64(len(bs)-used) {
		return v, 0, fmt.Errorf("graph layer count %d exceeds input", layers)
	}
	v.Layers = make([]layerWire[K], layers)
	for i := range v.Layers {
		nodes, n, err := varint.Uint64.Unmarshal(bs[used:])
		if err != nil {
			return v, 0, err
		}
		used += n
		if nodes > uint64(len(bs)-used) {
			return v, 0, fmt.Errorf("graph node count %d exceeds input", nodes)
		}
		v.Layers[i].Nodes = make([]nodeWire[K], nodes)
		for j := range v.Layers[i].Nodes {
			key, n, err := unmarshalKey[K](bs[used:])
			if err != nil {
				return v, 0, err
			}
			used += n
			value, n, err := float32Slice.Unmarshal(bs[used:])
			if err != nil {
				return v, 0, err
			}
			used += n
			neighbors, n, err := varint.Uint64.Unmarshal(bs[used:])
			if err != nil {
				return v, 0, err
			}
			used += n
			if neighbors > maxKeysPerNode || neighbors > uint64(len(bs)-used) {
				return v, 0, fmt.Errorf("graph neighbor count %d exceeds input", neighbors)
			}
			node := nodeWire[K]{Key: key, Value: value, Neighbors: make([]K, neighbors)}
			for k := range node.Neighbors {
				neighbor, n, err := unmarshalKey[K](bs[used:])
				if err != nil {
					return v, 0, err
				}
				used += n
				node.Neighbors[k] = neighbor
			}
			v.Layers[i].Nodes[j] = node
		}
	}
	return v, used, nil
}

func (c graphWireCodec[K]) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// sortedKeys returns the map keys ordered by their encoded form, so an export
// is deterministic regardless of map iteration.
func sortedKeys[K cmp.Ordered](m map[K]*layerNode[K]) ([]K, error) {
	type entry struct {
		key K
		raw []byte
	}
	list := make([]entry, 0, len(m))
	for key := range m {
		raw, err := encodedKeyBytes(key)
		if err != nil {
			return nil, err
		}
		list = append(list, entry{key: key, raw: raw})
	}
	sort.Slice(list, func(i, j int) bool { return bytes.Compare(list[i].raw, list[j].raw) < 0 })
	keys := make([]K, len(list))
	for i := range list {
		keys[i] = list[i].key
	}
	return keys, nil
}

func sortedNeighbors[K cmp.Ordered](m map[K]*layerNode[K]) ([]K, error) {
	type entry struct {
		key K
		raw []byte
	}
	list := make([]entry, 0, len(m))
	for key := range m {
		raw, err := encodedKeyBytes(key)
		if err != nil {
			return nil, err
		}
		list = append(list, entry{key: key, raw: raw})
	}
	sort.Slice(list, func(i, j int) bool { return bytes.Compare(list[i].raw, list[j].raw) < 0 })
	keys := make([]K, len(list))
	for i := range list {
		keys[i] = list[i].key
	}
	return keys, nil
}

// validateGraphWire checks every key before binco sizes the buffer, so an
// unsupported or out-of-range key is an error instead of a panic.
func validateGraphWire[K cmp.Ordered](wire *graphWire[K]) error {
	for _, layer := range wire.Layers {
		for _, node := range layer.Nodes {
			if _, err := keySize(node.Key); err != nil {
				return err
			}
			for _, neighbor := range node.Neighbors {
				if _, err := keySize(neighbor); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Export writes the graph to a writer.
func (h *Graph[K]) Export(w io.Writer) error {
	distFuncName, ok := distanceFuncToName(h.Distance)
	if !ok {
		return fmt.Errorf("distance function %v must be registered with RegisterDistanceFunc", h.Distance)
	}
	wire := graphWire[K]{
		Version:  exportVersion,
		M:        h.M,
		Ml:       h.Ml,
		EfSearch: h.EfSearch,
		Distance: distFuncName,
	}
	wire.Layers = make([]layerWire[K], len(h.layers))
	for i, layer := range h.layers {
		keys, err := sortedKeys(layer.nodes)
		if err != nil {
			return fmt.Errorf("sort layer %d: %w", i, err)
		}
		nodes := make([]nodeWire[K], len(keys))
		for j, key := range keys {
			node := layer.nodes[key]
			neighbors, err := sortedNeighbors(node.neighbors)
			if err != nil {
				return fmt.Errorf("sort neighbors of %v: %w", key, err)
			}
			nodes[j] = nodeWire[K]{Key: node.Key, Value: node.Value, Neighbors: neighbors}
		}
		wire.Layers[i] = layerWire[K]{Nodes: nodes}
	}
	if err := validateGraphWire(&wire); err != nil {
		return err
	}
	raw := binco.Encode(graphSerializer[K](), wire)
	if _, err := w.Write(raw); err != nil {
		return err
	}
	return nil
}

// Import reads the graph from a reader.
//
// The imported graph does not have to match the exported graph's parameters
// (except for dimensionality); it converges onto the new parameters.
// EfConstruction is not part of the encoding: the receiver keeps its value.
// Import returns an error, instead of panicking, for malformed input such as
// unknown keys, bad bounds or neighbor keys missing from a layer.
func (h *Graph[K]) Import(r io.Reader) error {
	raw, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	wire, err := binco.DecodeExact(graphSerializer[K](), raw)
	if err != nil {
		return fmt.Errorf("decode graph: %w", err)
	}
	if wire.Version != exportVersion {
		return fmt.Errorf("incompatible encoding version: %d", wire.Version)
	}
	dist, ok := lookupDistanceFunc(wire.Distance)
	if !ok {
		return fmt.Errorf("unknown distance function %q", wire.Distance)
	}
	h.Distance = dist
	if h.Rng == nil {
		h.Rng = defaultRand()
	}
	h.M = wire.M
	h.Ml = wire.Ml
	h.EfSearch = wire.EfSearch
	if h.M <= 0 || h.M > 1<<20 {
		return fmt.Errorf("invalid M %d", h.M)
	}
	if h.Ml <= 0 || h.Ml >= 1 {
		return fmt.Errorf("invalid Ml %v", h.Ml)
	}
	if h.EfSearch <= 0 || h.EfSearch > 1<<24 {
		return fmt.Errorf("invalid EfSearch %d", h.EfSearch)
	}

	h.layers = make([]*layer[K], len(wire.Layers))
	for i, lw := range wire.Layers {
		nodes := make(map[K]*layerNode[K], len(lw.Nodes))
		for _, nw := range lw.Nodes {
			node := &layerNode[K]{
				Node:      Node[K]{Key: nw.Key, Value: nw.Value},
				neighbors: make(map[K]*layerNode[K], len(nw.Neighbors)),
			}
			nodes[nw.Key] = node
			for _, neighbor := range nw.Neighbors {
				node.neighbors[neighbor] = nil
			}
		}
		// Fill in neighbor pointers, rejecting references to keys that are not
		// present in this layer: leaving nil pointers behind would panic later.
		for _, node := range nodes {
			for key := range node.neighbors {
				neighbor, ok := nodes[key]
				if !ok || neighbor == nil {
					return fmt.Errorf("layer %d: node %v references the missing neighbor %v", i, node.Key, key)
				}
				node.neighbors[key] = neighbor
			}
		}
		h.layers[i] = &layer[K]{nodes: nodes}
	}
	return nil
}

// Layers returns the number of layers in the graph, which is the depth a
// persisted snapshot reports. A graph with no nodes has no layers.
func (h *Graph[K]) Layers() int { return len(h.layers) }

// SavedGraph is a wrapper around a graph that persists
// changes to a file upon calls to Save. It is more convenient
// but less powerful than calling Graph.Export and Graph.Import
// directly.
type SavedGraph[K cmp.Ordered] struct {
	*Graph[K]
	Path string
}

// LoadSavedGraph opens a graph from a file, reads it, and returns it.
//
// If the file does not exist (i.e. this is a new graph),
// the equivalent of NewGraph is returned.
//
// It does not hold open a file descriptor, so SavedGraph can be forgotten
// without ever calling Save.
func LoadSavedGraph[K cmp.Ordered](path string) (*SavedGraph[K], error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = f.Close()
	}()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}

	g := NewGraph[K]()
	if info.Size() > 0 {
		err = g.Import(bufio.NewReader(f))
		if err != nil {
			return nil, fmt.Errorf("import: %w", err)
		}
	}

	return &SavedGraph[K]{Graph: g, Path: path}, nil
}

// Save writes the graph to the file.
func (g *SavedGraph[K]) Save() error {
	dir := filepath.Dir(g.Path)
	tmp, err := os.CreateTemp(dir, ".hnsw-tmp-")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	renamed := false

	defer func() {
		if renamed {
			return
		}
		if tmp != nil {
			_ = tmp.Close()
		}
		_ = os.Remove(tmpName)
	}()

	wr := bufio.NewWriter(tmp)
	err = g.Export(wr)
	if err != nil {
		return fmt.Errorf("exporting: %w", err)
	}

	err = wr.Flush()
	if err != nil {
		return fmt.Errorf("flushing: %w", err)
	}

	err = tmp.Sync()
	if err != nil {
		return fmt.Errorf("syncing: %w", err)
	}

	err = tmp.Close()
	if err != nil {
		return fmt.Errorf("closing: %w", err)
	}
	tmp = nil

	err = os.Rename(tmpName, g.Path)
	if err != nil {
		return fmt.Errorf("renaming: %w", err)
	}
	renamed = true

	return nil
}
