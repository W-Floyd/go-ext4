package ext4

import (
	"bytes"
	"fmt"
	"io"
	"math"

	"encoding/binary"

	"github.com/dsoprea/go-logging"
)

const (
	ExtentMagic            = uint16(0xf30A)
	ExtentHeaderSize       = 12
	ExtentIndexAndLeafSize = 12
)

type ExtentHeaderNode struct {
	EhMagic      uint16 /* probably will support different formats */
	EhEntryCount uint16 /* number of valid entries */
	EhMax        uint16 /* capacity of store in entries */
	EhDepth      uint16 /* has tree real underlying blocks? */
	EhGeneration uint32 /* generation of the tree */
}

func (eh *ExtentHeaderNode) String() string {
	return fmt.Sprintf("ExtentHeaderNode<ENTRIES=(%d) MAX=(%d) DEPTH=(%d)>", eh.EhEntryCount, eh.EhMax, eh.EhDepth)
}

type ExtentIndexNode struct {
	EiLogicalBlock        uint32 /* index covers logical blocks from 'block' */
	EiLeafPhysicalBlockLo uint32 /* pointer to the physical block of the next level. leaf or next index could be there */
	EiLeafPhysicalBlockHi uint16 /* high 16 bits of physical block */
	EiUnused              uint16
}

func (ein *ExtentIndexNode) LeafPhysicalBlock() uint64 {
	return (uint64(ein.EiLeafPhysicalBlockHi) << 32) | uint64(ein.EiLeafPhysicalBlockLo)
}

func (ein *ExtentIndexNode) String() string {
	return fmt.Sprintf("ExtentIndexNode<FILE-LBLOCK=(%d) LEAF-PBLOCK=(%d)>", ein.EiLogicalBlock, ein.LeafPhysicalBlock())
}

type ExtentLeafNode struct {
	EeFirstLogicalBlock    uint32 /* first logical block extent covers */
	EeLogicalBlockCount    uint16 /* number of blocks covered by extent */
	EeStartPhysicalBlockHi uint16 /* high 16 bits of physical block */
	EeStartPhysicalBlockLo uint32 /* low 32 bits of physical block */
}

func (eln *ExtentLeafNode) StartPhysicalBlock() uint64 {
	return (uint64(eln.EeStartPhysicalBlockHi) << 32) | uint64(eln.EeStartPhysicalBlockLo)
}

// Length is how many blocks the extent covers, and whether they are unwritten
// (preallocated, reading as zeros): ee_len up to 32768 is a written extent of
// that many blocks, above it an unwritten one of ee_len-32768, as the kernel's
// ext4_ext_get_actual_len reads it.
func (eln *ExtentLeafNode) Length() (blocks uint64, unwritten bool) {
	if eln == nil {
		return 0, false
	}
	n := uint64(eln.EeLogicalBlockCount)
	if n > 1<<15 {
		return n - 1<<15, true
	}
	return n, false
}

func (eln *ExtentLeafNode) String() string {
	return fmt.Sprintf("ExtentLeafNode<FIRST-LBLOCK=(%d) LBLOCK-COUNT=(%d) START-PBLOCK=(%d)>", eln.EeFirstLogicalBlock, eln.EeLogicalBlockCount, eln.StartPhysicalBlock())
}

const (
	Ext4ExtentChecksumTailSize = 4
)

type ExtentTail struct {
	EbChecksum uint32
}

type ExtentNavigator struct {
	rs    io.ReadSeeker
	inode *Inode
}

func NewExtentNavigatorWithReadSeeker(rs io.ReadSeeker, inode *Inode) *ExtentNavigator {
	return &ExtentNavigator{
		rs:    rs,
		inode: inode,
	}
}

