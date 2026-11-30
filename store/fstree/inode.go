package fstree

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/malivvan/binco"
	"github.com/malivvan/binco/pkg/byte/values"
	"github.com/malivvan/binco/pkg/byte/varint"

	binco2 "github.com/malivvan/tempest/internal/binco"
)

var errNilNode = errors.New("nil node")

// An iNode represents the basic metadata of a file.
type iNode struct {
	Ino   uint64
	Mode  os.FileMode
	Nlink uint64
	Size  int64

	ctime time.Time // creation time
	atime time.Time // access time
	mtime time.Time // modification time

	Uid uint32
	Gid uint32

	Children entries

	// Transient directory-entry tracking for the dirents bucket. These are
	// never gob-encoded.
	dirSyncAll bool
	dirChanged map[string]uint64
	dirRemoved map[string]struct{}
}

// Ctime returns the creation time of the inode.
func (n *iNode) Ctime() time.Time { return n.ctime }

// Atime returns the access time of the inode.
func (n *iNode) Atime() time.Time { return n.atime }

// Mtime returns the modification time of the inode.
func (n *iNode) Mtime() time.Time { return n.mtime }

// SetCtime sets the creation time of the inode.
func (n *iNode) SetCtime(t time.Time) { n.ctime = t }

// SetAtime sets the access time of the inode.
func (n *iNode) SetAtime(t time.Time) { n.atime = t }

// SetMtime sets the modification time of the inode.
func (n *iNode) SetMtime(t time.Time) { n.mtime = t }

// The inode record is a versioned binco encoding. The record is positional and
// exact-size, so it stays readable from other languages through the binco
// format, and a new layout bumps inodeRecordVersion instead of being
// reinterpreted.
//
// Version 2:
//
//	version[1] | ino | mode | nlink | size | ctime | atime | mtime |
//	uid | gid | childCount | (name | ino)...
//
// A timestamp is its Unix seconds followed by its nanosecond offset. Children
// keep their order.
const (
	// inodeRecordVersion is the persisted revision of the layout above. An
	// unknown revision is refused rather than reinterpreted.
	inodeRecordVersion = 1
)

// inodeBinco serializes one inode record.
var inodeBinco binco.Serializer[iNode] = inodeCodec{}

type inodeCodec struct{}

func (inodeCodec) Size(n iNode) int {
	size := 1 + varint.Uint64.Size(n.Ino) + varint.Uint32.Size(uint32(n.Mode)) +
		varint.Uint64.Size(n.Nlink) + varint.Int64.Size(n.Size)
	size += inodeTimeSize(n.ctime) + inodeTimeSize(n.atime) + inodeTimeSize(n.mtime)
	size += varint.Uint32.Size(n.Uid) + varint.Uint32.Size(n.Gid) +
		varint.Uint64.Size(uint64(len(n.Children)))
	for _, child := range n.Children {
		if child == nil {
			continue
		}
		size += values.String.Size(child.Name) + varint.Uint64.Size(child.Ino)
	}
	return size
}

func inodeTimeSize(t time.Time) int {
	return varint.Int64.Size(t.Unix()) + varint.Uint32.Size(uint32(t.Nanosecond()))
}

func (inodeCodec) Marshal(n iNode, bs []byte) int {
	bs[0] = inodeRecordVersion
	off := 1
	off += varint.Uint64.Marshal(n.Ino, bs[off:])
	off += varint.Uint32.Marshal(uint32(n.Mode), bs[off:])
	off += varint.Uint64.Marshal(n.Nlink, bs[off:])
	off += varint.Int64.Marshal(n.Size, bs[off:])
	off += marshalInodeTime(n.ctime, bs[off:])
	off += marshalInodeTime(n.atime, bs[off:])
	off += marshalInodeTime(n.mtime, bs[off:])
	off += varint.Uint32.Marshal(n.Uid, bs[off:])
	off += varint.Uint32.Marshal(n.Gid, bs[off:])
	off += varint.Uint64.Marshal(uint64(len(n.Children)), bs[off:])
	for _, child := range n.Children {
		if child == nil {
			continue
		}
		off += values.String.Marshal(child.Name, bs[off:])
		off += varint.Uint64.Marshal(child.Ino, bs[off:])
	}
	return off
}

