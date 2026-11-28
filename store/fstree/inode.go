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

// The inode record uses a fixed, hand-written binary layout instead of gob. gob
// embedded type descriptors in every stream, which made the persisted value
// larger, opaque to other tools and dependent on Go's reflection rules; this
// layout is versioned, exact-size and readable from any language.
//
// Version 1, all integers big-endian:
//
//	 0   1  version      0x01
//	 1   8  ino          uint64
//	 9   4  mode         uint32 (os.FileMode bits)
//	13   8  nlink        uint64
//	21   8  size         int64
//	29  12  ctime        int64 seconds | uint32 nanoseconds
//	41  12  atime        int64 seconds | uint32 nanoseconds
//	53  12  mtime        int64 seconds | uint32 nanoseconds
//	65   4  uid          uint32
//	69   4  gid          uint32
//	73   4  childCount   uint32
//	77   …  children     nameLen uint32 | name bytes | ino uint64
const (
	// inodeRecordVersion is the persisted revision of the layout above. An
	// unknown revision is refused rather than reinterpreted.
	inodeRecordVersion = 1

	// inodeFixedSize is the encoded size of every field before the children.
	inodeFixedSize = 77

	// inodeChildMinSize is the smallest possible child record: a zero-length name
	// and its inode number.
	inodeChildMinSize = 4 + 8

	// inodeFormatKey records which inode record layout a filesystem uses. It was
	// introduced when the gob encoding was replaced, so a filesystem written by an
	// older build (no marker) is refused instead of being decoded as binary.
	inodeFormatKey = "inode_format"

	// inodeFormatBinary is the value written by this build.
	inodeFormatBinary = "bin1"
)

// appendInodeTime writes one timestamp as seconds and nanoseconds.
func appendInodeTime(dst []byte, t time.Time) []byte {
	var buf [12]byte
	binary.BigEndian.PutUint64(buf[:8], uint64(t.Unix()))
	binary.BigEndian.PutUint32(buf[8:], uint32(t.Nanosecond()))
	return append(dst, buf[:]...)
}

// readInodeTime reads one timestamp, rejecting a nanosecond field outside a
// second so a corrupt record cannot produce a nonsensical time.
func readInodeTime(data []byte) (time.Time, error) {
	if len(data) < 12 {
		return time.Time{}, fmt.Errorf("fstree: truncated inode timestamp")
	}
	sec := int64(binary.BigEndian.Uint64(data[:8]))
	nano := int64(binary.BigEndian.Uint32(data[8:]))
	if nano < 0 || nano >= int64(time.Second) {
		return time.Time{}, fmt.Errorf("fstree: invalid inode timestamp nanoseconds %d", nano)
	}
	return time.Unix(sec, nano), nil
}

// encodeInode serializes an inode with the layout above. The children keep their
// order, so the encoding is exact for a given inode and never depends on map
// iteration.
func encodeInode(n *iNode) ([]byte, error) {
	if n == nil {
		return nil, errNilNode
	}
	size := inodeFixedSize
	for _, child := range n.Children {
		if child == nil {
			return nil, fmt.Errorf("fstree: inode %d has a nil child entry", n.Ino)
		}
		size += 4 + len(child.Name) + 8
	}

	dst := make([]byte, 0, size)
	dst = append(dst, inodeRecordVersion)
	var buf [8]byte
	putU64 := func(v uint64) { binary.BigEndian.PutUint64(buf[:], v); dst = append(dst, buf[:]...) }
	putU32 := func(v uint32) { binary.BigEndian.PutUint32(buf[:4], v); dst = append(dst, buf[:4]...) }

	putU64(n.Ino)
	putU32(uint32(n.Mode))
	putU64(n.Nlink)
	putU64(uint64(n.Size))
	dst = appendInodeTime(dst, n.ctime)
	dst = appendInodeTime(dst, n.atime)
	dst = appendInodeTime(dst, n.mtime)
	putU32(n.Uid)
	putU32(n.Gid)
	putU32(uint32(len(n.Children)))
	for _, child := range n.Children {
		putU32(uint32(len(child.Name)))
		dst = append(dst, child.Name...)
		putU64(child.Ino)
	}
	return dst, nil
}

// decodeInode parses an inode record produced by encodeInode. Every length is
// checked against the input before it is used, so a truncated or hostile record
// fails with an error instead of a panic or a huge allocation.
func decodeInode(data []byte, n *iNode) error {
	if n == nil {
		return errNilNode
	}
	if len(data) < inodeFixedSize {
		return fmt.Errorf("fstree: inode record is %d bytes, need at least %d", len(data), inodeFixedSize)
	}
	if data[0] != inodeRecordVersion {
		return fmt.Errorf("%w: inode record version %d, this build reads %d",
			ErrIncompatibleVersion, data[0], inodeRecordVersion)
	}
	off := 1
	take := func(size int) []byte {
		out := data[off : off+size]
		off += size
		return out
	}
	u64 := func() uint64 { return binary.BigEndian.Uint64(take(8)) }
	u32 := func() uint32 { return binary.BigEndian.Uint32(take(4)) }

	n.Ino = u64()
	n.Mode = os.FileMode(u32())
	n.Nlink = u64()
	n.Size = int64(u64())
	var err error
	if n.ctime, err = readInodeTime(take(12)); err != nil {
		return err
	}
	if n.atime, err = readInodeTime(take(12)); err != nil {
		return err
	}
	if n.mtime, err = readInodeTime(take(12)); err != nil {
		return err
	}
	n.Uid = u32()
	n.Gid = u32()
	childCount := u32()

	remaining := len(data) - off
	if int(childCount)*inodeChildMinSize > remaining {
		return fmt.Errorf("fstree: inode record claims %d children in %d bytes", childCount, remaining)
	}
	var children entries
	if childCount > 0 {
		children = make(entries, 0, childCount)
		for i := uint32(0); i < childCount; i++ {
			if len(data)-off < 4 {
				return fmt.Errorf("fstree: truncated child name length")
			}
			nameLen := int(binary.BigEndian.Uint32(take(4)))
			if nameLen < 0 || len(data)-off < nameLen+8 {
				return fmt.Errorf("fstree: child name of %d bytes exceeds the record", nameLen)
			}
			name := string(take(nameLen))
			children = append(children, &entry{Name: name, Ino: u64()})
		}
	}
	if off != len(data) {
		return fmt.Errorf("fstree: %d trailing bytes after the inode record", len(data)-off)
	}
	n.Children = children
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
