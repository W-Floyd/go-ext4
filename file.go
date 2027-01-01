package ext4

import (
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"math"
	"sort"
	"time"
)

// The format bits of File.Mode.
const (
	modeFormat   = 0xF000
	modeFIFO     = 0x1000
	modeCharDev  = 0x2000
	modeDir      = 0x4000
	modeBlockDev = 0x6000
	modeRegular  = 0x8000
	modeSymlink  = 0xA000
	modeSocket   = 0xC000
)

const (
	flagExtents    = 0x80000
	flagInlineData = 0x10000000
)

const (
	iblockOffset = 0x28
	iblockSize   = 60
)

// File is an entry of a directory, of any type. A file with several hard links is
// a File for each, all with the same Inode.
type File struct {
	Path string // from the root, slash-separated, with no leading slash; "" for the root
	Name string // as stored, which need not be valid UTF-8

	Inode uint32
	Mode  uint16 // i_mode: the type, permissions, setuid, setgid and sticky bits; 0 if the inode is unused
	Size  int64
	IsDir bool

	UID, GID uint32
	// Links is 1 for a directory with more than are counted.
	Links uint16
	// Major and Minor are 0 but for a device.
	Major, Minor uint32

	// Inline is whether the content is in the inode itself, by the inline_data
	// feature or as a short symlink's target, and so in no block of its own.
	// Extents then points into the inode table.
	Inline bool

	// Err is why the inode could not be read, and only ReadDir gives a File with one.
	// Besides the names and Inode, it has only the type, in Mode and IsDir, and that
	// only if the directory says it. Its methods that read the image return Err.
	Err error

	// Created is zero if the inode has no room for it. The others are whole seconds
	// if it has none for more.
	Created, Modified, Accessed, Changed time.Time

	fs     *FS
	off    int64 // of the inode in the image
	flags  uint32
	iblock [iblockSize]byte

	xattrBlock uint64 // or 0
}

// FileMode is Mode as the standard library has it. An unknown type is
// fs.ModeIrregular.
func (f *File) FileMode() fs.FileMode {
	m := fs.FileMode(f.Mode & 0o777)
	switch f.Mode & modeFormat {
	case modeRegular:
	case modeDir:
		m |= fs.ModeDir
	case modeSymlink:
		m |= fs.ModeSymlink
	case modeCharDev:
		m |= fs.ModeDevice | fs.ModeCharDevice
	case modeBlockDev:
		m |= fs.ModeDevice
	case modeFIFO:
		m |= fs.ModeNamedPipe
	case modeSocket:
		m |= fs.ModeSocket
	default:
		m |= fs.ModeIrregular
	}
	if f.Mode&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if f.Mode&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if f.Mode&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m
}

// Target is where a symlink points.
func (f *File) Target() (string, error) {
	if f.Mode&modeFormat != modeSymlink {
		return "", fmt.Errorf("ext4: %q is not a symlink", f.Path)
	}
	if f.Size > f.fs.blockSize {
		return "", corrupt("%q: symlink target of %d bytes", f.Path, f.Size)
	}
	r, err := f.Open()
	if err != nil {
		return "", err
	}
	b := make([]byte, f.Size)
	if _, err := io.ReadFull(r, b); err != nil {
		return "", fmt.Errorf("%q: %w", f.Path, err)
	}
	return string(b), nil
}

// Open returns the file's content. Holes and unwritten extents read as zeros.
func (f *File) Open() (*io.SectionReader, error) {
	extents, err := f.Extents()
	if err != nil {
		return nil, err
	}
	c := &content{fs: f.fs, extents: extents, ends: make([]int64, len(extents))}
	var end int64
	for i, e := range extents {
		end += e.Len
		c.ends[i] = end
	}
	return io.NewSectionReader(c, 0, f.Size), nil
}

type content struct {
	fs      *FS
	extents []Extent
	ends    []int64 // file offset at which each extent ends
}

// ReadAt is only called by a SectionReader, which keeps it within the file.
func (c *content) ReadAt(p []byte, off int64) (int, error) {
	n := 0
	for i := sort.Search(len(c.ends), func(i int) bool { return c.ends[i] > off }); n < len(p); i++ {
		if i == len(c.extents) {
			return n, io.EOF
		}
		left := c.ends[i] - off
		b := p[n:]
		if int64(len(b)) > left {
			b = b[:left]
		}
		if e := c.extents[i]; e.Off < 0 {
			clear(b)
		} else if err := c.fs.readAt(b, e.Off+e.Len-left); err != nil {
			return n, err
		}
		n += len(b)
		off += int64(len(b))
	}
	return n, nil
}