func marshalInodeTime(t time.Time, bs []byte) int {
	n := varint.Int64.Marshal(t.Unix(), bs)
	n += varint.Uint32.Marshal(uint32(t.Nanosecond()), bs[n:])
	return n
}

func (inodeCodec) Unmarshal(bs []byte) (n iNode, used int, err error) {
	if len(bs) == 0 {
		return n, 0, fmt.Errorf("fstree: inode record is empty")
	}
	if bs[0] != inodeRecordVersion {
		return n, 0, fmt.Errorf("%w: inode record version %d, this build reads %d",
			ErrIncompatibleVersion, bs[0], inodeRecordVersion)
	}
	used = 1
	var n1 int
	if n.Ino, n1, err = varint.Uint64.Unmarshal(bs[used:]); err != nil {
		return n, 0, err
	}
	used += n1
	var mode uint32
	if mode, n1, err = varint.Uint32.Unmarshal(bs[used:]); err != nil {
		return n, 0, err
	}
	used += n1
	n.Mode = os.FileMode(mode)
	if n.Nlink, n1, err = varint.Uint64.Unmarshal(bs[used:]); err != nil {
		return n, 0, err
	}
	used += n1
	if n.Size, n1, err = varint.Int64.Unmarshal(bs[used:]); err != nil {
		return n, 0, err
	}
	used += n1
	if n.ctime, n1, err = unmarshalInodeTime(bs[used:]); err != nil {
		return n, 0, err
	}
	used += n1
	if n.atime, n1, err = unmarshalInodeTime(bs[used:]); err != nil {
		return n, 0, err
	}
	used += n1
	if n.mtime, n1, err = unmarshalInodeTime(bs[used:]); err != nil {
		return n, 0, err
	}
	used += n1
	if n.Uid, n1, err = varint.Uint32.Unmarshal(bs[used:]); err != nil {
		return n, 0, err
	}
	used += n1
	if n.Gid, n1, err = varint.Uint32.Unmarshal(bs[used:]); err != nil {
		return n, 0, err
	}
	used += n1
	count, n1, err := varint.Uint64.Unmarshal(bs[used:])
	if err != nil {
		return n, 0, err
	}
	used += n1
	if count > uint64(len(bs)-used) {
		return n, 0, fmt.Errorf("fstree: inode record claims %d children in %d bytes", count, len(bs)-used)
	}
	if count > 0 {
		n.Children = make(entries, 0, count)
		for i := uint64(0); i < count; i++ {
			name, n1, err := values.String.Unmarshal(bs[used:])
			if err != nil {
				return n, 0, fmt.Errorf("fstree: truncated child name: %w", err)
			}
			used += n1
			ino, n1, err := varint.Uint64.Unmarshal(bs[used:])
			if err != nil {
				return n, 0, fmt.Errorf("fstree: truncated child inode: %w", err)
			}
			used += n1
			n.Children = append(n.Children, &entry{Name: name, Ino: ino})
		}
	}
	return n, used, nil
}

func unmarshalInodeTime(bs []byte) (time.Time, int, error) {
	sec, n, err := varint.Int64.Unmarshal(bs)
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("fstree: truncated inode timestamp: %w", err)
	}
	nano, n1, err := varint.Uint32.Unmarshal(bs[n:])
	if err != nil {
		return time.Time{}, 0, fmt.Errorf("fstree: truncated inode timestamp: %w", err)
	}
	if nano >= uint32(time.Second) {
		return time.Time{}, 0, fmt.Errorf("fstree: invalid inode timestamp nanoseconds %d", nano)
	}
	return time.Unix(sec, int64(nano)), n + n1, nil
}

