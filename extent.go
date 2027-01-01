package ext4

import (
	"encoding/binary"
	"fmt"
)

// Extent is a run of bytes in the image. One with an Off of -1 is in no image
// byte, and reads as zeros: a hole, or allocated but never written.
type Extent struct{ Off, Len int64 }

const (
	extentMagic     = 0xF30A
	extentEntrySize = 12 // of the header, an index and a leaf alike
	maxExtentDepth  = 5
	maxWrittenLen   = 1 << 15
	directBlocks    = 12
)

// Extents are where the file's bytes lie in the image, in file order, those next
// to each other merged. They add up to Size: the unused rest of the last block is
// left out.
//
// Blocks allocated but unwritten are not told apart from a hole, and those past
// Size are not reported: whatever the image holds there is not the file's
// content.
//
// Those of an Inline file are the bytes of its inode that hold it, so they are
// not aligned to blocks: up to 60 in i_block, and the rest in an xattr.
func (f *File) Extents() ([]Extent, error) {
	if f.Err != nil {
		return nil, f.Err
	}
	l := layout{f: f}
	if err := l.fill(); err != nil {
		return nil, fmt.Errorf("inode %d: %w", f.Inode, err)
	}
	return l.extents, nil
}

// layout gathers a file's extents.
type layout struct {
	f       *File
	blocks  uint64 // that Size covers
	pos     int64  // file offset that extents reach
	extents []Extent

	next uint64          // first logical block no node has covered yet
	seen map[uint64]bool // blocks of the map itself, to end a cycle
}

func (l *layout) add(e Extent) {
	l.pos += e.Len
	if n := len(l.extents); n > 0 && e.Off >= 0 {
		if last := &l.extents[n-1]; last.Off >= 0 && last.Off+last.Len == e.Off {
			last.Len += e.Len
			return
		}
	}
	l.extents = append(l.extents, e)
}

func (l *layout) fill() error {
	f := l.f
	if f.Inline {
		return l.inline()
	}
	if f.Size == 0 {
		return nil // whatever i_block holds: a device number, or no extent header
	}
	switch f.Mode & modeFormat {
	case modeRegular, modeDir, modeSymlink:
	default:
		return corrupt("size %d with mode %#o", f.Size, f.Mode)
	}

	l.blocks = uint64((f.Size-1)/f.fs.blockSize) + 1
	l.seen = map[uint64]bool{}
	var err error
	if f.flags&flagExtents != 0 {
		err = l.extentNode(f.iblock[:], -1, 1<<32)
	} else {
		err = l.blockMap()
	}
	if err != nil {
		return err
	}
	if l.pos < f.Size {
		l.add(Extent{-1, f.Size - l.pos})
	}
	return nil
}

func (l *layout) inline() error {
	f := l.f
	if n := min(f.Size, iblockSize); n > 0 {
		l.add(Extent{f.off + iblockOffset, n})
	}
	if f.flags&flagInlineData == 0 {
		return nil
	}
	_, value, err := f.inlineXattr()
	if err != nil {
		return err
	}
	rest := f.Size - l.pos
	if rest > value.Len {
		return corrupt("size %d is more than its inline data, %d", f.Size, l.pos+value.Len)
	}
	if rest > 0 {
		l.add(Extent{value.Off, rest})
	}
	return nil
}

// mapped adds n blocks of the image from phys as the file's blocks from logical.
func (l *layout) mapped(logical, phys, n uint64) error {
	fs := l.f.fs
	// The first data block holds the superblock, or is the boot block before it.
	if phys <= fs.firstDataBlock || phys >= fs.blockCount || n > fs.blockCount-phys {
		return corrupt("blocks %d+%d are outside the filesystem", phys, n)
	}
	n = min(n, l.blocks-logical)
	start := int64(logical) * fs.blockSize
	size := min(int64(n)*fs.blockSize, l.f.Size-start)
	off, err := fs.blockOffset(phys, size)
	if err != nil {
		return err
	}
	if start > l.pos {
		l.add(Extent{-1, start - l.pos})
	}
	l.add(Extent{off, size})
	return nil
}

