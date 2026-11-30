package graphs

import (
	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/varint"

	binco2 "github.com/malivvan/tempest/internal/binco"
)

// The schema codecs are hand-written because the schema carries maps: a
// generated map codec iterates the map in random order, while the persisted
// form must be byte-deterministic. The maps are encoded with the sorted-map
// codec.

// PropertySpecBinco serializes one property constraint.
var PropertySpecBinco binco.Serializer[PropertySpec] = propertySpecCodec{}

type propertySpecCodec struct{}

func (propertySpecCodec) Size(v PropertySpec) int {
	return sizeStr(v.Type) + sizeStrs(v.Enum)
}

func (propertySpecCodec) Marshal(v PropertySpec, bs []byte) int {
	e := encoder{bs: bs}
	e.str(v.Type)
	e.strs(v.Enum)
	return e.n
}

func (propertySpecCodec) Unmarshal(bs []byte) (PropertySpec, int, error) {
	var v PropertySpec
	d := decoder{bs: bs}
	v.Type = d.str()
	v.Enum = d.strs()
	return v, d.n, d.err
}

func (c propertySpecCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// PropertySpecMapBinco serializes a property map with sorted keys.
var PropertySpecMapBinco = binco2.SortedStringMap(PropertySpecBinco)

// NodeTypeSpecBinco serializes one node type constraint.
var NodeTypeSpecBinco binco.Serializer[NodeTypeSpec] = nodeTypeSpecCodec{}

type nodeTypeSpecCodec struct{}

func (nodeTypeSpecCodec) Size(v NodeTypeSpec) int {
	return sizeStrs(v.Required) + PropertySpecMapBinco.Size(v.Properties) + sizeStrs(v.Unique)
}

func (nodeTypeSpecCodec) Marshal(v NodeTypeSpec, bs []byte) int {
	e := encoder{bs: bs}
	e.strs(v.Required)
	e.n += PropertySpecMapBinco.Marshal(v.Properties, bs[e.n:])
	e.strs(v.Unique)
	return e.n
}

func (nodeTypeSpecCodec) Unmarshal(bs []byte) (NodeTypeSpec, int, error) {
	var v NodeTypeSpec
	d := decoder{bs: bs}
	v.Required = d.strs()
	if d.err == nil {
		var n int
		v.Properties, n, d.err = PropertySpecMapBinco.Unmarshal(d.next())
		d.n += n
	}
	v.Unique = d.strs()
	return v, d.n, d.err
}

func (c nodeTypeSpecCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// NodeTypeSpecMapBinco serializes a node type map with sorted keys.
var NodeTypeSpecMapBinco = binco2.SortedStringMap(NodeTypeSpecBinco)

// EdgeTypeSpecBinco serializes one edge type constraint.
var EdgeTypeSpecBinco binco.Serializer[EdgeTypeSpec] = edgeTypeSpecCodec{}

type edgeTypeSpecCodec struct{}

func (edgeTypeSpecCodec) Size(v EdgeTypeSpec) int {
	return sizeStrs(v.From) + sizeStrs(v.To) + sizeStrs(v.Required) + varint.Int.Size(v.MaxPerPair)
}

func (edgeTypeSpecCodec) Marshal(v EdgeTypeSpec, bs []byte) int {
	e := encoder{bs: bs}
	e.strs(v.From)
	e.strs(v.To)
	e.strs(v.Required)
	e.int(v.MaxPerPair)
	return e.n
}

func (edgeTypeSpecCodec) Unmarshal(bs []byte) (EdgeTypeSpec, int, error) {
	var v EdgeTypeSpec
	d := decoder{bs: bs}
	v.From = d.strs()
	v.To = d.strs()
	v.Required = d.strs()
	v.MaxPerPair = d.int()
	return v, d.n, d.err
}

func (c edgeTypeSpecCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// EdgeTypeSpecMapBinco serializes an edge type map with sorted keys.
var EdgeTypeSpecMapBinco = binco2.SortedStringMap(EdgeTypeSpecBinco)

// SchemaBinco serializes the schema contract.
var SchemaBinco binco.Serializer[Schema] = schemaCodec{}

type schemaCodec struct{}

func (schemaCodec) Size(v Schema) int {
	return NodeTypeSpecMapBinco.Size(v.NodeTypes) + EdgeTypeSpecMapBinco.Size(v.EdgeTypes)
}

func (schemaCodec) Marshal(v Schema, bs []byte) int {
	e := encoder{bs: bs}
	e.n += NodeTypeSpecMapBinco.Marshal(v.NodeTypes, bs[e.n:])
	e.n += EdgeTypeSpecMapBinco.Marshal(v.EdgeTypes, bs[e.n:])
	return e.n
}

func (schemaCodec) Unmarshal(bs []byte) (Schema, int, error) {
	var v Schema
	d := decoder{bs: bs}
	var n int
	v.NodeTypes, n, d.err = NodeTypeSpecMapBinco.Unmarshal(d.next())
	d.n += n
	if d.err == nil {
		v.EdgeTypes, n, d.err = EdgeTypeSpecMapBinco.Unmarshal(d.next())
		d.n += n
	}
	return v, d.n, d.err
}

func (c schemaCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}