func (c inodeCodec) Skip(bs []byte) (int, error) {
	_, n, err := c.Unmarshal(bs)
	return n, err
}

// encodeInode serializes an inode with the binco layout above. The children
// keep their order, so the encoding is exact for a given inode.
func encodeInode(n *iNode) ([]byte, error) {
	if n == nil {
		return nil, errNilNode
	}
	return binco2.Encode(inodeBinco, *n)
}

// decodeInode parses an inode record produced by encodeInode. Every length is
// checked, so a truncated or hostile record fails with an error.
func decodeInode(data []byte, n *iNode) error {
	if n == nil {
		return errNilNode
	}
	decoded, err := binco2.Decode(inodeBinco, data)
	if err != nil {
		return err
	}
	*n = decoded
	return nil
}

// os.FileInfo implementation
type inodeinfo struct {
	name string
	node *iNode
}

func (info inodeinfo) Name() string {
	return info.name
}

func (info inodeinfo) IsDir() bool {
	return info.node.IsDir()
}

func (info inodeinfo) Mode() os.FileMode {
	return info.node.Mode
}

func (info inodeinfo) ModTime() time.Time {
	return info.node.Mtime()
}

func (info inodeinfo) Size() int64 {
	return info.node.Size
}

func (info inodeinfo) Sys() interface{} {
	return info.node
}

func i2b(i uint64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], i)
	return b[:]
}

func b2i(data []byte) uint64 {
	return binary.BigEndian.Uint64(data)
}

type entry struct {
	Name string
	Ino  uint64
}

func (e *entry) String() string {
	return fmt.Sprintf("%q:%d", e.Name, e.Ino)
}

type entries []*entry

func (e entries) String() string {
	var out []string
	for _, entry := range e {
		out = append(out, entry.String())
	}
	return fmt.Sprintf("entries[%s]", strings.Join(out, ","))
}

func (e entries) Len() int           { return len(e) }
func (e entries) Swap(i, j int)      { e[i], e[j] = e[j], e[i] }
func (e entries) Less(i, j int) bool { return e[i].Name < e[j].Name }

func newInode(mode os.FileMode) *iNode {
	now := time.Now()
	return &iNode{
		atime:      now,
		mtime:      now,
		ctime:      now,
		Mode:       mode,
		dirSyncAll: mode&os.ModeDir != 0,
	}
}

func copyInode(source *iNode) *iNode {
	target := &iNode{
		Ino:      source.Ino,
		Mode:     source.Mode,
		Nlink:    source.Nlink,
		Size:     source.Size,
		Uid:      source.Uid,
		Gid:      source.Gid,
		Children: make(entries, len(source.Children)),
	}
	target.SetCtime(source.Ctime())
	target.SetAtime(source.Atime())
	target.SetMtime(source.Mtime())
	target.dirSyncAll = target.IsDir()

	for i := range source.Children {
		target.Children[i] = &entry{
			Name: source.Children[i].Name,
			Ino:  source.Children[i].Ino,
		}
	}

	return target
}

// Adds a child to the node with the given `name` and `ino`.
// If there is a child that already has that name present, it
// is replaced and it's ino is returned.
func (n *iNode) Link(name string, ino uint64) (uint64, error) {
	if !n.IsDir() {
		return 0, syscall.ENOTDIR
	}

	x := sort.Search(len(n.Children), func(i int) bool {
		return n.Children[i].Name >= name
	})

	if x == len(n.Children) || n.Children[x].Name != name {
		n.Children = append(n.Children, nil)
		copy(n.Children[x+1:], n.Children[x:])
		n.Children[x] = &entry{name, 0}
	}

	// swap the ino in the entry for the ino provided (0 if we just created it)
	ino, n.Children[x].Ino = n.Children[x].Ino, ino
	n.trackDirChange(name, n.Children[x].Ino)
	n.modified()
	return ino, nil
}

