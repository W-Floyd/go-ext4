package ext4

import "encoding/binary"

const (
	xattrMagic       = 0xEA020000
	xattrEntrySize   = 16
	xattrIndexSystem = 7
	xattrInlineName  = "data"
)

// inlineXattr is what inline data has past i_block: the value of the xattr
// system.data in the inode, and where in the image that is. Both are empty if
// there is no such xattr. The checks are the kernel's check_xattrs.
func (f *File) inlineXattr() ([]byte, Extent, error) {
	fs, le := f.fs, binary.LittleEndian
	if !fs.incompat(incompatInlineData) {
		return nil, Extent{}, corrupt("inline data without the inline_data feature")
	}
	if fs.inodeSize == oldInodeSize {
		return nil, Extent{}, nil
	}
	inode := make([]byte, fs.inodeSize)
	if err := fs.readAt(inode, f.off); err != nil {
		return nil, Extent{}, err
	}
	extra := int(le.Uint16(inode[oldInodeSize:]))
	if extra == 0 {
		return nil, Extent{}, nil
	}
	start := oldInodeSize + extra
	if start > len(inode) || start%4 != 0 {
		return nil, Extent{}, corrupt("extra inode size %d", extra)
	}
	area := inode[start:]
	if len(area) < 8 || le.Uint32(area) == 0 {
		return nil, Extent{}, nil
	}
	if le.Uint32(area) != xattrMagic {
		return nil, Extent{}, corrupt("in-inode xattr magic %#x", le.Uint32(area))
	}
	// Value offsets count from the first entry.
	area = area[4:]
	start += 4

	var found []byte
	at := 0
	for {
		if at+4 > len(area) {
			return nil, Extent{}, corrupt("in-inode xattrs are not terminated")
		}
		if le.Uint32(area[at:]) == 0 {
			break
		}
		entry := area[at:]
		if len(entry) < xattrEntrySize || len(entry) < xattrEntrySize+int(entry[0]) {
			return nil, Extent{}, corrupt("in-inode xattr runs past the inode")
		}
		nameEnd := xattrEntrySize + int(entry[0])
		if entry[1] == xattrIndexSystem && string(entry[xattrEntrySize:nameEnd]) == xattrInlineName {
			if found != nil {
				return nil, Extent{}, corrupt("two inline data xattrs")
			}
			found = entry
		}
		at += (nameEnd + 3) &^ 3
	}
	if found == nil {
		return nil, Extent{}, nil
	}

	off, inum, size := int(le.Uint16(found[2:])), le.Uint32(found[4:]), le.Uint32(found[8:])
	switch {
	case inum != 0:
		return nil, Extent{}, corrupt("inline data in another inode, %d", inum)
	case size == 0:
		return nil, Extent{}, nil
	case off < at+4 || uint64(off)+uint64(size) > uint64(len(area)):
		return nil, Extent{}, corrupt("inline data xattr of %d bytes at %d", size, off)
	}
	return area[off : off+int(size)], Extent{f.off + int64(start+off), int64(size)}, nil
}
