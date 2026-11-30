package graphs

import (
	"math"
	"time"

	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"

	binco2 "github.com/malivvan/tempest/internal/binco"
)

// The graph record codecs are hand-written because time.Time fields need a
// zero-preserving encoding: the binco time codecs write a Unix count, which
// cannot represent time.Time{} in nanoseconds. The sentinel below maps the zero
// time to math.MinInt64, which no real UnixNano value can take.
const zeroTime = math.MinInt64

func encodeTime(t time.Time) int64 {
	if t.IsZero() {
		return zeroTime
	}
	return t.UnixNano()
}

func decodeTime(n int64) time.Time {
	if n == zeroTime {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

var (
	float32Slice = binco2.NilEmptySlice(values.NewSliceSerializer(varint.Float32, nil))
	stringSlice  = binco2.NilEmptySlice(values.NewSliceSerializer(values.String, nil))
)

// encoder appends fields to a buffer.
type encoder struct {
	bs []byte
	n  int
}

func (e *encoder) str(v string)     { e.n += values.String.Marshal(v, e.bs[e.n:]) }
func (e *encoder) strs(v []string)  { e.n += stringSlice.Marshal(v, e.bs[e.n:]) }
func (e *encoder) bytes(v []byte)   { e.n += values.ByteSlice.Marshal(v, e.bs[e.n:]) }
func (e *encoder) f32s(v []float32) { e.n += float32Slice.Marshal(v, e.bs[e.n:]) }
func (e *encoder) f64(v float64)    { e.n += varint.Float64.Marshal(v, e.bs[e.n:]) }
func (e *encoder) int(v int)        { e.n += varint.Int.Marshal(v, e.bs[e.n:]) }
func (e *encoder) time(v time.Time) { e.n += varint.Int64.Marshal(encodeTime(v), e.bs[e.n:]) }

// decoder reads fields from a buffer, recording the first error.
type decoder struct {
	bs  []byte
	n   int
	err error
}

func (d *decoder) next() []byte {
	if d.err != nil {
		return nil
	}
	return d.bs[d.n:]
}

func (d *decoder) strs() []string {
	if d.err != nil {
		return nil
	}
	v, n, err := stringSlice.Unmarshal(d.next())
	d.n += n
	d.err = err
	return v
}

func (d *decoder) str() string {
	if d.err != nil {
		return ""
	}
	v, n, err := values.String.Unmarshal(d.next())
	d.n += n
	d.err = err
	return v
}

func (d *decoder) bytes() []byte {
	if d.err != nil {
		return nil
	}
	v, n, err := values.ByteSlice.Unmarshal(d.next())
	d.n += n
	d.err = err
	return v
}

func (d *decoder) f32s() []float32 {
	if d.err != nil {
		return nil
	}
	v, n, err := float32Slice.Unmarshal(d.next())
	d.n += n
	d.err = err
	return v
}

func (d *decoder) f64() float64 {
	if d.err != nil {
		return 0
	}
	v, n, err := varint.Float64.Unmarshal(d.next())
	d.n += n
	d.err = err
	return v
}

func (d *decoder) int() int {
	if d.err != nil {
		return 0
	}
	v, n, err := varint.Int.Unmarshal(d.next())
	d.n += n
	d.err = err
	return v
}

func (d *decoder) time() time.Time {
	if d.err != nil {
		return time.Time{}
	}
	v, n, err := varint.Int64.Unmarshal(d.next())
	d.n += n
	d.err = err
	return decodeTime(v)
}

func sizeTime(v time.Time) int { return varint.Int64.Size(encodeTime(v)) }
func sizeStr(v string) int     { return values.String.Size(v) }
func sizeStrs(v []string) int  { return stringSlice.Size(v) }
func sizeBytes(v []byte) int   { return values.ByteSlice.Size(v) }
func sizeF32s(v []float32) int { return float32Slice.Size(v) }

// NodeRecordBinco serializes a live node record.
var NodeRecordBinco binco.Serializer[NodeRecord] = nodeRecordCodec{}

type nodeRecordCodec struct{}

func (nodeRecordCodec) Size(v NodeRecord) int {
	return sizeStr(v.ID) + sizeF32s(v.Vector) + sizeStr(v.Content) + sizeStr(v.NodeType) +
		sizeBytes(v.Properties) + sizeTime(v.CreatedAt) + sizeTime(v.UpdatedAt) + sizeTime(v.ValidFrom) + sizeTime(v.ValidTo) + sizeTime(v.RecordedAt) + sizeTime(v.RetractedAt)
}

func (nodeRecordCodec) Marshal(v NodeRecord, bs []byte) int {
	e := encoder{bs: bs}
	e.str(v.ID)
	e.f32s(v.Vector)
	e.str(v.Content)
	e.str(v.NodeType)
	e.bytes(v.Properties)
	e.time(v.CreatedAt)
	e.time(v.UpdatedAt)
	e.time(v.ValidFrom)
	e.time(v.ValidTo)
	e.time(v.RecordedAt)
	e.time(v.RetractedAt)
	return e.n
}

func (nodeRecordCodec) Unmarshal(bs []byte) (NodeRecord, int, error) {
	var v NodeRecord
	d := decoder{bs: bs}
	v.ID = d.str()
	v.Vector = d.f32s()
	v.Content = d.str()
	v.NodeType = d.str()
	v.Properties = d.bytes()
	v.CreatedAt = d.time()
	v.UpdatedAt = d.time()
	v.ValidFrom = d.time()
	v.ValidTo = d.time()
	v.RecordedAt = d.time()
	v.RetractedAt = d.time()
	return v, d.n, d.err
}

func (c nodeRecordCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// NodeVersionBinco serializes a closed node version.
var NodeVersionBinco binco.Serializer[NodeVersion] = nodeVersionCodec{}

type nodeVersionCodec struct{}

func (nodeVersionCodec) Size(v NodeVersion) int {
	return sizeStr(v.VersionID) + sizeStr(v.NodeID) + sizeF32s(v.Vector) + sizeStr(v.Content) +
		sizeStr(v.NodeType) + sizeBytes(v.Properties) + sizeTime(v.CreatedAt) + sizeTime(v.UpdatedAt) + sizeTime(v.ValidFrom) + sizeTime(v.ValidTo) + sizeTime(v.RecordedAt) + sizeTime(v.RetractedAt) +
		sizeStr(v.Reason) + sizeStr(v.Superseded) + sizeStr(v.Producer) +
		sizeStr(v.SchemaID) + varint.Int.Size(v.SchemaVersion)
}

func (nodeVersionCodec) Marshal(v NodeVersion, bs []byte) int {
	e := encoder{bs: bs}
	e.str(v.VersionID)
	e.str(v.NodeID)
	e.f32s(v.Vector)
	e.str(v.Content)
	e.str(v.NodeType)
	e.bytes(v.Properties)
	e.time(v.CreatedAt)
	e.time(v.UpdatedAt)
	e.time(v.ValidFrom)
	e.time(v.ValidTo)
	e.time(v.RecordedAt)
	e.time(v.RetractedAt)
	e.str(v.Reason)
	e.str(v.Superseded)
	e.str(v.Producer)
	e.str(v.SchemaID)
	e.int(v.SchemaVersion)
	return e.n
}

func (nodeVersionCodec) Unmarshal(bs []byte) (NodeVersion, int, error) {
	var v NodeVersion
	d := decoder{bs: bs}
	v.VersionID = d.str()
	v.NodeID = d.str()
	v.Vector = d.f32s()
	v.Content = d.str()
	v.NodeType = d.str()
	v.Properties = d.bytes()
	v.CreatedAt = d.time()
	v.UpdatedAt = d.time()
	v.ValidFrom = d.time()
	v.ValidTo = d.time()
	v.RecordedAt = d.time()
	v.RetractedAt = d.time()
	v.Reason = d.str()
	v.Superseded = d.str()
	v.Producer = d.str()
	v.SchemaID = d.str()
	v.SchemaVersion = d.int()
	return v, d.n, d.err
}

func (c nodeVersionCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// EdgeRecordBinco serializes a live edge record.
var EdgeRecordBinco binco.Serializer[EdgeRecord] = edgeRecordCodec{}

type edgeRecordCodec struct{}

func (edgeRecordCodec) Size(v EdgeRecord) int {
	return sizeStr(v.ID) + sizeStr(v.FromNodeID) + sizeStr(v.ToNodeID) + sizeStr(v.EdgeType) +
		varint.Float64.Size(v.Weight) + sizeBytes(v.Properties) + sizeF32s(v.Vector) + sizeTime(v.CreatedAt) + sizeTime(v.ValidFrom) + sizeTime(v.ValidTo) + sizeTime(v.RecordedAt) + sizeTime(v.Retracted)
}

func (edgeRecordCodec) Marshal(v EdgeRecord, bs []byte) int {
	e := encoder{bs: bs}
	e.str(v.ID)
	e.str(v.FromNodeID)
	e.str(v.ToNodeID)
	e.str(v.EdgeType)
	e.f64(v.Weight)
	e.bytes(v.Properties)
	e.f32s(v.Vector)
	e.time(v.CreatedAt)
	e.time(v.ValidFrom)
	e.time(v.ValidTo)
	e.time(v.RecordedAt)
	e.time(v.Retracted)
	return e.n
}

func (edgeRecordCodec) Unmarshal(bs []byte) (EdgeRecord, int, error) {
	var v EdgeRecord
	d := decoder{bs: bs}
	v.ID = d.str()
	v.FromNodeID = d.str()
	v.ToNodeID = d.str()
	v.EdgeType = d.str()
	v.Weight = d.f64()
	v.Properties = d.bytes()
	v.Vector = d.f32s()
	v.CreatedAt = d.time()
	v.ValidFrom = d.time()
	v.ValidTo = d.time()
	v.RecordedAt = d.time()
	v.Retracted = d.time()
	return v, d.n, d.err
}

func (c edgeRecordCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// EdgeVersionBinco serializes a closed edge version.
var EdgeVersionBinco binco.Serializer[EdgeVersion] = edgeVersionCodec{}

type edgeVersionCodec struct{}

func (edgeVersionCodec) Size(v EdgeVersion) int {
	return sizeStr(v.VersionID) + sizeStr(v.EdgeID) + sizeStr(v.FromNodeID) + sizeStr(v.ToNodeID) +
		sizeStr(v.EdgeType) + varint.Float64.Size(v.Weight) + sizeBytes(v.Properties) + sizeF32s(v.Vector) +
		sizeTime(v.CreatedAt) + sizeTime(v.ValidFrom) + sizeTime(v.ValidTo) + sizeTime(v.RecordedAt) + sizeTime(v.Retracted) +
		sizeStr(v.Reason) + sizeStr(v.Superseded) + sizeStr(v.Producer) +
		sizeStr(v.SchemaID) + varint.Int.Size(v.SchemaVersion)
}

func (edgeVersionCodec) Marshal(v EdgeVersion, bs []byte) int {
	e := encoder{bs: bs}
	e.str(v.VersionID)
	e.str(v.EdgeID)
	e.str(v.FromNodeID)
	e.str(v.ToNodeID)
	e.str(v.EdgeType)
	e.f64(v.Weight)
	e.bytes(v.Properties)
	e.f32s(v.Vector)
	e.time(v.CreatedAt)
	e.time(v.ValidFrom)
	e.time(v.ValidTo)
	e.time(v.RecordedAt)
	e.time(v.Retracted)
	e.str(v.Reason)
	e.str(v.Superseded)
	e.str(v.Producer)
	e.str(v.SchemaID)
	e.int(v.SchemaVersion)
	return e.n
}

func (edgeVersionCodec) Unmarshal(bs []byte) (EdgeVersion, int, error) {
	var v EdgeVersion
	d := decoder{bs: bs}
	v.VersionID = d.str()
	v.EdgeID = d.str()
	v.FromNodeID = d.str()
	v.ToNodeID = d.str()
	v.EdgeType = d.str()
	v.Weight = d.f64()
	v.Properties = d.bytes()
	v.Vector = d.f32s()
	v.CreatedAt = d.time()
	v.ValidFrom = d.time()
	v.ValidTo = d.time()
	v.RecordedAt = d.time()
	v.Retracted = d.time()
	v.Reason = d.str()
	v.Superseded = d.str()
	v.Producer = d.str()
	v.SchemaID = d.str()
	v.SchemaVersion = d.int()
	return v, d.n, d.err
}

func (c edgeVersionCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// DocumentBinco serializes the graph interchange document. Properties are the
// binco dynamic encoding the graph's ValueCodec produces.
var DocumentBinco binco.Serializer[Document] = documentCodec{}

type documentCodec struct{}

func encodeNode(v *Node) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	props, err := BincoValues{}.Encode(v.Properties)
	if err != nil {
		return nil, err
	}
	e := &encoder{bs: make([]byte, nodeSize(v, props))}
	e.bytes(props)
	e.str(v.ID)
	e.f32s(v.Vector)
	e.str(v.Content)
	e.str(v.Type)
	e.time(v.CreatedAt)
	e.time(v.UpdatedAt)
	e.time(v.ValidFrom)
	e.time(v.ValidTo)
	e.time(v.RecordedAt)
	e.time(v.RetractedAt)
	return e.bs, nil
}

func nodeSize(v *Node, props []byte) int {
	return sizeBytes(props) + sizeStr(v.ID) + sizeF32s(v.Vector) + sizeStr(v.Content) +
		sizeStr(v.Type) + sizeTime(v.CreatedAt) + sizeTime(v.UpdatedAt) + sizeTime(v.ValidFrom) + sizeTime(v.ValidTo) + sizeTime(v.RecordedAt) + sizeTime(v.RetractedAt)
}

func encodeEdge(v *Edge) ([]byte, error) {
	if v == nil {
		return nil, nil
	}
	props, err := BincoValues{}.Encode(v.Properties)
	if err != nil {
		return nil, err
	}
	e := &encoder{bs: make([]byte, edgeSize(v, props))}
	e.bytes(props)
	e.str(v.ID)
	e.str(v.From)
	e.str(v.To)
	e.str(v.Type)
	e.f64(v.Weight)
	e.f32s(v.Vector)
	e.time(v.CreatedAt)
	e.time(v.ValidFrom)
	e.time(v.ValidTo)
	e.time(v.RecordedAt)
	e.time(v.RetractedAt)
	return e.bs, nil
}

func edgeSize(v *Edge, props []byte) int {
	return sizeBytes(props) + sizeStr(v.ID) + sizeStr(v.From) + sizeStr(v.To) + sizeStr(v.Type) +
		varint.Float64.Size(v.Weight) + sizeF32s(v.Vector) + sizeTime(v.CreatedAt) + sizeTime(v.ValidFrom) + sizeTime(v.ValidTo) + sizeTime(v.RecordedAt) + sizeTime(v.RetractedAt)
}

func (documentCodec) Size(v Document) int {
	size := varint.PositiveInt64.Size(int64(len(v.Nodes))) + varint.PositiveInt64.Size(int64(len(v.Edges)))
	for _, node := range v.Nodes {
		if node == nil {
			size += 1
			continue
		}
		encoded, err := encodeNode(node)
		if err != nil || encoded == nil {
			size += 1
			continue
		}
		size += 1 + values.ByteSlice.Size(encoded)
	}
	for _, edge := range v.Edges {
		if edge == nil {
			size += 1
			continue
		}
		encoded, err := encodeEdge(edge)
		if err != nil || encoded == nil {
			size += 1
			continue
		}
		size += 1 + values.ByteSlice.Size(encoded)
	}
	return size
}

func (documentCodec) Marshal(v Document, bs []byte) int {
	e := encoder{bs: bs}
	e.n += varint.PositiveInt64.Marshal(int64(len(v.Nodes)), bs[e.n:])
	for _, node := range v.Nodes {
		encoded, err := encodeNode(node)
		if err != nil {
			panic(err)
		}
		if encoded == nil {
			bs[e.n] = 0
			e.n++
			continue
		}
		bs[e.n] = 1
		e.n++
		e.bytes(encoded)
	}
	e.n += varint.PositiveInt64.Marshal(int64(len(v.Edges)), bs[e.n:])
	for _, edge := range v.Edges {
		encoded, err := encodeEdge(edge)
		if err != nil {
			panic(err)
		}
		if encoded == nil {
			bs[e.n] = 0
			e.n++
			continue
		}
		bs[e.n] = 1
		e.n++
		e.bytes(encoded)
	}
	return e.n
}

func (documentCodec) Unmarshal(bs []byte) (Document, int, error) {
	var v Document
	d := decoder{bs: bs}
	if d.err != nil {
		return v, 0, d.err
	}
	nodes, n, err := varint.PositiveInt64.Unmarshal(d.next())
	if err != nil {
		return v, 0, err
	}
	d.n += n
	if err := binco.CheckLengthElem(d.bs, d.n, int(nodes), 1); err != nil {
		return v, 0, err
	}
	v.Nodes = make([]*Node, 0, int(nodes))
	for i := int64(0); i < nodes; i++ {
		present, n, err := varint.Byte.Unmarshal(d.next())
		if err != nil {
			return v, 0, err
		}
		d.n += n
		if present == 0 {
			v.Nodes = append(v.Nodes, nil)
			continue
		}
		raw, n, err := values.ByteSlice.Unmarshal(d.next())
		if err != nil {
			return v, 0, err
		}
		d.n += n
		node, err := decodeNode(raw)
		if err != nil {
			return v, 0, err
		}
		v.Nodes = append(v.Nodes, node)
	}
	edges, n, err := varint.PositiveInt64.Unmarshal(d.next())
	if err != nil {
		return v, 0, err
	}
	d.n += n
	if err := binco.CheckLengthElem(d.bs, d.n, int(edges), 1); err != nil {
		return v, 0, err
	}
	v.Edges = make([]*Edge, 0, int(edges))
	for i := int64(0); i < edges; i++ {
		present, n, err := varint.Byte.Unmarshal(d.next())
		if err != nil {
			return v, 0, err
		}
		d.n += n
		if present == 0 {
			v.Edges = append(v.Edges, nil)
			continue
		}
		raw, n, err := values.ByteSlice.Unmarshal(d.next())
		if err != nil {
			return v, 0, err
		}
		d.n += n
		edge, err := decodeEdge(raw)
		if err != nil {
			return v, 0, err
		}
		v.Edges = append(v.Edges, edge)
	}
	return v, d.n, nil
}

func decodeNode(raw []byte) (*Node, error) {
	d := decoder{bs: raw}
	props := d.bytes()
	node := &Node{
		ID:          d.str(),
		Vector:      d.f32s(),
		Content:     d.str(),
		Type:        d.str(),
		CreatedAt:   d.time(),
		UpdatedAt:   d.time(),
		ValidFrom:   d.time(),
		ValidTo:     d.time(),
		RecordedAt:  d.time(),
		RetractedAt: d.time(),
	}
	if d.err != nil {
		return nil, d.err
	}
	properties, err := BincoValues{}.Decode(props)
	if err != nil {
		return nil, err
	}
	node.Properties = properties
	return node, nil
}

func decodeEdge(raw []byte) (*Edge, error) {
	d := decoder{bs: raw}
	props := d.bytes()
	edge := &Edge{
		ID:          d.str(),
		From:        d.str(),
		To:          d.str(),
		Type:        d.str(),
		Weight:      d.f64(),
		Vector:      d.f32s(),
		CreatedAt:   d.time(),
		ValidFrom:   d.time(),
		ValidTo:     d.time(),
		RecordedAt:  d.time(),
		RetractedAt: d.time(),
	}
	if d.err != nil {
		return nil, d.err
	}
	properties, err := BincoValues{}.Decode(props)
	if err != nil {
		return nil, err
	}
	edge.Properties = properties
	return edge, nil
}

func (c documentCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}
