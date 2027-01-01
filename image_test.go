package ext4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"testing"
)

var le = binary.LittleEndian

const (
	defaultIncompat = incompatFiletype | incompatExtents
	fileInode       = 12
)

// image is a filesystem of one group and 16 inodes. With 1024-byte blocks, its
// inode table is blocks 3 to 6, its root directory is block 7, and the rest are
// free. It has one file, "f", inode 12, with no content.
type image struct {
	b      []byte
	bs     int
	isize  int
	itable int
	root   int
	data   int // first free block
}

func newImage(blockSize, blocks, inodeSize int, incompat uint32) *image {
	im := &image{b: make([]byte, blocks*blockSize), bs: blockSize, isize: inodeSize}
	desc := 1024/blockSize + 1
	im.itable = desc + 1
	im.root = im.itable + (16*inodeSize+blockSize-1)/blockSize
	im.data = im.root + 1

	sb := im.sb()
	le.PutUint32(sb[0x00:], 16)
	le.PutUint32(sb[0x04:], uint32(blocks))
	if blockSize == 1024 {
		le.PutUint32(sb[0x14:], 1)
	}
	for bs := blockSize; bs > 1024; bs /= 2 {
		sb[0x18]++
	}
	le.PutUint32(sb[0x20:], uint32(8*blockSize))
	le.PutUint32(sb[0x28:], 16)
	le.PutUint16(sb[0x38:], magic)
	le.PutUint32(sb[0x4C:], 1)
	le.PutUint16(sb[0x58:], uint16(inodeSize))
	le.PutUint32(sb[0x60:], incompat)
	le.PutUint32(im.block(desc)[8:], uint32(im.itable))

	im.setInode(rootInode, modeDir|0o755, blockSize, flagExtents, extents(0, leaf(0, 1, im.root)))
	copy(im.block(im.root), im.dir(subdir(rootInode, "."), subdir(rootInode, ".."), dirent(fileInode, "f")))
	im.setInode(fileInode, modeRegular|0o644, 0, flagExtents, extents(0))
	return im
}

func (im *image) sb() []byte         { return im.b[1024:2048] }
func (im *image) block(n int) []byte { return im.b[n*im.bs : (n+1)*im.bs] }
func (im *image) inode(n int) []byte { return im.b[im.itable*im.bs+(n-1)*im.isize:][:im.isize] }
func (im *image) open() (*FS, error) { return Open(bytes.NewReader(im.b), int64(len(im.b))) }
func (im *image) fill(n int, c byte) { copy(im.block(n), bytes.Repeat([]byte{c}, im.bs)) }

// dir is a block of a directory.
func (im *image) dir(r ...[]byte) []byte {
	if le.Uint32(im.sb()[0x60:])&incompatFiletype == 0 {
		for _, b := range r {
			b[7] = 0
		}
	}
	return records(im.bs, r...)
}

func (im *image) setInode(n int, mode uint16, size int, flags uint32, iblock []byte) {
	b := im.inode(n)
	clear(b)
	le.PutUint16(b, mode)
	le.PutUint32(b[0x04:], uint32(size))
	le.PutUint32(b[0x6C:], uint32(uint64(size)>>32))
	le.PutUint32(b[0x20:], flags)
	copy(b[iblockOffset:iblockOffset+iblockSize], iblock)
	if len(b) > oldInodeSize {
		le.PutUint16(b[0x80:], 32)
	}
}

// moreInodes moves the inode table to a block with room for n of them, empty but
// for the root.
func (im *image) moreInodes(n, block int) {
	root := bytes.Clone(im.inode(rootInode))
	im.itable = block
	copy(im.inode(rootInode), root)
	put32(im.sb(), 0x00, uint32(n))
	put32(im.sb(), 0x28, uint32(n))
	put32(im.block(1024/im.bs+1), 8, uint32(block))
}

// file replaces "f".
func (im *image) file(size int, flags uint32, iblock []byte) {
	im.setInode(fileInode, modeRegular|0o644, size, flags, iblock)
}

// dirent is a record for a regular file, with a rec_len for just its name.
func dirent(inode uint32, name string) []byte {
	b := make([]byte, (dirEntryHeaderSize+len(name)+3)&^3)
	le.PutUint32(b, inode)
	le.PutUint16(b[4:], uint16(len(b)))
	b[6], b[7] = byte(len(name)), 1
	copy(b[8:], name)
	return b
}

func subdir(inode uint32, name string) []byte {
	b := dirent(inode, name)
	b[7] = 2
	return b
}

// records joins records into size bytes, the last taking up the slack.
func records(size int, list ...[]byte) []byte {
	b := bytes.Join(list, nil)
	last := len(b) - len(list[len(list)-1])
	le.PutUint16(b[last+4:], uint16(size-last)) // 65536 wraps to 0, as it is stored
	return append(b, make([]byte, size-len(b))...)
}

func leaf(logical, length, phys int) []byte {
	b := le.AppendUint32(nil, uint32(logical))
	b = le.AppendUint16(b, uint16(length))
	b = le.AppendUint16(b, uint16(phys>>32))
	return le.AppendUint32(b, uint32(phys))
}

func index(logical, block int) []byte {
	b := le.AppendUint32(nil, uint32(logical))
	b = le.AppendUint32(b, uint32(block))
	return le.AppendUint32(b, uint32(block>>32))
}

func extents(depth int, entries ...[]byte) []byte {
	b := le.AppendUint16(nil, extentMagic)
	b = le.AppendUint16(b, uint16(len(entries)))
	b = le.AppendUint16(b, uint16(max(4, len(entries))))
	b = le.AppendUint16(b, uint16(depth))
	b = le.AppendUint32(b, 0)
	return append(b, bytes.Join(entries, nil)...)
}

func pointers(p ...int) []byte {
	var b []byte
	for _, v := range p {
		b = le.AppendUint32(b, uint32(v))
	}
	return b
}

func asset(t testing.TB, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("assets/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// describe is a line for every entry: path, inode, mode, size, and its extents or
// what is wrong with them.
func describe(fs *FS) ([]string, error) {
	var out []string
	err := fs.Walk(func(f *File) error {
		s := fmt.Sprintf("%s %d %o %d", f.Path, f.Inode, f.Mode, f.Size)
		if f.Inline {
			s += " inline"
		}
		extents, err := f.Extents()
		for _, e := range extents {
			s += fmt.Sprintf(" %d+%d", e.Off, e.Len)
		}
		if err != nil {
			s += " " + strings.TrimPrefix(err.Error(), fmt.Sprintf("inode %d: ext4: ", f.Inode))
		}
		out = append(out, s)
		return nil
	})
	return out, err
}
