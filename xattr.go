package ext4

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"slices"
	"strings"
)

const (
	xattrMagic      = 0xEA020000
	xattrHeaderSize = 32 // of a block
	xattrEntrySize  = 16
	xattrInlineName = "data"
	maxXattrValue   = 1 << 16 // as Linux has it

	xattrIndexUser       = 1
	xattrIndexACL        = 2
	xattrIndexDefaultACL = 3
	xattrIndexTrusted    = 4
	xattrIndexSecurity   = 6
	xattrIndexSystem     = 7
	xattrIndexRichACL    = 8

	flagEAInode = 0x200000
)

// xattrPrefixes are what begins a name, by its index. That of an ACL is all there is.
var xattrPrefixes = map[uint8]string{
	xattrIndexUser:       "user.",
	xattrIndexACL:        "system.posix_acl_access",
	xattrIndexDefaultACL: "system.posix_acl_default",
	xattrIndexTrusted:    "trusted.",
	xattrIndexSecurity:   "security.",
	xattrIndexSystem:     "system.",
	xattrIndexRichACL:    "system.richacl",
}

type xattrEntry struct {
	index     uint8
	name      string // without its prefix
	off       int
	inum      uint32 // of the inode that is the value, or 0
	size      uint32
	entriesAt int // where values may begin, which is after all entries
}

// parseXattrs reads the entries from at. What they say of values is not checked.
func parseXattrs(area []byte, at int, where string) ([]xattrEntry, error) {
	le := binary.LittleEndian
	var out []xattrEntry
	for {
		if at+4 > len(area) {
			return nil, corrupt("xattrs in %s are not terminated", where)
		}
		if le.Uint32(area[at:]) == 0 {
			break
		}
		entry := area[at:]
		if len(entry) < xattrEntrySize || len(entry) < xattrEntrySize+int(entry[0]) {
			return nil, corrupt("xattr runs past %s", where)
		}
		end := xattrEntrySize + int(entry[0])
		out = append(out, xattrEntry{index: entry[1], name: string(entry[xattrEntrySize:end]),
			off: int(le.Uint16(entry[2:])), inum: le.Uint32(entry[4:]), size: le.Uint32(entry[8:])})
		at += (end + 3) &^ 3
	}
	for i := range out {
		out[i].entriesAt = at + 4
	}
	return out, nil
}

// value is where in area it is.
func (e *xattrEntry) value(area []byte) ([]byte, error) {
	if e.size == 0 {
		return []byte{}, nil
	}
	end := uint64(e.off) + uint64(e.size)
	if e.off < e.entriesAt || end > uint64(len(area)) {
		return nil, corrupt("xattr of %d bytes at %d", e.size, e.off)
	}
	return area[e.off:end:end], nil
}

// inodeXattrs are the xattrs in the inode, what their offsets count in, and where in the image
// that is.
func (f *File) inodeXattrs() ([]xattrEntry, []byte, int64, error) {
	fs, le := f.fs, binary.LittleEndian
	if fs.inodeSize == oldInodeSize {
		return nil, nil, 0, nil
	}
	inode := make([]byte, fs.inodeSize)
	if err := fs.readAt(inode, f.off); err != nil {
		return nil, nil, 0, err
	}
	extra := int(le.Uint16(inode[oldInodeSize:]))
	if extra == 0 {
		return nil, nil, 0, nil
	}
	start := oldInodeSize + extra
	if start > len(inode) || start%4 != 0 {
		return nil, nil, 0, corrupt("extra inode size %d", extra)
	}
	area := inode[start:]
	if len(area) < 8 || le.Uint32(area) == 0 {
		return nil, nil, 0, nil
	}
	if le.Uint32(area) != xattrMagic {
		return nil, nil, 0, corrupt("in-inode xattr magic %#x", le.Uint32(area))
	}
	// Value offsets count from the first entry.
	area = area[4:]
	list, err := parseXattrs(area, 0, "the inode")
	return list, area, f.off + int64(start+4), err
}

// blockXattrs are those in the inode's xattr block, and the block.
func (f *File) blockXattrs() ([]xattrEntry, []byte, error) {
	if f.xattrBlock == 0 {
		return nil, nil, nil
	}
	b := make([]byte, f.fs.blockSize)
	if err := f.fs.readBlock(b, f.xattrBlock); err != nil {
		return nil, nil, err
	}
	le := binary.LittleEndian
	if le.Uint32(b) != xattrMagic || le.Uint32(b[8:]) != 1 {
		return nil, nil, corrupt("block %d is not of xattrs", f.xattrBlock)
	}
	list, err := parseXattrs(b, xattrHeaderSize, "its block")
	return list, b, err
}