// Read returns the inode data from the given offset to the end of the logical
// block that it's found in, or to the end of the data if the inode
// itself holds it: inline data, or a short symlink's target.
//
// "logical", meaning that (0) refers to the first block of this inode's data.
func (en *ExtentNavigator) Read(offset uint64) (data []byte, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	if en.inode.Flag(InodeFlagInlineData) || en.inode.isFastSymlink() {
		var data []byte
		if en.inode.isFastSymlink() {
			data = append(data, en.inode.data.IBlock[:en.inode.Size()]...)
		} else {
			data, err = en.inode.InlineData()
			log.PanicIf(err)
		}

		if offset > uint64(len(data)) {
			log.Panicf("offset (%d) is past the data in the inode (%d)", offset, len(data))
		}

		return data[offset:], nil
	}

	sb := en.inode.BlockGroupDescriptor().Superblock()

	blockSize := uint64(sb.BlockSize())
	lBlockNumber := offset / blockSize
	pBlockOffset := offset % blockSize

	pBlockNumber, hole, err := en.PhysicalBlock(lBlockNumber)
	log.PanicIf(err)

	// If the inode's data stops mid-block, take just that amount.
	dataLength := uint64(math.Min(float64(en.inode.Size()-offset), float64(blockSize-pBlockOffset)))

	// A sparse file leaves some logical blocks unmapped by any extent; those
	// blocks read as zeros. The upstream code assumed a mapping always exists and
	// nil-dereferenced (or underflowed) on such a hole, which is why fragmented
	// files like the modem's segment dumps failed.
	if hole {
		return make([]byte, dataLength), nil
	}

	// We'll return whichever data we got between the offset and the end of
	// that immediate physical block.
	rawPBlockData, err := sb.ReadPhysicalBlock(pBlockNumber, blockSize)
	log.PanicIf(err)

	return rawPBlockData[pBlockOffset : pBlockOffset+dataLength], nil
}

// PhysicalBlock returns the image block holding logical block `lBlock` of the
// inode's data, or hole=true if the block is unmapped (it reads as zeros).
// Unwritten extents are reported as mapped, matching Read.
func (en *ExtentNavigator) PhysicalBlock(lBlock uint64) (pBlock uint64, hole bool, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	// IBlock holds file bytes here, not a block map.
	if en.inode.Flag(InodeFlagInlineData) {
		log.Panicf("inode has inline data; no block mapping")
	} else if en.inode.isFastSymlink() {
		log.Panicf("symlink's target is in its inode; no block mapping")
	}

	iblock := en.inode.Data().IBlock[:]

	if en.inode.Flag(InodeFlagExtents) {
		pBlock, hole, err = en.parseHeader(iblock, lBlock, false)
	} else {
		pBlock, hole, err = en.indirectBlock(iblock, lBlock)
	}
	log.PanicIf(err)

	return pBlock, hole, nil
}

// BlockRun maps Count logical blocks starting at Logical to the image blocks
// starting at Physical.
type BlockRun struct {
	Logical, Physical, Count uint64
}

// BlockRuns returns the inode's mapped blocks within its size, in logical
// order, merging blocks contiguous both logically and physically. Holes are
// omitted.
func (en *ExtentNavigator) BlockRuns() (runs []BlockRun, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	blockSize := uint64(en.inode.BlockGroupDescriptor().Superblock().BlockSize())
	nBlocks := (en.inode.Size() + blockSize - 1) / blockSize

	runs = make([]BlockRun, 0)
	for lBlock := uint64(0); lBlock < nBlocks; lBlock++ {
		pBlock, hole, err := en.PhysicalBlock(lBlock)
		log.PanicIf(err)

		if hole {
			continue
		}

		if n := len(runs); n > 0 {
			last := &runs[n-1]
			if last.Logical+last.Count == lBlock && last.Physical+last.Count == pBlock {
				last.Count++
				continue
			}
		}

		runs = append(runs, BlockRun{Logical: lBlock, Physical: pBlock, Count: 1})
	}

	return runs, nil
}