// trackDirChange records that name now maps to ino in a directory.
func (n *iNode) trackDirChange(name string, ino uint64) {
	if n.dirRemoved != nil {
		delete(n.dirRemoved, name)
	}
	if n.dirChanged == nil {
		n.dirChanged = make(map[string]uint64)
	}
	n.dirChanged[name] = ino
}

// trackDirRemove records that name was unlinked from a directory.
func (n *iNode) trackDirRemove(name string) {
	if n.dirChanged != nil {
		delete(n.dirChanged, name)
	}
	if n.dirRemoved == nil {
		n.dirRemoved = make(map[string]struct{})
	}
	n.dirRemoved[name] = struct{}{}
}

func (n *iNode) Unlink(name string) (uint64, error) {

	x := sort.Search(len(n.Children), func(i int) bool {
		return n.Children[i].Name >= name
	})
	if x == len(n.Children) || n.Children[x].Name != name {
		return 0, syscall.ENOENT // os.ErrNotExist
	}
	old := n.Children[x].Ino
	n.trackDirRemove(n.Children[x].Name)
	copy(n.Children[x:], n.Children[x+1:])
	n.Children = n.Children[:len(n.Children)-1]
	n.modified()
	return old, nil
}

func (f *fsBucket) decodeNode(ino uint64, node *iNode) error {
	if f == nil || f.inodes == nil {
		panic("nil bucket")
	}
	if node == nil {
		return errNilNode
	}
	data := f.inodes.Get(i2b(ino))
	if len(data) == 0 {
		return os.ErrNotExist
	}
	plain, err := f.enc.openMetadata(data)
	if err != nil {
		return err
	}
	if err := decodeInode(plain, node); err != nil {
		return err
	}
	if node.IsDir() {
		return f.decodeDirents(ino, node)
	}
	return nil
}

// decodeRawNode decodes an unsealed inode record. It is used only to migrate the
// system inodes of an otherwise empty plaintext filesystem.
func (f *fsBucket) decodeRawNode(ino uint64, node *iNode) error {
	if f == nil || f.inodes == nil {
		panic("nil bucket")
	}
	if node == nil {
		return errNilNode
	}
	data := f.inodes.Get(i2b(ino))
	if len(data) == 0 {
		return os.ErrNotExist
	}
	return decodeInode(data, node)
}

func (f *fsBucket) encodeNode(ino uint64, node *iNode) error {
	if f == nil || f.inodes == nil {
		panic("nil bucket")
	}
	if node == nil {
		return errNilNode
	}
	encoded := node
	if node.IsDir() {
		if err := f.syncDirents(ino, node); err != nil {
			return err
		}
		// Entries live in the dirents bucket; keep the inode blob small.
		blob := *node
		blob.Children = nil
		encoded = &blob
	}

	raw, err := encodeInode(encoded)
	if err != nil {
		return err
	}
	data, err := f.enc.sealMetadata(raw)
	if err != nil {
		return err
	}
	return f.inodes.Put(i2b(ino), data)
}

func (n *iNode) IsDir() bool {
	return os.ModeDir&n.Mode != 0
}

func (n *iNode) accessed() {
	n.SetAtime(time.Now())
}

func (n *iNode) modified() {
	now := time.Now()
	n.SetAtime(now)
	n.SetMtime(now)
}

func (n *iNode) countUp() uint64 {
	n.Nlink++
	n.accessed() // (I don't think link count mod counts as node mod )
	return n.Nlink
}

func (n *iNode) countDown() uint64 {
	if n.Nlink == 0 {
		panic(fmt.Sprintf("inode %d negative link count", n.Ino))
	}
	n.Nlink--
	n.accessed() // (I don't think link count mod counts as node mod )
	return n.Nlink
}