// node reads a block of the map itself. Meeting one twice is a cycle, or takes
// exponential time.
func (l *layout) node(block uint64) ([]byte, error) {
	if l.seen[block] {
		return nil, corrupt("block %d is in the file's map more than once", block)
	}
	l.seen[block] = true
	b := make([]byte, l.f.fs.blockSize)
	return b, l.f.fs.readBlock(b, block)
}

// extentNode adds what a node of the extent tree covers. Its depth must be depth,
// unless that is negative, for the root; end is the first logical block of the
// node after it. The checks are the kernel's __ext4_ext_check, and that no two
// nodes overlap.
func (l *layout) extentNode(b []byte, depth int, end uint64) error {
	le := binary.LittleEndian
	entries, limit, d := int(le.Uint16(b[2:])), int(le.Uint16(b[4:])), int(le.Uint16(b[6:]))
	switch {
	case le.Uint16(b) != extentMagic:
		return corrupt("extent magic %#x", le.Uint16(b))
	case d > maxExtentDepth || depth >= 0 && d != depth:
		return corrupt("extent depth %d", d)
	case limit == 0 || limit > len(b)/extentEntrySize-1 || entries > limit || entries == 0 && d > 0:
		return corrupt("extent node of %d entries out of %d", entries, limit)
	}
	b = b[extentEntrySize:]

	for i := range entries {
		e := b[i*extentEntrySize:]
		first := uint64(le.Uint32(e))
		if first < l.next || first >= end {
			return corrupt("extent at logical block %d is out of order", first)
		}
		if first >= l.blocks {
			return nil
		}
		l.next = first

		if d > 0 {
			childEnd := end
			if i+1 < entries {
				if childEnd = uint64(le.Uint32(e[extentEntrySize:])); childEnd <= first || childEnd > end {
					return corrupt("extent index at logical block %d is out of order", childEnd)
				}
			}
			child, err := l.node(uint64(le.Uint16(e[8:]))<<32 | uint64(le.Uint32(e[4:])))
			if err != nil {
				return err
			}
			if err := l.extentNode(child, d-1, childEnd); err != nil {
				return err
			}
			continue
		}

		n := uint64(le.Uint16(e[4:]))
		unwritten := n > maxWrittenLen
		if unwritten {
			n -= maxWrittenLen
		}
		if n == 0 || n > end-first {
			return corrupt("extent at logical block %d is %d long", first, n)
		}
		l.next = first + n
		if unwritten {
			continue
		}
		if err := l.mapped(first, uint64(le.Uint16(e[6:]))<<32|uint64(le.Uint32(e[8:])), n); err != nil {
			return err
		}
	}
	return nil
}

// blockMap reads the map of ext2 and ext3: i_block has 12 direct pointers, then a
// single, a double and a triple indirect one. A zero pointer is a hole.
func (l *layout) blockMap() error {
	ptr := func(i int) uint64 { return uint64(binary.LittleEndian.Uint32(l.f.iblock[i*4:])) }
	for i := range directBlocks {
		if err := l.indirect(ptr(i), uint64(i), 1); err != nil {
			return err
		}
	}
	logical, span := uint64(directBlocks), uint64(1)
	for i := directBlocks; i < directBlocks+3; i++ {
		span *= uint64(l.f.fs.blockSize / 4)
		if err := l.indirect(ptr(i), logical, span); err != nil {
			return err
		}
		logical += span
	}
	if l.blocks > logical {
		return corrupt("size %d is more than a block map reaches", l.f.Size)
	}
	return nil
}

// indirect adds the span logical blocks under a pointer.
func (l *layout) indirect(ptr, logical, span uint64) error {
	if ptr == 0 || logical >= l.blocks {
		return nil
	}
	if span == 1 {
		return l.mapped(logical, ptr, 1)
	}
	b, err := l.node(ptr)
	if err != nil {
		return err
	}
	span /= uint64(l.f.fs.blockSize / 4)
	for ; len(b) > 0 && logical < l.blocks; b, logical = b[4:], logical+span {
		if err := l.indirect(uint64(binary.LittleEndian.Uint32(b)), logical, span); err != nil {
			return err
		}
	}
	return nil
}