// inlineXattr is what inline data has past i_block: the value of the xattr
// system.data in the inode, and where in the image that is. Both are empty if
// there is no such xattr. The checks are the kernel's check_xattrs.
func (f *File) inlineXattr() ([]byte, Extent, error) {
	if !f.fs.incompat(incompatInlineData) {
		return nil, Extent{}, corrupt("inline data without the inline_data feature")
	}
	list, area, at, err := f.inodeXattrs()
	if err != nil {
		return nil, Extent{}, err
	}
	var found *xattrEntry
	for i, e := range list {
		if e.index == xattrIndexSystem && e.name == xattrInlineName {
			if found != nil {
				return nil, Extent{}, corrupt("two inline data xattrs")
			}
			found = &list[i]
		}
	}
	switch {
	case found == nil:
		return nil, Extent{}, nil
	case found.inum != 0:
		return nil, Extent{}, corrupt("inline data in another inode, %d", found.inum)
	case found.size == 0:
		return nil, Extent{}, nil
	}
	v, err := found.value(area)
	if err != nil {
		return nil, Extent{}, fmt.Errorf("inline data: %w", err)
	}
	return v, Extent{at + int64(found.off), int64(found.size)}, nil
}

// Xattrs are the extended attributes, by their full names, such as
// "security.selinux". Values are as Linux's getxattr has them, which for an ACL is
// not how it is stored. The one that holds inline data is left out.
func (f *File) Xattrs() (map[string][]byte, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	out, err := f.xattrs()
	if err != nil {
		return nil, fmt.Errorf("inode %d: %w", f.Inode, err)
	}
	return out, nil
}

func (f *File) xattrs() (map[string][]byte, error) {
	out := map[string][]byte{}
	add := func(list []xattrEntry, area []byte) error {
		for _, e := range list {
			if e.index == xattrIndexSystem && e.name == xattrInlineName {
				continue
			}
			prefix, ok := xattrPrefixes[e.index]
			if !ok {
				return fmt.Errorf("%w: xattr %q of index %d", ErrUnsupported, e.name, e.index)
			}
			name := prefix + e.name
			if _, ok := out[name]; ok {
				return corrupt("two xattrs %q", name)
			}
			var v []byte
			var err error
			if e.inum != 0 {
				v, err = f.fs.xattrInode(e)
			} else {
				v, err = e.value(area)
			}
			if err == nil && (e.index == xattrIndexACL || e.index == xattrIndexDefaultACL) {
				v, err = aclFromDisk(v)
			}
			if err != nil {
				return fmt.Errorf("xattr %q: %w", name, err)
			}
			out[name] = v
		}
		return nil
	}
	list, area, _, err := f.inodeXattrs()
	if err != nil {
		return nil, err
	}
	if err := add(list, area); err != nil {
		return nil, err
	}
	if list, area, err = f.blockXattrs(); err != nil {
		return nil, err
	}
	return out, add(list, area)
}

// xattrInode reads a value that is the content of an inode of its own, by the ea_inode feature.
func (fs *FS) xattrInode(e xattrEntry) ([]byte, error) {
	if !fs.incompat(incompatEAInode) {
		return nil, corrupt("value in inode %d without the ea_inode feature", e.inum)
	}
	f, err := (&inodeReader{fs: fs}).read(e.inum)
	if err != nil {
		return nil, err
	}
	if f.flags&flagEAInode == 0 || f.Size != int64(e.size) || e.size > maxXattrValue {
		return nil, corrupt("value of %d bytes in inode %d", e.size, e.inum)
	}
	r, err := f.Open()
	if err != nil {
		return nil, err
	}
	b := make([]byte, e.size)
	_, err = io.ReadFull(r, b)
	return b, err
}

// An ACL is a version and then entries of a tag, permissions and an ID. As stored only a named
// user's or group's has the ID.
const (
	aclDiskVersion = 1
	aclVersion     = 2

	aclOwner      = 0x01
	aclUser       = 0x02
	aclOwnerGroup = 0x04
	aclGroup      = 0x08
	aclMask       = 0x10
	aclOther      = 0x20
)

func aclFromDisk(b []byte) ([]byte, error) {
	le := binary.LittleEndian
	if len(b) < 4 || le.Uint32(b) != aclDiskVersion {
		return nil, corrupt("not an ACL")
	}
	out := le.AppendUint32(nil, aclVersion)
	for b = b[4:]; len(b) > 0; {
		if len(b) < 4 {
			return nil, corrupt("part of an ACL's entry")
		}
		id := uint32(math.MaxUint32)
		n := 4
		switch tag := le.Uint16(b); tag {
		case aclUser, aclGroup:
			if n = 8; len(b) < n {
				return nil, corrupt("part of an ACL's entry")
			}
			id = le.Uint32(b[4:])
		case aclOwner, aclOwnerGroup, aclMask, aclOther:
		default:
			return nil, corrupt("an ACL's entry of tag %#x", tag)
		}
		out = le.AppendUint32(append(out, b[:4]...), id)
		b = b[n:]
	}
	return out, nil
}

