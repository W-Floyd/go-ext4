// Package ext4 reads ext2, ext3 and ext4 images, and says exactly which bytes of
// the image each file occupies. Only Create writes. An image that was in use when
// it was taken has to be given to [Recover] first: see [FS.NeedsRecovery].
//
// Images are untrusted: whatever is inconsistent is an error, never a panic, and
// never a guess at an extent.
package ext4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
)

var (
	// ErrNotExt4 is an image without the superblock's magic number.
	ErrNotExt4 = errors.New("ext4: not an ext2, ext3 or ext4 filesystem")
	// ErrUnsupported is a filesystem with a feature that would be misread. The
	// error wrapping it names the feature.
	ErrUnsupported = errors.New("ext4: unsupported feature")
	// ErrTruncated is something the filesystem has past the end of its image.
	ErrTruncated = errors.New("ext4: filesystem extends past the image")
	// ErrCorrupt is a filesystem that contradicts itself.
	ErrCorrupt = errors.New("ext4: corrupt filesystem")
)

func corrupt(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrCorrupt, fmt.Sprintf(format, args...))
}

const (
	superblockOffset = 1024
	superblockSize   = 1024
	magic            = 0xEF53
	rootInode        = 2
	maxLogBlockSize  = 6
	oldInodeSize     = 128 // of revision 0, whose superblock does not say
)

const (
	compatSparseSuper2 = 0x200

	roCompatSparseSuper = 0x1

	incompatFiletype   = 0x2
	incompatRecover    = 0x4
	incompatMetaBG     = 0x10
	incompatExtents    = 0x40
	incompat64bit      = 0x80
	incompatMMP        = 0x100
	incompatFlexBG     = 0x200
	incompatEAInode    = 0x400
	incompatCsumSeed   = 0x2000
	incompatLargeDir   = 0x4000
	incompatInlineData = 0x8000
	incompatCasefold   = 0x20000

	// Of these, ea_inode matters only to xattrs, and casefold only to how a name
	// casefold matters only to how a name is compared.
	incompatSupported = incompatFiletype | incompatRecover | incompatMetaBG | incompatExtents |
		incompat64bit | incompatMMP | incompatFlexBG | incompatEAInode | incompatCsumSeed |
		incompatLargeDir | incompatInlineData | incompatCasefold
)

var unsupportedNames = map[uint32]string{
	0x1:     "compression",
	0x8:     "journal_dev",
	0x1000:  "dirdata",
	0x10000: "encrypt",
}

// Features are the superblock's feature bits, as stored.
type Features struct{ Compat, Incompat, ROCompat uint32 }

// FS is an open filesystem, safe for concurrent use if its reader is.
type FS struct {
	r    io.ReaderAt
	size int64 // of the image

	blockSize      int64
	blockCount     uint64
	firstDataBlock uint64
	blocksPerGroup uint64
	inodeCount     uint32
	inodesPerGroup uint32
	inodeSize      int64
	descSize       int64
	firstMetaBG    uint64
	backupGroups   [2]uint64
	label          string
	uuid           [16]byte
	features       Features

	inodeTables []uint64 // by group
}

// Open reads the filesystem at the start of r, whose image is size bytes long.
// The image may be longer than the filesystem. It may also be shorter: what lies
// past its end is ErrTruncated only once it is needed.
func Open(r io.ReaderAt, size int64) (*FS, error) {
	fs := &FS{r: r, size: size}
	if size < superblockOffset+superblockSize {
		return nil, ErrNotExt4
	}
	sb := make([]byte, superblockSize)
	if err := fs.readAt(sb, superblockOffset); err != nil {
		return nil, err
	}
	if err := fs.parseSuperblock(sb); err != nil {
		return nil, err
	}
	if err := fs.readDescriptors(); err != nil {
		return nil, fmt.Errorf("group descriptors: %w", err)
	}
	return fs, nil
}

func (fs *FS) BlockSize() int64 { return fs.blockSize }

func (fs *FS) BlockCount() int64 { return int64(fs.blockCount) }

// VolumeSize is the filesystem's length in bytes by its superblock; the image may
// be longer or shorter.
func (fs *FS) VolumeSize() int64 { return int64(fs.blockCount) * fs.blockSize }

func (fs *FS) Label() string { return fs.label }

func (fs *FS) UUID() [16]byte { return fs.uuid }

func (fs *FS) Features() Features { return fs.features }

// NeedsRecovery reports whether the filesystem was not cleanly unmounted. Its
// journal may then hold newer metadata than what Open reads, which is what Recover
// is for.
func (fs *FS) NeedsRecovery() bool { return fs.incompat(incompatRecover) }

func (fs *FS) incompat(bit uint32) bool { return fs.features.Incompat&bit != 0 }