// parseHeader parses the extent header and then recursively processes the
// array of index-nodes or array of leaf-nodes following it.
//
// `hasTailChecksum` will be true for any of the arrays of extent structs that
// we read after the first. Those are located in the inode's IBlock data,
// which is already covered by the inode checksum.
func (en *ExtentNavigator) parseHeader(extentHeaderData []byte, lBlock uint64, hasTailChecksum bool) (dataPBlock uint64, hole bool, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	b := bytes.NewBuffer(extentHeaderData)

	// TODO(dustin): Pass this in as another argument and only parse if we receive a nil. Except for the first one, we'll otherwise double-parse every header struct.
	eh := new(ExtentHeaderNode)

	err = binary.Read(b, binary.LittleEndian, eh)
	log.PanicIf(err)

	if eh.EhMagic != ExtentMagic {
		log.Panicf("extent-header magic-bytes not correct: (%04x)", eh.EhMagic)
	}

	if eh.EhDepth == 0 {
		// Our nodes are leaf nodes.

		leafNodes := make([]ExtentLeafNode, eh.EhEntryCount)

		err = binary.Read(b, binary.LittleEndian, &leafNodes)
		log.PanicIf(err)

		if hasTailChecksum == true {
			et := new(ExtentTail)

			err := binary.Read(b, binary.LittleEndian, et)
			log.PanicIf(err)

			// TODO(dustin): Finish implementing checksums.
			et = et
		}

		// Find the leaf-extent that actually contains the logical block. An
		// extent covers [first, first+count); a block matched by no extent is a
		// hole (a sparse file) and reads as zeros, so report it as one rather
		// than dereferencing a nil hit or underflowing the offset below.
		var hit *ExtentLeafNode
		for i, eln := range leafNodes {
			first := uint64(eln.EeFirstLogicalBlock)
			count, _ := eln.Length()
			if lBlock >= first && lBlock < first+count {
				hit = &leafNodes[i]
				break
			}
		}
		if _, unwritten := hit.Length(); hit == nil || unwritten {
			return 0, true, nil // hole; an unwritten extent reads as zeros too
		}
		blockExtOffset := lBlock - uint64(hit.EeFirstLogicalBlock)
		pBlock := hit.StartPhysicalBlock() + blockExtOffset

		return pBlock, false, nil
	} else {
		// Our nodes are interior/index nodes.

		indexNodes := make([]ExtentIndexNode, eh.EhEntryCount)

		err = binary.Read(b, binary.LittleEndian, &indexNodes)
		log.PanicIf(err)

		if hasTailChecksum == true {
			et := new(ExtentTail)

			err := binary.Read(b, binary.LittleEndian, et)
			log.PanicIf(err)

			// TODO(dustin): Finish implementing checksums.
			et = et
		}

		var hit *ExtentIndexNode
		for i, ein := range indexNodes {
			if uint64(ein.EiLogicalBlock) <= lBlock {
				hit = &indexNodes[i]
			} else {
				break
			}
		}

		if hit == nil {
			// The requested block precedes every index node — a hole at the front
			// of a sparse file.
			return 0, true, nil
		}

		pBlock := hit.LeafPhysicalBlock()

		// TODO(dustin): Refactor this to prevent reparsing the data in the next recursion when we're already parsing it here.

		// Do a preliminary read of the header to establish how much data we
		// really need.

		sb := en.inode.BlockGroupDescriptor().Superblock()

		data, err := sb.ReadPhysicalBlock(pBlock, uint64(ExtentHeaderSize))
		log.PanicIf(err)

		nonleafHeaderBuffer := bytes.NewBuffer(data)

		nextEh := new(ExtentHeaderNode)

		err = binary.Read(nonleafHeaderBuffer, binary.LittleEndian, nextEh)
		log.PanicIf(err)

		// Now, read the full data for our child extents.

		childExtentsLength := ExtentHeaderSize + ExtentIndexAndLeafSize*nextEh.EhEntryCount + Ext4ExtentChecksumTailSize

		childExtentData, err := sb.ReadPhysicalBlock(pBlock, uint64(childExtentsLength))
		log.PanicIf(err)

		dataPBlock, hole, err = en.parseHeader(childExtentData, lBlock, true)
		log.PanicIf(err)

		return dataPBlock, hole, nil
	}
}

// indirectBlock maps a logical block through the legacy (ext2/3) block map
// used by inodes without the extents flag: IBlock holds 15 LE uint32 pointers,
// 12 direct then single-, double- and triple-indirect. A zero pointer at any
// level is a hole.
func (en *ExtentNavigator) indirectBlock(iblock []byte, lBlock uint64) (dataPBlock uint64, hole bool, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	sb := en.inode.BlockGroupDescriptor().Superblock()
	perBlock := uint64(sb.BlockSize()) / 4

	ptr := func(b []byte, i uint64) uint64 {
		return uint64(binary.LittleEndian.Uint32(b[i*4:]))
	}

	if lBlock < Ext4NdirBlocks {
		pBlock := ptr(iblock, lBlock)
		return pBlock, pBlock == 0, nil
	}

	// Per-level indices into the pointer blocks, most significant first.
	var root uint64
	var indices []uint64

	rel := lBlock - Ext4NdirBlocks
	switch {
	case rel < perBlock:
		root, indices = Ext4IndBlock, []uint64{rel}
	case rel-perBlock < perBlock*perBlock:
		rel -= perBlock
		root, indices = Ext4DindBlock, []uint64{rel / perBlock, rel % perBlock}
	default:
		rel -= perBlock + perBlock*perBlock
		if rel >= perBlock*perBlock*perBlock {
			log.Panicf("logical block (%d) beyond triple-indirect range", lBlock)
		}
		root, indices = Ext4TindBlock, []uint64{rel / (perBlock * perBlock), (rel / perBlock) % perBlock, rel % perBlock}
	}

	pBlock := ptr(iblock, root)
	for _, i := range indices {
		if pBlock == 0 {
			return 0, true, nil
		}

		data, err := sb.ReadPhysicalBlock(pBlock, (i+1)*4)
		log.PanicIf(err)

		pBlock = ptr(data, i)
	}

	return pBlock, pBlock == 0, nil
}