// aclToDisk takes only what Linux would.
func aclToDisk(b []byte) ([]byte, error) {
	if len(b) < 4 || len(b)%8 != 4 || le.Uint32(b) != aclVersion {
		return nil, errors.New("not an ACL")
	}
	out := le.AppendUint32(nil, aclDiskVersion)
	var has, last uint16
	for e := range slices.Chunk(b[4:], 8) {
		tag := le.Uint16(e)
		named := tag == aclUser || tag == aclGroup
		switch {
		case !named && tag != aclOwner && tag != aclOwnerGroup && tag != aclMask && tag != aclOther:
			return nil, fmt.Errorf("an ACL's entry of tag %#x", tag)
		case tag < last || tag == last && !named:
			return nil, errors.New("an ACL's entries are out of order")
		case le.Uint16(e[2:]) > 7:
			return nil, fmt.Errorf("an ACL's entry of permissions %#o", le.Uint16(e[2:]))
		case named && le.Uint32(e[4:]) == math.MaxUint32:
			return nil, errors.New("an ACL's entry has no ID")
		}
		has, last = has|tag, tag
		if out = append(out, e[:4]...); named {
			out = append(out, e[4:]...)
		}
	}
	need := uint16(aclOwner | aclOwnerGroup | aclOther)
	if has&(aclUser|aclGroup) != 0 {
		need |= aclMask
	}
	if has&need != need {
		return nil, errors.New("an ACL lacks an entry it must have")
	}
	return out, nil
}

type xattr struct {
	index uint8
	name  string
	value []byte
}

// size is what it takes of where it is.
func (x xattr) size() int { return (xattrEntrySize+len(x.name)+3)&^3 + (len(x.value)+3)&^3 }

// storedXattrs are in the order a block must have.
func storedXattrs(m map[string][]byte) ([]xattr, error) {
	var out []xattr
	for _, full := range slices.Sorted(maps.Keys(m)) {
		x := xattr{value: m[full]}
		for _, i := range []uint8{xattrIndexUser, xattrIndexTrusted, xattrIndexSecurity} {
			if name, ok := strings.CutPrefix(full, xattrPrefixes[i]); ok && name != "" {
				x.index, x.name = i, name
			}
		}
		for _, i := range []uint8{xattrIndexACL, xattrIndexDefaultACL} {
			if full != xattrPrefixes[i] {
				continue
			}
			var err error
			if x.value, err = aclToDisk(x.value); err != nil {
				return nil, fmt.Errorf("%s: %w", full, err)
			}
			x.index = i
		}
		if x.index == 0 || len(full) > maxName || strings.Contains(full, "\x00") {
			return nil, fmt.Errorf("an extended attribute cannot be named %.300q", full)
		}
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b xattr) int {
		return cmp.Or(cmp.Compare(a.index, b.index), cmp.Compare(len(a.name), len(b.name)), strings.Compare(a.name, b.name))
	})
	return out, nil
}

// setXattrs puts in the inode what fits there, and the rest in a block that has yet to be placed.
func (b *builder) setXattrs(n *inode) error {
	list, err := storedXattrs(n.a.Xattrs)
	if err != nil {
		return err
	}
	const from = oldInodeSize + newExtraSize + 4
	var in, out []xattr
	inLeft, outLeft := newInodeSize-from-4, int(b.bs)-xattrHeaderSize-4
	for _, x := range list {
		if x.size() <= inLeft {
			inLeft -= x.size()
			in = append(in, x)
			continue
		}
		if outLeft -= x.size(); outLeft < 0 {
			return errors.New("its extended attributes are more than a block holds")
		}
		out = append(out, x)
	}
	if in != nil {
		n.inXattrs = make([]byte, newInodeSize-from+4)
		le.PutUint32(n.inXattrs, xattrMagic)
		writeXattrs(n.inXattrs[4:], 0, in)
	}
	if out != nil {
		x := make([]byte, b.bs)
		le.PutUint32(x, xattrMagic)
		le.PutUint32(x[0x04:], 1) // the inodes that use it
		le.PutUint32(x[0x08:], 1) // its blocks
		le.PutUint32(x[0x0C:], writeXattrs(x, xattrHeaderSize, out))
		n.outXattrs = x
	}
	return nil
}

// writeXattrs writes entries from at, and values back from the end. It returns the hash of all,
// by which Linux finds blocks that are the same.
func writeXattrs(area []byte, at int, list []xattr) uint32 {
	end := len(area)
	var all uint32
	for _, x := range list {
		e := area[at:]
		e[0], e[1] = byte(len(x.name)), x.index
		copy(e[xattrEntrySize:], x.name)
		if len(x.value) > 0 {
			end -= (len(x.value) + 3) &^ 3
			copy(area[end:], x.value)
			le.PutUint16(e[2:], uint16(end))
			le.PutUint32(e[8:], uint32(len(x.value)))
		}
		hash := x.hash()
		le.PutUint32(e[12:], hash)
		all = all<<16 ^ all>>16 ^ hash
		at += (xattrEntrySize + len(x.name) + 3) &^ 3
	}
	return all
}

func (x xattr) hash() uint32 {
	var h uint32
	for _, c := range []byte(x.name) {
		h = h<<5 ^ h>>27 ^ uint32(c)
	}
	padded := append(bytes.Clone(x.value), 0, 0, 0)
	for w := range slices.Chunk(padded[:len(padded)&^3], 4) {
		h = h<<16 ^ h>>16 ^ le.Uint32(w)
	}
	return h
}