func (fs *FS) parseSuperblock(sb []byte) error {
	le := binary.LittleEndian
	if le.Uint16(sb[0x38:]) != magic {
		return ErrNotExt4
	}

	fs.features = Features{Compat: le.Uint32(sb[0x5C:]), Incompat: le.Uint32(sb[0x60:]), ROCompat: le.Uint32(sb[0x64:])}
	if bad := fs.features.Incompat &^ incompatSupported; bad != 0 {
		var names []string
		for bit := uint32(1); bit != 0; bit <<= 1 {
			if bad&bit == 0 {
				continue
			}
			name, ok := unsupportedNames[bit]
			if !ok {
				name = fmt.Sprintf("incompat bit %#x", bit)
			}
			names = append(names, name)
		}
		return fmt.Errorf("%w: %s", ErrUnsupported, strings.Join(names, ", "))
	}

	logBlockSize := le.Uint32(sb[0x18:])
	if logBlockSize > maxLogBlockSize {
		return corrupt("block size 2^%d", 10+uint64(logBlockSize))
	}
	fs.blockSize = 1024 << logBlockSize

	fs.blockCount = uint64(le.Uint32(sb[0x04:]))
	fs.descSize = 32
	if fs.incompat(incompat64bit) {
		fs.blockCount |= uint64(le.Uint32(sb[0x150:])) << 32
		fs.descSize = int64(le.Uint16(sb[0xFE:]))
		if fs.descSize < 32 || fs.descSize > fs.blockSize {
			return corrupt("group descriptor size %d", fs.descSize)
		}
	}
	fs.firstDataBlock = uint64(le.Uint32(sb[0x14:]))
	if fs.blockCount < fs.firstDataBlock || fs.blockCount > uint64(math.MaxInt64/fs.blockSize) {
		return corrupt("block count %d", fs.blockCount)
	}
	if fs.blocksPerGroup = uint64(le.Uint32(sb[0x20:])); fs.blocksPerGroup == 0 {
		return corrupt("no blocks per group")
	}

	fs.inodeCount = le.Uint32(sb[0x00:])
	if fs.inodesPerGroup = le.Uint32(sb[0x28:]); fs.inodesPerGroup == 0 {
		return corrupt("no inodes per group")
	}
	fs.inodeSize = oldInodeSize
	if le.Uint32(sb[0x4C:]) > 0 {
		fs.inodeSize = int64(le.Uint16(sb[0x58:]))
		if fs.inodeSize < oldInodeSize || fs.inodeSize > fs.blockSize || fs.inodeSize&(fs.inodeSize-1) != 0 {
			return corrupt("inode size %d", fs.inodeSize)
		}
	}

	fs.firstMetaBG = uint64(le.Uint32(sb[0x104:]))
	fs.backupGroups = [2]uint64{uint64(le.Uint32(sb[0x24C:])), uint64(le.Uint32(sb[0x250:]))}
	copy(fs.uuid[:], sb[0x68:])
	fs.label, _, _ = strings.Cut(string(sb[0x78:0x88]), "\x00")
	return nil
}

func (fs *FS) groupCount() uint64 {
	return max(1, (fs.blockCount-fs.firstDataBlock+fs.blocksPerGroup-1)/fs.blocksPerGroup)
}

func (fs *FS) readDescriptors() error {
	groups := fs.groupCount()
	perBlock := uint64(fs.blockSize / fs.descSize)
	if fs.incompat(incompatMetaBG) && fs.firstMetaBG > (groups-1)/perBlock+1 {
		return corrupt("first meta block group %d", fs.firstMetaBG)
	}
	// The group count is unchecked, so nothing is allocated from it: one that is
	// too large runs off the image. It is not compared with the image's size,
	// because a truncated image can still have all its descriptors.
	buf := make([]byte, fs.blockSize)
	for g := uint64(0); g < groups; g += perBlock {
		b := buf[:int64(min(perBlock, groups-g))*fs.descSize]
		if err := fs.readBlock(b, fs.descriptorBlock(g/perBlock)); err != nil {
			return err
		}
		for ; len(b) > 0; b = b[fs.descSize:] {
			table := uint64(binary.LittleEndian.Uint32(b[0x08:]))
			if fs.descSize >= 64 {
				table |= uint64(binary.LittleEndian.Uint32(b[0x28:])) << 32
			}
			fs.inodeTables = append(fs.inodeTables, table)
		}
	}
	return nil
}

// descriptorBlock is where the nth block of group descriptors is, as the
// kernel's descriptor_loc has it. They follow the superblock, except that with
// meta_bg those from s_first_meta_bg on are each in the first group they
// describe.
func (fs *FS) descriptorBlock(n uint64) uint64 {
	if !fs.incompat(incompatMetaBG) || n < fs.firstMetaBG || n == 0 {
		return uint64(superblockOffset/fs.blockSize) + 1 + n
	}
	group := n * uint64(fs.blockSize/fs.descSize)
	block := fs.firstDataBlock + group*fs.blocksPerGroup
	if fs.groupHasSuperblock(group) {
		block++
	}
	return block
}

// groupHasSuperblock is the kernel's ext4_bg_has_super.
func (fs *FS) groupHasSuperblock(group uint64) bool {
	switch {
	case group == 0:
		return true
	case fs.features.Compat&compatSparseSuper2 != 0:
		return group == fs.backupGroups[0] || group == fs.backupGroups[1]
	case group == 1 || fs.features.ROCompat&roCompatSparseSuper == 0:
		return true
	}
	for _, base := range []uint64{3, 5, 7} {
		n := group
		for n%base == 0 {
			n /= base
		}
		if n == 1 {
			return true
		}
	}
	return false
}

// blockOffset is where a block is in the image, which must hold n bytes from
// there.
func (fs *FS) blockOffset(block uint64, n int64) (int64, error) {
	if block >= fs.blockCount {
		return 0, corrupt("block %d is outside the filesystem", block)
	}
	off := int64(block) * fs.blockSize
	if n > fs.size-off {
		return 0, fmt.Errorf("%w: block %d", ErrTruncated, block)
	}
	return off, nil
}

// readBlock reads the first len(b) bytes of a block.
func (fs *FS) readBlock(b []byte, block uint64) error {
	off, err := fs.blockOffset(block, int64(len(b)))
	if err != nil {
		return err
	}
	return fs.readAt(b, off)
}

func (fs *FS) readAt(b []byte, off int64) error {
	n, err := fs.r.ReadAt(b, off)
	if n == len(b) {
		return nil
	}
	if err == nil || err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	return err
}