// inodeReader reads the inode table a block at a time, as the inodes of one
// directory are mostly next to each other.
type inodeReader struct {
	fs  *FS
	off int64
	buf []byte
}

// read returns the inode as a File without a Path or Name.
func (r *inodeReader) read(n uint32) (File, error) {
	fs := r.fs
	if n == 0 || n > fs.inodeCount {
		return File{}, corrupt("no inode %d", n)
	}
	group := (n - 1) / fs.inodesPerGroup
	if uint64(group) >= uint64(len(fs.inodeTables)) {
		return File{}, corrupt("inode %d is in no group", n)
	}
	rel := int64((n-1)%fs.inodesPerGroup) * fs.inodeSize
	in := rel % fs.blockSize
	off, err := fs.blockOffset(fs.inodeTables[group]+uint64(rel/fs.blockSize), in+fs.inodeSize)
	if err != nil {
		return File{}, fmt.Errorf("inode %d: %w", n, err)
	}
	if r.off != off || r.buf == nil {
		buf := make([]byte, min(fs.blockSize, fs.size-off))
		if err := fs.readAt(buf, off); err != nil {
			return File{}, fmt.Errorf("inode %d: %w", n, err)
		}
		r.off, r.buf = off, buf
	}
	f, err := fs.parseInode(r.buf[in : in+fs.inodeSize])
	if err != nil {
		return File{}, fmt.Errorf("inode %d: %w", n, err)
	}
	f.Inode, f.off = n, off+in
	return f, nil
}

func (fs *FS) parseInode(b []byte) (File, error) {
	le := binary.LittleEndian
	f := File{fs: fs, Mode: le.Uint16(b), flags: le.Uint32(b[0x20:]), iblock: [iblockSize]byte(b[iblockOffset:])}
	f.IsDir = f.Mode&modeFormat == modeDir
	f.UID = uint32(le.Uint16(b[0x02:])) | uint32(le.Uint16(b[0x78:]))<<16
	f.GID = uint32(le.Uint16(b[0x18:])) | uint32(le.Uint16(b[0x7A:]))<<16
	f.Links = le.Uint16(b[0x1A:])
	f.xattrBlock = uint64(le.Uint32(b[0x68:]))
	if fs.incompat(incompat64bit) {
		f.xattrBlock |= uint64(le.Uint16(b[0x76:])) << 32
	}
	if format := f.Mode & modeFormat; format == modeCharDev || format == modeBlockDev {
		// The second form is for what does not fit the first.
		if d := le.Uint32(f.iblock[:]); d != 0 {
			f.Major, f.Minor = d>>8&0xFF, d&0xFF
		} else {
			d = le.Uint32(f.iblock[4:])
			f.Major, f.Minor = d>>8&0xFFF, d&0xFF|d>>12&0xFFF00
		}
	}

	size := uint64(le.Uint32(b[0x04:]))
	// The high half means something else in the others, unless large_dir says not.
	if f.Mode&modeFormat == modeRegular || fs.incompat(incompatLargeDir) {
		size |= uint64(le.Uint32(b[0x6C:])) << 32
	}
	// Block numbers within a file are 32 bits.
	if size > uint64(fs.blockSize)<<32 || size > math.MaxInt64 {
		return File{}, corrupt("size %d", size)
	}
	f.Size = int64(size)
	f.Inline = f.flags&flagInlineData != 0 || f.fastSymlink()

	// Fields past the first 128 bytes exist as far as i_extra_isize says.
	end := oldInodeSize
	if len(b) > oldInodeSize {
		if n := oldInodeSize + int(le.Uint16(b[0x80:])); n <= len(b) {
			end = n
		}
	}
	stamp := func(at, extraAt int) time.Time {
		sec, nsec := int64(int32(le.Uint32(b[at:]))), int64(0)
		if extraAt+4 <= end {
			extra := le.Uint32(b[extraAt:])
			sec += int64(extra&3) << 32
			nsec = int64(extra >> 2)
		}
		return time.Unix(sec, nsec)
	}
	f.Accessed = stamp(0x08, 0x8C)
	f.Changed = stamp(0x0C, 0x84)
	f.Modified = stamp(0x10, 0x88)
	if end >= 0x94 {
		f.Created = stamp(0x90, 0x94)
	}
	return f, nil
}

// fastSymlink is whether i_block holds a symlink's target, as e2fsprogs decides
// it: no flag says so.
func (f *File) fastSymlink() bool {
	return f.Mode&modeFormat == modeSymlink && f.flags&(flagExtents|flagInlineData) == 0 &&
		f.Size > 0 && f.Size < iblockSize
}
