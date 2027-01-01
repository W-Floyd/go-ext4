package ext4

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	iofs "io/fs"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func put16(b []byte, off int, v uint16) { le.PutUint16(b[off:], v) }
func put32(b []byte, off int, v uint32) { le.PutUint32(b[off:], v) }

func TestOpen(t *testing.T) {
	const sb = superblockOffset
	const incompat = sb + 0x60
	set := func(off int, v uint32) func([]byte) []byte {
		return func(b []byte) []byte { put32(b, off, v); return b }
	}
	with := func(bits uint32) func([]byte) []byte {
		return func(b []byte) []byte { put32(b, incompat, le.Uint32(b[incompat:])|bits); return b }
	}
	same := func(b []byte) []byte { return b }

	type props struct {
		blockSize, blocks, volume int64
		groups                    int
		label, uuid               string
		features                  Features
		recovery                  bool
	}
	tiny := props{1024, 1024, 1 << 20, 1, "tinyimage", "9905d1c3345a4deb82b24992f3f546cc", Features{0x38, 0x242, 0x79}, false}
	recovering := tiny
	recovering.features.Incompat, recovering.recovery = 0x246, true
	metabg := props{1024, 4609, 4719616, 18, "", "", Features{0x28, 0x22d2, 0x46b}, false}
	blockmap := props{1024, 4000, 4096000, 2, "", "", Features{0x103c, 0x2042, 0x46b}, false}

	for _, tt := range []struct {
		name, asset string
		modify      func([]byte) []byte
		want        props
		err         error
		text        string
	}{
		{"as made", "tiny.ext4", same, tiny, nil, ""},
		{"longer image", "tiny.ext4", func(b []byte) []byte { return append(b, 1) }, tiny, nil, ""},
		{"needs recovery", "tiny.ext4", with(0x4), recovering, nil, ""},
		{"two groups", "blockmap.ext4", same, blockmap, nil, ""},
		{"truncated after the descriptors", "blockmap.ext4", func(b []byte) []byte { return b[:4096] }, blockmap, nil, ""},
		{"meta_bg", "metabg.ext4", same, metabg, nil, ""},
		{"truncated after the last meta_bg descriptors", "metabg.ext4", func(b []byte) []byte { return b[:4098*1024] }, metabg, nil, ""},

		{"truncated before the last meta_bg descriptors", "metabg.ext4", func(b []byte) []byte { return b[:4097*1024] }, props{}, ErrTruncated, "block 4097"},
		{"empty", "tiny.ext4", func(b []byte) []byte { return nil }, props{}, ErrNotExt4, ""},
		{"ends in the superblock", "tiny.ext4", func(b []byte) []byte { return b[:2047] }, props{}, ErrNotExt4, ""},
		{"wrong magic", "tiny.ext4", set(sb+0x38, 0xEF52), props{}, ErrNotExt4, ""},
		{"block count far past the image", "inline.ext4", func(b []byte) []byte {
			put32(b, sb+0x150, 1<<15)
			put32(b, sb+0x20, 8)
			return b
		}, props{}, ErrTruncated, ""},
		{"block count far past the image, meta_bg", "metabg.ext4", func(b []byte) []byte {
			put32(b, sb+0x150, 1<<15)
			put32(b, sb+0x20, 8)
			return b
		}, props{}, ErrTruncated, ""},
		{"largest block count", "inline.ext4", func(b []byte) []byte {
			put32(b, sb+0x150, math.MaxUint32)
			put32(b, sb+0x04, math.MaxUint32)
			return b
		}, props{}, ErrCorrupt, "block count 18446744073709551615"},
		{"block count below the first data block", "inline.ext4", func(b []byte) []byte {
			put32(b, sb+0x04, 1)
			put32(b, sb+0x14, 2)
			return b
		}, props{}, ErrCorrupt, "block count 1"},
		{"no blocks per group", "inline.ext4", set(sb+0x20, 0), props{}, ErrCorrupt, "no blocks per group"},
		{"no inodes per group", "inline.ext4", set(sb+0x28, 0), props{}, ErrCorrupt, "no inodes per group"},
		{"block size 2^17", "tiny.ext4", set(sb+0x18, 7), props{}, ErrCorrupt, "block size 2^17"},
		{"block size overflows", "tiny.ext4", set(sb+0x18, math.MaxUint32), props{}, ErrCorrupt, "block size"},
		{"inode size 0", "tiny.ext4", func(b []byte) []byte { put16(b, sb+0x58, 0); return b }, props{}, ErrCorrupt, "inode size 0"},
		{"inode size not a power of 2", "tiny.ext4", func(b []byte) []byte { put16(b, sb+0x58, 192); return b }, props{}, ErrCorrupt, "inode size 192"},
		{"inode size over a block", "tiny.ext4", func(b []byte) []byte { put16(b, sb+0x58, 2048); return b }, props{}, ErrCorrupt, "inode size 2048"},
		{"descriptor size 0", "inline.ext4", func(b []byte) []byte { put16(b, sb+0xFE, 0); return b }, props{}, ErrCorrupt, "group descriptor size 0"},
		{"descriptor size over a block", "inline.ext4", func(b []byte) []byte { put16(b, sb+0xFE, 1025); return b }, props{}, ErrCorrupt, "group descriptor size 1025"},
		{"first meta_bg past the groups", "metabg.ext4", set(sb+0x104, 3), props{}, ErrCorrupt, "first meta block group 3"},

		{"compression", "tiny.ext4", with(0x1), props{}, ErrUnsupported, "ext4: unsupported feature: compression"},
		{"journal device", "tiny.ext4", with(0x8), props{}, ErrUnsupported, "ext4: unsupported feature: journal_dev"},
		{"dirdata", "tiny.ext4", with(0x1000), props{}, ErrUnsupported, "ext4: unsupported feature: dirdata"},
		{"encrypt", "tiny.ext4", with(0x10000), props{}, ErrUnsupported, "ext4: unsupported feature: encrypt"},
		{"unknown bits", "tiny.ext4", with(0x80000820), props{}, ErrUnsupported, "ext4: unsupported feature: incompat bit 0x20, incompat bit 0x800, incompat bit 0x80000000"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := tt.modify(asset(t, tt.asset))
			fs, err := Open(bytes.NewReader(b), int64(len(b)))
			if tt.err != nil {
				if !errors.Is(err, tt.err) || !strings.Contains(err.Error(), tt.text) {
					t.Fatalf("got %v, want %v %q", err, tt.err, tt.text)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			uuid := fs.UUID()
			got := props{fs.BlockSize(), fs.BlockCount(), fs.VolumeSize(), len(fs.inodeTables), fs.Label(), hex.EncodeToString(uuid[:]), fs.Features(), fs.NeedsRecovery()}
			if tt.want.uuid == "" {
				got.uuid = "" // random in the regenerable images
			}
			if got != tt.want {
				t.Fatalf("got  %+v\nwant %+v", got, tt.want)
			}
		})
	}
}

// The expected blocks are those dumpe2fs reports for images of each layout.
func TestDescriptorBlock(t *testing.T) {
	const metaBG, is64 = incompatMetaBG, incompat64bit
	sparse := Features{ROCompat: roCompatSparseSuper}
	features := func(incompat uint32) Features { return Features{Incompat: incompat, ROCompat: roCompatSparseSuper} }
	for _, tt := range []struct {
		name string
		fs   FS
		want map[uint64]uint64
	}{
		{"no meta_bg", FS{blockSize: 1024, firstDataBlock: 1, blocksPerGroup: 256, descSize: 32, features: sparse},
			map[uint64]uint64{0: 2, 1: 3, 2: 4}},
		{"64-byte descriptors", FS{blockSize: 1024, firstDataBlock: 1, blocksPerGroup: 256, descSize: 64, features: features(metaBG | is64)},
			map[uint64]uint64{0: 2, 1: 4097, 2: 8193}},
		{"32-byte descriptors", FS{blockSize: 1024, firstDataBlock: 1, blocksPerGroup: 256, descSize: 32, features: features(metaBG)},
			map[uint64]uint64{0: 2, 1: 8193, 2: 16385}},
		{"4096-byte blocks", FS{blockSize: 4096, blocksPerGroup: 256, descSize: 64, features: features(metaBG | is64)},
			map[uint64]uint64{0: 1, 1: 16384}},
		{"superblock in every group", FS{blockSize: 1024, firstDataBlock: 1, blocksPerGroup: 256, descSize: 64, features: Features{Incompat: metaBG | is64}},
			map[uint64]uint64{0: 2, 1: 4098, 2: 8194}},
		{"sparse_super2", FS{blockSize: 1024, firstDataBlock: 1, blocksPerGroup: 256, descSize: 64, backupGroups: [2]uint64{1, 96},
			features: Features{Compat: compatSparseSuper2, Incompat: metaBG | is64}},
			map[uint64]uint64{0: 2, 1: 4097, 6: 24578}},
		{"converted by a resize", FS{blockSize: 1024, firstDataBlock: 1, blocksPerGroup: 256, descSize: 64, firstMetaBG: 2, features: features(metaBG | is64)},
			map[uint64]uint64{0: 2, 1: 3, 2: 8193}},
		{"1024-byte blocks with bigalloc", FS{blockSize: 1024, blocksPerGroup: 4096, descSize: 64, features: features(metaBG | is64)},
			map[uint64]uint64{0: 2}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for n, want := range tt.want {
				if got := tt.fs.descriptorBlock(n); got != want {
					t.Errorf("descriptor block %d is %d, want %d", n, got, want)
				}
			}
		})
	}
}

// Images of one file, "f", and what Walk and Extents make of it.
func TestLayouts(t *testing.T) {
	const x = flagExtents
	const enospc = 1 << 15 // added to a length, marks it unwritten
	is := func(s ...string) []string { return s }
	odd := func(n, a, b int) (out [][]byte) { // n single blocks that never merge
		for i := range n {
			out = append(out, leaf(i, 1, []int{a, b}[i%2]))
		}
		return
	}

	for _, tt := range []struct {
		name     string
		bs       int // 1024 if 0
		isize    int // 256 if 0
		incompat uint32
		build    func(im *image)
		want     []string
		err      error // from Walk
	}{
		{name: "empty", build: func(im *image) {}, want: is("f 12 100644 0")},
		{name: "empty, no extent header", build: func(im *image) { im.file(0, x, nil) }, want: is("f 12 100644 0")},
		{name: "one extent, partial last block", build: func(im *image) { im.file(1500, x, extents(0, leaf(0, 2, 20))) },
			want: is("f 12 100644 1500 20480+1500")},
		{name: "adjacent extents merge", build: func(im *image) { im.file(4096, x, extents(0, leaf(0, 2, 20), leaf(2, 1, 22), leaf(3, 1, 30))) },
			want: is("f 12 100644 4096 20480+3072 30720+1024")},
		{name: "adjacent in the image but not in the file", build: func(im *image) { im.file(4096, x, extents(0, leaf(0, 1, 20), leaf(3, 1, 21))) },
			want: is("f 12 100644 4096 20480+1024 -1+2048 21504+1024")},
		{name: "holes at both ends", build: func(im *image) { im.file(5000, x, extents(0, leaf(2, 1, 20))) },
			want: is("f 12 100644 5000 -1+2048 20480+1024 -1+1928")},
		{name: "all hole", build: func(im *image) { im.file(5000, x, extents(0)) }, want: is("f 12 100644 5000 -1+5000")},
		{name: "unwritten reads as a hole", build: func(im *image) { im.file(5120, x, extents(0, leaf(0, 1, 20), leaf(1, enospc+2, 21), leaf(4, 1, 24))) },
			want: is("f 12 100644 5120 20480+1024 -1+3072 24576+1024")},
		{name: "preallocated past the size", build: func(im *image) { im.file(1024, x, extents(0, leaf(0, 1, 20), leaf(1, enospc+9, 21))) },
			want: is("f 12 100644 1024 20480+1024")},
		{name: "written past the size", build: func(im *image) { im.file(1024, x, extents(0, leaf(0, 9, 20), leaf(9, 1, 1<<40))) },
			want: is("f 12 100644 1024 20480+1024")},
		{name: "size beyond 4 GiB", build: func(im *image) { im.file(5<<30, x, extents(0, leaf(5<<20-1, 1, 20))) },
			want: is("f 12 100644 5368709120 -1+5368708096 20480+1024")},
		{name: "index with a gap", build: func(im *image) {
			im.file(6000, x, extents(1, index(0, 10), index(4, 11)))
			copy(im.block(10), extents(0, leaf(0, 1, 20)))
			copy(im.block(11), extents(0, leaf(5, 1, 21)))
		}, want: is("f 12 100644 6000 20480+1024 -1+4096 21504+880")},
		{name: "depth 5", build: func(im *image) {
			im.file(1024, x, extents(5, index(0, 10)))
			for d := 4; d > 0; d-- {
				copy(im.block(14-d), extents(d, index(0, 15-d)))
			}
			copy(im.block(14), extents(0, leaf(0, 1, 20)))
		}, want: is("f 12 100644 1024 20480+1024")},
		{name: "full leaf of 65536-byte blocks", bs: 1 << 16, build: func(im *image) {
			im.file(5460<<16, x, extents(1, index(0, 5)))
			copy(im.block(5), extents(0, odd(5460, 4, 6)...))
		}, want: is("f 12 100644 357826560" + strings.Repeat(" 262144+65536 393216+65536", 2730))},
		{name: "4096-byte blocks", bs: 4096, build: func(im *image) { im.file(4097, x, extents(0, leaf(0, 1, 9), leaf(1, 1, 8))) },
			want: is("f 12 100644 4097 36864+4096 32768+1")},

		{name: "extent magic", build: func(im *image) { im.file(1024, x, nil) }, want: is("f 12 100644 1024 corrupt filesystem: extent magic 0x0")},
		{name: "extent tree is a cycle", build: func(im *image) {
			im.file(1024, x, extents(1, index(0, 10)))
			copy(im.block(10), extents(1, index(0, 10)))
		}, want: is("f 12 100644 1024 corrupt filesystem: extent depth 1")},
		{name: "extent tree too deep", build: func(im *image) { im.file(1024, x, extents(6, index(0, 10))) },
			want: is("f 12 100644 1024 corrupt filesystem: extent depth 6")},
		{name: "extent node used twice", build: func(im *image) {
			im.file(9000, x, extents(1, index(0, 10), index(4, 10)))
			copy(im.block(10), extents(0))
		}, want: is("f 12 100644 9000 corrupt filesystem: block 10 is in the file's map more than once")},
		{name: "more entries than fit", build: func(im *image) {
			b := extents(0, leaf(0, 1, 20))
			b[2] = 5
			im.file(1024, x, b)
		}, want: is("f 12 100644 1024 corrupt filesystem: extent node of 5 entries out of 4")},
		{name: "room for more entries than fit", build: func(im *image) {
			b := extents(0, leaf(0, 1, 20))
			b[4] = 5
			im.file(1024, x, b)
		}, want: is("f 12 100644 1024 corrupt filesystem: extent node of 1 entries out of 5")},
		{name: "empty index", build: func(im *image) { im.file(1024, x, extents(1)) },
			want: is("f 12 100644 1024 corrupt filesystem: extent node of 0 entries out of 4")},
		{name: "overlapping extents", build: func(im *image) { im.file(4096, x, extents(0, leaf(0, 3, 20), leaf(2, 2, 30))) },
			want: is("f 12 100644 4096 corrupt filesystem: extent at logical block 2 is out of order")},
		{name: "extents out of order", build: func(im *image) { im.file(4096, x, extents(0, leaf(2, 2, 30), leaf(0, 2, 20))) },
			want: is("f 12 100644 4096 corrupt filesystem: extent at logical block 0 is out of order")},
		{name: "extent runs into the next index", build: func(im *image) {
			im.file(4096, x, extents(1, index(0, 10), index(2, 11)))
			copy(im.block(10), extents(0, leaf(0, 3, 20)))
			copy(im.block(11), extents(0, leaf(2, 2, 30)))
		}, want: is("f 12 100644 4096 corrupt filesystem: extent at logical block 0 is 3 long")},
		{name: "extent before its index", build: func(im *image) {
			im.file(4096, x, extents(1, index(0, 10), index(2, 11)))
			copy(im.block(10), extents(0))
			copy(im.block(11), extents(0, leaf(1, 1, 30)))
		}, want: is("f 12 100644 4096 corrupt filesystem: extent at logical block 1 is out of order")},
		{name: "indexes out of order", build: func(im *image) { im.file(4096, x, extents(1, index(2, 10), index(2, 11))) },
			want: is("f 12 100644 4096 corrupt filesystem: extent index at logical block 2 is out of order")},
		{name: "extent of no blocks", build: func(im *image) { im.file(1024, x, extents(0, leaf(0, 0, 20))) },
			want: is("f 12 100644 1024 corrupt filesystem: extent at logical block 0 is 0 long")},
		{name: "extent on the superblock", build: func(im *image) { im.file(1024, x, extents(0, leaf(0, 1, 1))) },
			want: is("f 12 100644 1024 corrupt filesystem: blocks 1+1 are outside the filesystem")},
		{name: "extent past the filesystem", build: func(im *image) { im.file(2048, x, extents(0, leaf(0, 2, 63))) },
			want: is("f 12 100644 2048 corrupt filesystem: blocks 63+2 are outside the filesystem")},
		{name: "48-bit extent", build: func(im *image) { im.file(1024, x, extents(0, leaf(0, 1, 1<<48-1))) },
			want: is("f 12 100644 1024 corrupt filesystem: blocks 281474976710655+1 are outside the filesystem")},
		{name: "48-bit index", build: func(im *image) { im.file(1024, x, extents(1, index(0, 1<<48-1))) },
			want: is("f 12 100644 1024 corrupt filesystem: block 281474976710655 is outside the filesystem")},
		{name: "image ends in the file", build: func(im *image) { im.file(2048, x, extents(0, leaf(0, 2, 20))); im.b = im.b[:22*1024-1] },
			want: is("f 12 100644 2048 filesystem extends past the image: block 20")},
		{name: "image ends with the file", build: func(im *image) { im.file(1500, x, extents(0, leaf(0, 2, 20))); im.b = im.b[:20*1024+1500] },
			want: is("f 12 100644 1500 20480+1500")},

		{name: "block map without the extents feature", incompat: incompatFiletype, build: func(im *image) {
			im.setInode(rootInode, modeDir|0o755, 1024, 0, pointers(im.root))
			im.file(12*1024+5000, 0, pointers(20, 21, 0, 23, 0, 0, 0, 0, 0, 0, 0, 24, 10))
			copy(im.block(10), pointers(25, 26, 0, 27))
		}, want: is("f 12 100644 17288 20480+2048 -1+1024 23552+1024 -1+7168 24576+3072 -1+1024 27648+1024 -1+904")},
		{name: "double and triple indirect", build: func(im *image) {
			im.file((12+256+65536+2)<<10, 0, pointers(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 10, 12))
			copy(im.block(10)[1020:], pointers(11))
			copy(im.block(11)[1020:], pointers(20))
			copy(im.block(12), pointers(13))
			copy(im.block(13), pointers(14))
			copy(im.block(14), pointers(21, 22, 23))
		}, want: is("f 12 100644 67385344 -1+67382272 20480+3072")},
		{name: "indirect block points at itself", build: func(im *image) {
			im.file(64<<20, 0, pointers(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 10))
			copy(im.block(10), pointers(10))
		}, want: is("f 12 100644 67108864 corrupt filesystem: block 10 is in the file's map more than once")},
		{name: "indirect blocks shared", build: func(im *image) {
			im.file(64<<20, 0, pointers(0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 10))
			copy(im.block(10), pointers(11, 11))
		}, want: is("f 12 100644 67108864 corrupt filesystem: block 11 is in the file's map more than once")},
		{name: "size a block map cannot reach", build: func(im *image) { im.file((12+256+65536+16777216)<<10+1, 0, nil) },
			want: is("f 12 100644 17247252481 corrupt filesystem: size 17247252481 is more than a block map reaches")},
		{name: "block map past the filesystem", build: func(im *image) { im.file(1024, 0, pointers(64)) },
			want: is("f 12 100644 1024 corrupt filesystem: blocks 64+1 are outside the filesystem")},

		{name: "fast symlink of 59 bytes", build: func(im *image) {
			im.setInode(fileInode, modeSymlink|0o777, 59, 0, []byte(strings.Repeat("t", 59)))
		}, want: is("f 12 120777 59 inline 5928+59")},
		{name: "slow symlink of 60 bytes", build: func(im *image) {
			im.setInode(fileInode, modeSymlink|0o777, 60, 0, pointers(20))
		}, want: is("f 12 120777 60 20480+60")},
		{name: "device", build: func(im *image) { im.setInode(fileInode, modeCharDev|0o600, 0, 0, pointers(0x501)) },
			want: is("f 12 20600 0")},
		{name: "device with a size", build: func(im *image) { im.setInode(fileInode, modeCharDev|0o600, 9, 0, pointers(0x501)) },
			want: is("f 12 20600 9 corrupt filesystem: size 9 with mode 020600")},
		{name: "unused inode", build: func(im *image) { im.setInode(fileInode, 0, 0, 0, nil) }, want: is("f 12 0 0")},
		{name: "inline data without the feature", build: func(im *image) { im.file(5, flagInlineData, []byte("hello")) },
			want: is("f 12 100644 5 inline corrupt filesystem: inline data without the inline_data feature")},
		{name: "inline data in a 128-byte inode", isize: 128, incompat: defaultIncompat | incompatInlineData,
			build: func(im *image) { im.file(5, flagInlineData, []byte("hello")) },
			want:  is("f 12 100644 5 inline 4520+5")},
		{name: "revision 0", isize: 128, incompat: 0, build: func(im *image) {
			put32(im.sb(), 0x4C, 0)
			put16(im.sb(), 0x58, 0xffff)
			im.setInode(rootInode, modeDir|0o755, 1024, 0, pointers(im.root))
			im.file(1024, 0, pointers(20))
		}, want: is("f 12 100644 1024 20480+1024")},
		{name: "size too large for its block numbers", build: func(im *image) { im.file(1<<42+1, x, extents(0)) }, err: ErrCorrupt},
		{name: "size overflows", build: func(im *image) { im.file(-1, x, extents(0)) }, err: ErrCorrupt},

		{name: "in lost+found", build: func(im *image) {
			copy(im.block(im.root), im.dir(subdir(2, "."), subdir(2, ".."), subdir(13, "lost+found"), dirent(12, "f")))
			im.setInode(13, modeDir|0o700, 1024, x, extents(0, leaf(0, 1, 10)))
			copy(im.block(10), im.dir(subdir(13, "."), subdir(2, ".."), dirent(12, "#12")))
		}, want: is("lost+found 13 40700 1024 10240+1024", "f 12 100644 0", "lost+found/#12 12 100644 0")},
		{name: "breadth first", build: func(im *image) {
			copy(im.block(im.root), im.dir(subdir(2, "."), subdir(2, ".."), subdir(13, "b"), subdir(14, "a"), dirent(12, "z")))
			im.setInode(13, modeDir|0o700, 1024, x, extents(0, leaf(0, 1, 10)))
			im.setInode(14, modeDir|0o700, 1024, x, extents(0, leaf(0, 1, 11)))
			im.setInode(15, modeDir|0o700, 0, x, extents(0))
			copy(im.block(10), im.dir(subdir(13, "."), subdir(2, ".."), subdir(15, "y"), dirent(12, "x")))
			copy(im.block(11), im.dir(subdir(14, "."), subdir(2, ".."), dirent(12, "w")))
		}, want: is("b 13 40700 1024 10240+1024", "a 14 40700 1024 11264+1024", "z 12 100644 0",
			"b/y 15 40700 0", "b/x 12 100644 0", "a/w 12 100644 0")},
		{name: "directory with a high half to its size", build: func(im *image) { put32(im.inode(rootInode), 0x6C, 1) },
			want: is("f 12 100644 0")},
		{name: "the same, with large_dir", incompat: defaultIncompat | incompatLargeDir,
			build: func(im *image) { put32(im.inode(rootInode), 0x6C, 1) }, err: ErrCorrupt},
		{name: "unused records", build: func(im *image) {
			copy(im.block(im.root), im.dir(subdir(2, "."), subdir(2, ".."), dirent(0, "gone"), dirent(12, "f"), dirent(0, "")))
		}, want: is("f 12 100644 0")},
		{name: "record of 65536 bytes", bs: 1 << 16, build: func(im *image) {
			im.setInode(rootInode, modeDir|0o755, 3<<16, x, extents(0, leaf(0, 1, im.root), leaf(1, 2, 5)))
			copy(im.block(5), im.dir(dirent(0, "")))
			copy(im.block(6), im.dir(dirent(12, "g")))
			put16(im.block(6), 4, 0xffff)
		}, want: is("f 12 100644 0", "g 12 100644 0")},
		{name: "wrong types in the records", build: func(im *image) {
			copy(im.block(im.root), im.dir(dirent(2, "."), dirent(2, ".."), subdir(12, "f"), dirent(13, "d")))
			im.setInode(13, modeDir|0o700, 1024, x, extents(0, leaf(0, 1, 10)))
			copy(im.block(10), im.dir(dirent(12, "g")))
		}, want: is("f 12 100644 0", "d 13 40700 1024 10240+1024", "d/g 12 100644 0")},
		{name: "names that are not UTF-8", build: func(im *image) {
			copy(im.block(im.root), im.dir(dirent(12, "\xff\xfe"), dirent(12, "...")))
		}, want: is("\xff\xfe 12 100644 0", "... 12 100644 0")},

		{name: "record of 0 bytes", build: func(im *image) { put16(im.block(im.root), 4, 0) }, err: ErrCorrupt},
		{name: "record of 8 bytes", build: func(im *image) { put16(im.block(im.root), 4, 8) }, err: ErrCorrupt},
		{name: "record not a multiple of 4", build: func(im *image) { put16(im.block(im.root), 4, 14) }, err: ErrCorrupt},
		{name: "record shorter than its name", build: func(im *image) { im.block(im.root)[6] = 5 }, err: ErrCorrupt},
		{name: "record past its block", build: func(im *image) { put16(im.block(im.root), 4, 1028) }, err: ErrCorrupt},
		{name: "record leaves less than another", build: func(im *image) { put16(im.block(im.root), 4, 1016) }, err: ErrCorrupt},
		{name: "name with a slash", build: func(im *image) {
			copy(im.block(im.root), im.dir(dirent(12, "x/../../etc")))
		}, err: ErrCorrupt},
		{name: "name with a NUL", build: func(im *image) { copy(im.block(im.root), im.dir(dirent(12, "x\x00y"))) }, err: ErrCorrupt},
		{name: "no name", build: func(im *image) { copy(im.block(im.root), im.dir(dirent(12, ""))) }, err: ErrCorrupt},
		{name: "16-bit name length", incompat: incompatExtents, build: func(im *image) { im.block(im.root)[24+7] = 1 }, err: ErrCorrupt},
		{name: "no such inode", build: func(im *image) { put32(im.block(im.root), 24, 17) }, err: ErrCorrupt},
		{name: "inode in no group", build: func(im *image) { put32(im.sb(), 0, 1<<20); put32(im.block(im.root), 24, 1000) }, err: ErrCorrupt},
		{name: "inode table past the filesystem", build: func(im *image) { put32(im.block(2), 8, 64) }, err: ErrCorrupt},
		{name: "inode table past the image", build: func(im *image) { put32(im.block(2), 8, 40); im.b = im.b[:40*1024] }, err: ErrTruncated},
		{name: "root is a file", build: func(im *image) { put16(im.inode(rootInode), 0, modeRegular) }, err: ErrCorrupt},
		{name: "directory contains the root", build: func(im *image) { copy(im.block(im.root), im.dir(subdir(2, "f"))) }, err: ErrCorrupt},
		{name: "directory with a hole", build: func(im *image) { put32(im.inode(rootInode), 4, 2048) }, err: ErrCorrupt},
		{name: "directory larger than the image", build: func(im *image) { put32(im.inode(rootInode), 4, 1<<30) }, err: ErrCorrupt},
		{name: "directories sharing a block", build: func(im *image) {
			// 32 blocks, each the same one, are half the image: three such do not fit.
			var same [][]byte
			for i := range 32 {
				same = append(same, leaf(i, 1, 11))
			}
			copy(im.block(im.root), im.dir(subdir(13, "a"), subdir(14, "b"), subdir(15, "c")))
			copy(im.block(11), im.dir(dirent(12, "f")))
			for i := range 3 {
				im.setInode(13+i, modeDir|0o700, 32<<10, x, extents(1, index(0, 8+i)))
				copy(im.block(8+i), extents(0, same...))
			}
		}, err: ErrCorrupt},
	} {
		t.Run(tt.name, func(t *testing.T) {
			bs, isize, incompat := tt.bs, tt.isize, tt.incompat
			if bs == 0 {
				bs = 1024
			}
			if isize == 0 {
				isize = 256
			}
			if incompat == 0 && isize == 256 {
				incompat = defaultIncompat
			}
			im := newImage(bs, map[int]int{1024: 64, 4096: 16, 1 << 16: 8}[bs], isize, incompat)
			tt.build(im)
			fs, err := im.open()
			if err != nil {
				t.Fatal(err)
			}
			got, err := describe(fs)
			if tt.err != nil {
				if !errors.Is(err, tt.err) {
					t.Fatalf("got %q, %v, want %v", got, err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("got  %.2000q\nwant %.2000q", got, tt.want)
			}
		})
	}
}

func TestTimes(t *testing.T) {
	for _, tt := range []struct {
		name    string
		isize   int
		extra   uint16 // i_extra_isize
		seconds uint32
		more    uint32 // the extra field: nanoseconds << 2 | epoch
		want    string
		created bool
	}{
		{"nanoseconds", 256, 32, 1e9, 123456789 << 2, "2001-09-09T01:46:40.123456789Z", true},
		{"before 1970", 256, 32, 0xffffffff, 0, "1969-12-31T23:59:59Z", true},
		{"before 1970, no extra field", 128, 0, 0x80000000, 0, "1901-12-13T20:45:52Z", false},
		{"after 2038", 256, 32, 0x80000000, 1, "2038-01-19T03:14:08Z", true},
		{"last epoch", 256, 32, 0x7fffffff, 3, "2446-05-10T22:38:55Z", true},
		{"extra field not in i_extra_isize", 256, 4, 1e9, 1, "2001-09-09T01:46:40Z", false},
		{"i_extra_isize past the inode", 256, 0xffff, 1e9, 1, "2001-09-09T01:46:40Z", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			im := newImage(1024, 64, tt.isize, defaultIncompat)
			b := im.inode(fileInode)
			// In a 128-byte inode, the later fields are the next inode's.
			b = b[:cap(b)]
			for _, at := range [][2]int{{0x08, 0x8C}, {0x0C, 0x84}, {0x10, 0x88}, {0x90, 0x94}} {
				put32(b, at[0], tt.seconds)
				put32(b, at[1], tt.more)
			}
			if tt.isize > 128 {
				put16(b, 0x80, tt.extra)
			}
			fs, err := im.open()
			if err != nil {
				t.Fatal(err)
			}
			f, err := fs.Lookup("f")
			if err != nil {
				t.Fatal(err)
			}
			created := "0001-01-01T00:00:00Z"
			if tt.created {
				created = tt.want
			}
			for name, got := range map[string]time.Time{"modified": f.Modified, "accessed": f.Accessed, "changed": f.Changed} {
				if s := got.UTC().Format(time.RFC3339Nano); s != tt.want {
					t.Errorf("%s %s, want %s", name, s, tt.want)
				}
			}
			if s := f.Created.UTC().Format(time.RFC3339Nano); s != created {
				t.Errorf("created %s, want %s", s, created)
			}
		})
	}
}

func TestFileMode(t *testing.T) {
	for mode, want := range map[uint16]string{
		0o100644: "-rw-r--r--", 0o104755: "urwxr-xr-x", 0o102755: "grwxr-xr-x", 0o041777: "dtrwxrwxrwx",
		0o120777: "Lrwxrwxrwx", 0o020600: "Dcrw-------", 0o060600: "Drw-------", 0o010600: "prw-------",
		0o140600: "Srw-------", 0: "?---------", 0o030600: "?rw-------",
	} {
		if got := (&File{Mode: mode}).FileMode().String(); got != want {
			t.Errorf("%o is %s, want %s", mode, got, want)
		}
	}
}

// pattern mirrors scripts/make_blockmap_fixture.sh: each 4-byte word holds its
// own file offset. regions are offset and length pairs.
func pattern(size int, regions ...int) []byte {
	b := make([]byte, size)
	for i := 0; i < len(regions); i += 2 {
		for o := regions[i]; o < regions[i]+regions[i+1]; o += 4 {
			put32(b, o, uint32(o))
		}
	}
	return b
}

// inlineContent mirrors scripts/make_inline_fixture.sh.
func inlineContent(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(33 + i%94)
	}
	return b
}

// The whole of each fixture: every path, with every file's content and every
// symlink's target.
func TestAssets(t *testing.T) {
	many := func(files map[string]string, n int, name, content string) {
		for i := range n {
			files[fmt.Sprintf(name, i)] = fmt.Sprintf(content, i)
		}
	}
	const dir = "directory"

	jungle := string(asset(t, "thejungle.txt"))
	tiny := map[string]string{"lost+found": dir, "thejungle.txt": jungle}

	blockmap := map[string]string{
		"lost+found": dir, "many": dir, "subdir": dir,
		"small.txt": "hello, block map\n", "subdir/nested.txt": "nested\n",
		"single.bin": string(pattern(100<<10, 0, 100<<10)),
		"double.bin": string(pattern(400<<10, 0, 400<<10)),
		"sparse.bin": string(pattern(600<<10, 0, 4<<10, 100<<10, 4<<10, 300<<10, 4<<10)),
		"triple.bin": string(pattern(70<<20+4<<10, 70<<20, 4<<10)),
	}
	many(blockmap, 200, "many/entry-%03d-with-a-long-name", "%d\n")

	metabg := map[string]string{"lost+found": dir}
	many(metabg, 128, "f%03d", "%d\n")

	inline := map[string]string{
		"grown": dir, "links": dir, "lost+found": dir, "small": dir, "spill": dir,
		"small/a": "a\n", "small/b": "b\n", "grown/" + strings.Repeat("n", 255): "long\n",
	}
	many(inline, 10, "spill/entry-%d", "%d\n")
	many(inline, 60, "grown/entry-%02d", "%d\n")
	for _, n := range []int{0, 1, 59, 60, 61, 150, 5000} {
		inline[fmt.Sprintf("f%d", n)] = string(inlineContent(n))
	}
	for _, n := range []int{1, 59, 60, 150, 500} {
		inline[fmt.Sprintf("links/l%d", n)] = strings.Repeat("t", n)
	}

	for _, tt := range []struct {
		asset  string
		want   map[string]string
		blocks []string // files not inline, if any are
	}{
		{"tiny.ext4", tiny, nil},
		{"blockmap.ext4", blockmap, nil},
		{"metabg.ext4", metabg, nil},
		{"inline.ext4", inline, []string{"grown", "links", "links/l500", "lost+found", "f5000"}},
	} {
		t.Run(tt.asset, func(t *testing.T) {
			b := asset(t, tt.asset)
			fs, err := Open(bytes.NewReader(b), int64(len(b)))
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			err = fs.Walk(func(f *File) error {
				if inline := tt.blocks != nil && !slices.Contains(tt.blocks, f.Path); f.Inline != inline {
					t.Errorf("%s: inline is %v", f.Path, f.Inline)
				}
				if checkExtents(t, b, f); f.IsDir {
					got[f.Path] = dir
				} else if f.FileMode()&iofs.ModeSymlink != 0 {
					got[f.Path], err = f.Target()
				} else {
					r, openErr := f.Open()
					if openErr != nil {
						return openErr
					}
					var content []byte
					content, err = io.ReadAll(r)
					got[f.Path] = string(content)
				}
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			for path, content := range got {
				if want, ok := tt.want[path]; !ok || content != want {
					t.Errorf("%s: not expected, or not with that content", path)
				}
			}
			if len(got) != len(tt.want) {
				t.Errorf("%d entries, want %d", len(got), len(tt.want))
			}
		})
	}
}

// checkExtents reads a file's extents straight from the image, and compares that
// with what Open reads.
func checkExtents(t testing.TB, image []byte, f *File) {
	t.Helper()
	extents, err := f.Extents()
	if err != nil {
		t.Fatalf("%s: %v", f.Path, err)
	}
	r, err := f.Open()
	if err != nil {
		t.Fatalf("%s: %v", f.Path, err)
	}
	var pos int64
	for i, e := range extents {
		if e.Len <= 0 || i > 0 && (e.Off < 0 && extents[i-1].Off < 0 || e.Off >= 0 && extents[i-1].Off+extents[i-1].Len == e.Off) {
			t.Fatalf("%s: extent %d is empty, or not merged: %v", f.Path, i, extents)
		}
		pos += e.Len
		if e.Off < 0 {
			e.Len = min(e.Len, 1<<20)
		}
		got, want := make([]byte, e.Len), make([]byte, e.Len)
		if e.Off >= 0 {
			copy(want, image[e.Off:e.Off+e.Len])
		}
		if _, err := r.ReadAt(got, pos-extents[i].Len); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("%s: extent %d is not what Open reads, %v", f.Path, i, err)
		}
	}
	if pos != f.Size {
		t.Fatalf("%s: extents add up to %d, size is %d", f.Path, pos, f.Size)
	}
}

// Walk's order and inode numbers are part of what consumers store.
func TestWalkOrder(t *testing.T) {
	want := []string{
		"lost+found 11", "directory1 12", "directory2 13", "thejungle.txt 16",
		"directory1/subdirectory1 14", "directory1/subdirectory2 15",
		"directory1/fortune1 17", "directory1/fortune2 18", "directory1/fortune5 19", "directory1/fortune6 20",
		"directory2/fortune10 25", "directory2/fortune9 26",
		"directory1/subdirectory1/fortune3 21", "directory1/subdirectory1/fortune4 22",
		"directory1/subdirectory2/fortune7 23", "directory1/subdirectory2/fortune8 24",
	}
	fs := openAsset(t, "hierarchy_64.ext4")
	var got []string
	if err := fs.Walk(func(f *File) error { got = append(got, fmt.Sprint(f.Path, " ", f.Inode)); return nil }); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q", got)
	}

	stop := errors.New("stop")
	calls := 0
	if err := fs.Walk(func(*File) error { calls++; return stop }); err != stop || calls != 1 {
		t.Fatalf("stopped walk returned %v after %d calls", err, calls)
	}
}

func openAsset(t testing.TB, name string) *FS {
	t.Helper()
	b := asset(t, name)
	fs, err := Open(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	return fs
}

func TestLookup(t *testing.T) {
	for _, tt := range []struct {
		asset, path string
		inode       uint32 // 0 if there is no such file
		name        string
		children    []string // of a directory
		content     string   // or a symlink's target
	}{
		{"hierarchy_64.ext4", "", 2, "", []string{"lost+found", "directory1", "directory2", "thejungle.txt"}, ""},
		{"hierarchy_64.ext4", ".", 2, "", []string{"lost+found", "directory1", "directory2", "thejungle.txt"}, ""},
		{"hierarchy_64.ext4", "directory2", 13, "directory2", []string{"directory2/fortune10", "directory2/fortune9"}, ""},
		{"hierarchy_64.ext4", "directory2/fortune9", 26, "fortune9", nil, "Courage is your greatest present need.\n"},
		{"inline.ext4", "small", 0xffff, "small", []string{"small/a", "small/b"}, ""},
		{"inline.ext4", "small/b", 0xffff, "b", nil, "b\n"},
		{"inline.ext4", "links/l59", 0xffff, "l59", nil, strings.Repeat("t", 59)},
		{"inline.ext4", "links/l500", 0xffff, "l500", nil, strings.Repeat("t", 500)},
		{"hierarchy_64.ext4", "directory3", 0, "", nil, ""},
		{"hierarchy_64.ext4", "Directory2", 0, "", nil, ""},
		{"hierarchy_64.ext4", "directory2/fortune9/x", 0, "", nil, ""},
		{"hierarchy_64.ext4", "/directory2", 0, "", nil, ""},
		{"hierarchy_64.ext4", "directory2/", 0, "", nil, ""},
		{"hierarchy_64.ext4", "directory2//fortune9", 0, "", nil, ""},
		{"hierarchy_64.ext4", "directory2/../thejungle.txt", 0, "", nil, ""},
		{"hierarchy_64.ext4", "directory2/.", 0, "", nil, ""},
	} {
		t.Run(tt.asset+"/"+tt.path, func(t *testing.T) {
			f, err := openAsset(t, tt.asset).Lookup(tt.path)
			if tt.inode == 0 {
				if !errors.Is(err, iofs.ErrNotExist) {
					t.Fatalf("got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.inode != 0xffff && f.Inode != tt.inode || f.Name != tt.name || f.Path != strings.TrimPrefix(tt.path, ".") {
				t.Fatalf("got inode %d, name %q, path %q", f.Inode, f.Name, f.Path)
			}
			if tt.children != nil {
				list, err := f.ReadDir()
				if err != nil {
					t.Fatal(err)
				}
				var got []string
				for _, c := range list {
					got = append(got, c.Path)
				}
				if !slices.Equal(got, tt.children) {
					t.Fatalf("children are %q", got)
				}
				return
			}
			if _, err := f.ReadDir(); err == nil {
				t.Fatal("listed a file")
			}
			target, err := f.Target()
			if f.FileMode().IsRegular() {
				if err == nil {
					t.Fatal("a file has a target")
				}
				r, err := f.Open()
				if err != nil {
					t.Fatal(err)
				}
				b, err := io.ReadAll(r)
				if err != nil {
					t.Fatal(err)
				}
				target = string(b)
			} else if err != nil {
				t.Fatal(err)
			}
			if target != tt.content {
				t.Fatalf("got %q", target)
			}
		})
	}
}

type failAt struct {
	io.ReaderAt
	from, to int64
}

var errRead = errors.New("read failed")

func (r failAt) ReadAt(p []byte, off int64) (int, error) {
	if off < r.to && off+int64(len(p)) > r.from {
		return 0, errRead
	}
	return r.ReaderAt.ReadAt(p, off)
}

// TestUnreadableInode lists a directory of "f", "d" and "l", the inode of "d" being
// unreadable. The inode table is at the image's end, and 13 to 16 in its last block.
func TestUnreadableInode(t *testing.T) {
	const d = 13
	for _, tt := range []struct {
		name     string
		incompat uint32
		kind     byte // of the entry
		edit     func(im *image)
		fail     bool // the reader, at d's inode
		mode     uint16
		want     error
		whole    bool // the listing fails
	}{
		{"past the image", defaultIncompat, 2, func(im *image) { im.b = im.b[:len(im.b)-1024] }, false, modeDir, ErrTruncated, false},
		{"a file past the image", defaultIncompat, 1, func(im *image) { im.b = im.b[:len(im.b)-1024] }, false, modeRegular, ErrTruncated, false},
		{"past the image, of a type not known", defaultIncompat, 99, func(im *image) { im.b = im.b[:len(im.b)-1024] }, false, 0, ErrTruncated, false},
		{"past the image, of a type not said", incompatExtents, 0, func(im *image) { im.b = im.b[:len(im.b)-1024] }, false, 0, ErrTruncated, false},
		{"corrupt", defaultIncompat, 1, func(im *image) { im.setInode(d, modeRegular, 1<<43, 0, nil) }, false, modeRegular, ErrCorrupt, false},
		{"no such inode", defaultIncompat, 1, func(im *image) { put32(im.block(im.root), 12+12+12, 999) }, false, modeRegular, ErrCorrupt, false},
		{"the reader fails", defaultIncompat, 2, nil, true, 0, errRead, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			im := newImage(1024, 20, 256, tt.incompat)
			im.moreInodes(16, 16)
			im.setInode(fileInode, modeRegular|0o644, 0, flagExtents, extents(0))
			im.setInode(d, modeDir|0o755, 0, flagExtents, extents(0))
			e := dirent(d, "d")
			copy(im.block(im.root), im.dir(subdir(rootInode, "."), subdir(rootInode, ".."), dirent(fileInode, "f"), e, dirent(fileInode, "l")))
			im.block(im.root)[12+12+12+7] = tt.kind
			if tt.edit != nil {
				tt.edit(im)
			}
			var r io.ReaderAt = bytes.NewReader(im.b)
			if tt.fail {
				r = failAt{r, 19 << 10, 20 << 10}
			}
			fs, err := Open(r, int64(len(im.b)))
			if err != nil {
				t.Fatal(err)
			}
			root, err := fs.Lookup("")
			if err != nil {
				t.Fatal(err)
			}
			list, err := root.ReadDir()
			if tt.whole {
				if !errors.Is(err, tt.want) {
					t.Errorf("listed %v, %v", list, err)
				}
			} else if err != nil || len(list) != 3 {
				t.Fatalf("listed %v, %v", list, err)
			} else {
				if list[0].Path != "f" || list[0].Err != nil || list[2].Path != "l" || list[2].Err != nil {
					t.Errorf("the others are %+v and %+v", list[0], list[2])
				}
				c := list[1]
				if c.Name != "d" || c.Path != "d" || !errors.Is(c.Err, tt.want) || c.Mode != tt.mode || c.IsDir != (tt.mode == modeDir) {
					t.Errorf("got %+v", c)
				}
				_, xerr := c.Extents()
				_, oerr := c.Open()
				_, derr := c.ReadDir()
				if !errors.Is(xerr, tt.want) || !errors.Is(oerr, tt.want) || derr == nil || c.IsDir && !errors.Is(derr, tt.want) {
					t.Errorf("Extents %v, Open %v, ReadDir %v", xerr, oerr, derr)
				}
			}
			if err := fs.Walk(func(*File) error { return nil }); !errors.Is(err, tt.want) {
				t.Errorf("Walk: %v", err)
			}
			if _, err := fs.Lookup("d"); !errors.Is(err, tt.want) {
				t.Errorf("Lookup: %v", err)
			}
		})
	}
}

// Changes to the inodes of inline.ext4. In them, the xattr magic is at 160, the
// first entry at 164, and i_block at 40.
func TestInline(t *testing.T) {
	const (
		iblock     = 40
		xattrs     = 160
		first      = 164
		unmodified = "unmodified"
	)
	set16 := func(off int, v uint16) func([]byte) { return func(b []byte) { put16(b, off, v) } }
	set32 := func(off int, v uint32) func([]byte) { return func(b []byte) { put32(b, off, v) } }
	entries := func(b []byte, list ...[]byte) {
		clear(b[first:])
		copy(b[first:], bytes.Join(list, nil))
	}
	entry := func(index uint8, name string, off uint16, size uint32) []byte {
		b := make([]byte, 16+(len(name)+3)&^3)
		b[0], b[1] = uint8(len(name)), index
		put16(b, 2, off)
		put32(b, 8, size)
		copy(b[16:], name)
		return b
	}
	// An entry of "spill" in its xattr.
	spilled := func(off int, v uint16) func([]byte) {
		return func(b []byte) { put16(b, first+int(le.Uint16(b[first+2:]))+off, v) }
	}
	value := inlineContent(150)[60:]

	for _, tt := range []struct {
		name, path string
		modify     func([]byte)
		err        string // "" if it reads as if unmodified
	}{
		{unmodified, "f150", func([]byte) {}, ""},
		{unmodified, "spill", func([]byte) {}, ""},
		{"other xattrs first", "f150", func(b []byte) {
			entries(b, entry(1, "data", 200, 4), entry(7, "dat", 204, 4), entry(7, "data", 100, 90))
			copy(b[first+100:], value)
		}, ""},
		{"value ends the inode", "f150", func(b []byte) {
			entries(b, entry(7, "data", 348-92, 90))
			copy(b[first+348-92:], value)
		}, ""},
		{"no xattrs, all in i_block", "f60", func(b []byte) { entries(b); put32(b, xattrs, 0) }, ""},
		{"no extra inode size, all in i_block", "f60", set16(128, 0), ""},

		{"bad xattr magic", "f150", set32(xattrs, 0xEA020001), "xattr magic 0xea020001"},
		{"no xattrs", "f150", set32(xattrs, 0), "size 150 is more than its inline data, 60"},
		{"no extra inode size", "f150", set16(128, 0), "size 150 is more than its inline data, 60"},
		{"extra inode size past the inode", "f150", set16(128, 0xfffc), "extra inode size 65532"},
		{"extra inode size unaligned", "f150", set16(128, 33), "extra inode size 33"},
		{"extra inode size leaves no xattr space", "f150", set16(128, 384), "size 150 is more than its inline data, 60"},
		{"no system.data", "f150", func(b []byte) { entries(b, entry(1, "data", 100, 90)) }, "size 150 is more than its inline data, 60"},
		{"two system.data", "f150", func(b []byte) { entries(b, entry(7, "data", 100, 90), entry(7, "data", 100, 90)) }, "two inline data xattrs"},
		{"name past the inode", "f150", func(b []byte) {
			entries(b, entry(1, string(make([]byte, 255)), 0, 0), entry(1, "x", 0, 0))
			b[first+16+256] = 255
		}, "xattr runs past the inode"},
		{"entries not terminated", "f150", func(b []byte) {
			for i := first; i < len(b); i++ {
				b[i] = 1
			}
		}, "xattr runs past the inode"},
		{"value offset past the inode", "f150", set16(first+2, 0xffff), "xattr of 90 bytes at 65535"},
		{"value offset in the entries", "f150", set16(first+2, 0), "xattr of 90 bytes at 0"},
		{"value size past the inode", "f150", set32(first+8, 0xffffffff), "xattr of 4294967295 bytes"},
		{"value in another inode", "f150", set32(first+4, 12), "in another inode, 12"},
		{"size over the inline bytes", "f150", set32(4, 151), "size 151 is more than its inline data, 150"},
		{"size over the inline bytes, all in i_block", "f60", set32(4, 61), "size 61 is more than its inline data, 60"},
		{"64-bit size", "f150", set32(108, 1), "size 4294967446 is more than its inline data, 150"},

		{"i_block rec_len 0", "spill", set16(iblock+4+4, 0), "record of 0 bytes"},
		{"i_block rec_len too short for the name", "spill", set16(iblock+4+4, 12), "record of 12 bytes"},
		{"i_block rec_len unaligned", "spill", set16(iblock+4+4, 17), "record of 17 bytes"},
		{"i_block rec_len past its run", "spill", set16(iblock+4+4, 60), "record of 60 bytes"},
		{"i_block rec_len leaves a partial record", "spill", set16(iblock+4+4, 48), "past its block"},
		{"xattr rec_len 0", "spill", spilled(4, 0), "record of 0 bytes"},
		{"xattr rec_len past its run", "spill", spilled(4, 116), "record of 116 bytes"},
		{"directory size over the inline bytes", "spill", set32(4, 173), "size 173 is more than its inline data, 172"},
		{"directory lists the root", "spill", set32(iblock+4, rootInode), "directory inode 2 is listed more than once"},
	} {
		t.Run(tt.name+" "+tt.path, func(t *testing.T) {
			b := asset(t, "inline.ext4")
			fs, err := Open(bytes.NewReader(b), int64(len(b)))
			if err != nil {
				t.Fatal(err)
			}
			before, err := describe(fs)
			if err != nil {
				t.Fatal(err)
			}
			f, err := fs.Lookup(tt.path)
			if err != nil {
				t.Fatal(err)
			}
			raw := b[f.off : f.off+fs.inodeSize]
			if le.Uint32(raw[xattrs:]) != xattrMagic {
				t.Fatal("the xattrs are not where expected")
			}
			tt.modify(raw)

			var content []byte
			var after []string
			if tt.path == "spill" {
				after, err = describe(fs)
			} else if f, err = fs.Lookup(tt.path); err == nil {
				var r *io.SectionReader
				if r, err = f.Open(); err == nil {
					content, err = io.ReadAll(r)
				}
			}
			if tt.err != "" {
				if !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got %v, want %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tt.path == "spill" && !slices.Equal(after, before) {
				t.Fatalf("got %q", after)
			}
			if want := map[string][]byte{"f60": inlineContent(60), "f150": inlineContent(150)}[tt.path]; !bytes.Equal(content, want) {
				t.Fatalf("got %q", content)
			}
		})
	}
}

// xattrImage gives "f" an xattr in its inode, one that is an inode, 13, and three in block 10.
func xattrImage(im *image) {
	b := im.inode(fileInode)
	put32(b, 0x68, 10)
	put32(b, 160, xattrMagic)
	copy(b[164:], "\x01\x01\x58\x00\x00\x00\x00\x00\x03\x00\x00\x00\x00\x00\x00\x00a\x00\x00\x00"+
		"\x01\x04\x00\x00\x0D\x00\x00\x00\xDC\x05\x00\x00\x00\x00\x00\x00b\x00\x00\x00")
	copy(b[164+0x58:], "one")
	im.setInode(13, modeRegular|0o600, 1500, flagExtents|flagEAInode, extents(0, leaf(0, 2, 11)))
	im.fill(11, 'x')
	im.fill(12, 'x')
	x := im.block(10)
	put32(x, 0, xattrMagic)
	put32(x, 4, 1)
	put32(x, 8, 1)
	copy(x[32:], "\x00\x02\xE0\x03\x00\x00\x00\x00\x18\x00\x00\x00\x00\x00\x00\x00"+
		"\x07\x06\xF8\x03\x00\x00\x00\x00\x08\x00\x00\x00\x00\x00\x00\x00selinux\x00"+
		"\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00c\x00\x00\x00")
	copy(x[0x3E0:], "\x01\x00\x00\x00\x01\x00\x06\x00\x02\x00\x07\x00\xE8\x03\x00\x00\x04\x00\x04\x00\x20\x00\x00\x00label\x00\x00\x00")
}

func TestXattrs(t *testing.T) {
	const (
		first = 164 // in the inode
		block = 32  // in the block
		acl   = 0x3E0
	)
	want := map[string]string{
		"user.a": "one", "trusted.b": strings.Repeat("x", 1500), "user.c": "", "security.selinux": "label\x00\x00\x00",
		"system.posix_acl_access": "\x02\x00\x00\x00\x01\x00\x06\x00\xFF\xFF\xFF\xFF\x02\x00\x07\x00\xE8\x03\x00\x00" +
			"\x04\x00\x04\x00\xFF\xFF\xFF\xFF\x20\x00\x00\x00\xFF\xFF\xFF\xFF",
	}
	without := func(names ...string) map[string]string {
		m := maps.Clone(want)
		for _, n := range names {
			delete(m, n)
		}
		return m
	}
	for _, tt := range []struct {
		name   string
		modify func(im *image, inode, x []byte)
		want   map[string]string
		err    error
		text   string
	}{
		{"as made", func(im *image, inode, x []byte) {}, want, nil, ""},
		{"none in the inode", func(im *image, inode, x []byte) { put32(inode, 160, 0) }, without("user.a", "trusted.b"), nil, ""},
		{"none in a block", func(im *image, inode, x []byte) { put32(inode, 0x68, 0) },
			map[string]string{"user.a": "one", "trusted.b": want["trusted.b"]}, nil, ""},
		{"inline data is not one", func(im *image, inode, x []byte) {
			copy(inode[first:], "\x04\x07")
			copy(inode[first+16:], "data"+"\x00\x00\x00\x00")
		},
			without("user.a", "trusted.b"), nil, ""},
		{"the block's high half without 64bit", func(im *image, inode, x []byte) { put16(inode, 0x76, 1) }, want, nil, ""},
		{"the block's high half", func(im *image, inode, x []byte) {
			put16(im.sb(), 0xFE, 64)
			put32(im.sb(), 0x60, le.Uint32(im.sb()[0x60:])|incompat64bit)
			put16(inode, 0x76, 1)
		}, nil, ErrCorrupt, "block 4294967306 is outside"},

		{"a block outside", func(im *image, inode, x []byte) { put32(inode, 0x68, 16) }, nil, ErrCorrupt, "block 16 is outside"},
		{"a block past the image", func(im *image, inode, x []byte) { put32(inode, 160, 0); im.b = im.b[:10*1024] }, nil, ErrTruncated, "block 10"},
		{"a block of something else", func(im *image, inode, x []byte) { x[0] = 1 }, nil, ErrCorrupt, "block 10 is not of xattrs"},
		{"more blocks than one", func(im *image, inode, x []byte) { x[8] = 2 }, nil, ErrCorrupt, "block 10 is not of xattrs"},
		{"entries past the block", func(im *image, inode, x []byte) {
			for i := block; i < len(x); i++ {
				x[i] = 1
			}
		}, nil, ErrCorrupt, "xattr runs past its block"},
		{"entries to the block's end", func(im *image, inode, x []byte) {
			clear(x[block:])
			for i := block; i < len(x); i += 16 {
				x[i+1] = 2
			}
		}, nil, ErrCorrupt, "xattrs in its block are not terminated"},
		{"a value past the block", func(im *image, inode, x []byte) { put16(x, block+16+2, 0x3F9) }, nil, ErrCorrupt, `"security.selinux": ext4: corrupt filesystem: xattr of 8 bytes at 1017`},
		{"a value over the entries", func(im *image, inode, x []byte) { put16(x, block+16+2, 92) }, nil, ErrCorrupt, "xattr of 8 bytes at 92"},
		{"a value of 4 GiB", func(im *image, inode, x []byte) { put32(x, block+16+8, math.MaxUint32) }, nil, ErrCorrupt, "xattr of 4294967295 bytes"},
		{"one there twice", func(im *image, inode, x []byte) { x[block+40+16] = 'a' }, nil, ErrCorrupt, `two xattrs "user.a"`},
		{"an unknown index", func(im *image, inode, x []byte) { x[block+17] = 9 }, nil, ErrUnsupported, `xattr "selinux" of index 9`},

		{"no ea_inode", func(im *image, inode, x []byte) { put32(im.sb(), 0x60, defaultIncompat) }, nil, ErrCorrupt, "without the ea_inode feature"},
		{"a value in no inode", func(im *image, inode, x []byte) { put32(inode, first+20+4, 17) }, nil, ErrCorrupt, "no inode 17"},
		{"a value in a file", func(im *image, inode, x []byte) { put32(im.inode(13), 0x20, flagExtents) }, nil, ErrCorrupt, "value of 1500 bytes in inode 13"},
		{"a value of another size", func(im *image, inode, x []byte) { put32(inode, first+20+8, 1501) }, nil, ErrCorrupt, "value of 1501 bytes in inode 13"},
		{"a value too large", func(im *image, inode, x []byte) { put32(inode, first+20+8, 65537); put32(im.inode(13), 4, 65537) }, nil, ErrCorrupt, "value of 65537 bytes"},

		{"an ACL of another version", func(im *image, inode, x []byte) { x[acl] = 2 }, nil, ErrCorrupt, "not an ACL"},
		{"an ACL of no bytes", func(im *image, inode, x []byte) { put32(x, block+8, 0) }, nil, ErrCorrupt, "not an ACL"},
		{"an ACL of another tag", func(im *image, inode, x []byte) { x[acl+4] = 3 }, nil, ErrCorrupt, "of tag 0x3"},
		{"an ACL ending in an entry", func(im *image, inode, x []byte) { put32(x, block+8, 22) }, nil, ErrCorrupt, "part of an ACL"},
		{"an ACL ending before an ID", func(im *image, inode, x []byte) { put32(x, block+8, 12) }, nil, ErrCorrupt, "part of an ACL"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			im := newImage(1024, 16, 256, defaultIncompat|incompatEAInode)
			xattrImage(im)
			tt.modify(im, im.inode(fileInode), im.block(10))
			fs, err := im.open()
			if err != nil {
				t.Fatal(err)
			}
			f, err := fs.Lookup("f")
			if err != nil {
				t.Fatal(err)
			}
			got, err := f.Xattrs()
			if tt.err != nil {
				if !errors.Is(err, tt.err) || !strings.Contains(err.Error(), tt.text) || got != nil {
					t.Fatalf("got %q, %v, want %v %q", got, err, tt.err, tt.text)
				}
				return
			}
			if err != nil || !maps.EqualFunc(got, tt.want, func(a []byte, b string) bool { return string(a) == b }) {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

// Reads that start and end anywhere in a file of two extents around a hole.
func TestReadAt(t *testing.T) {
	im := newImage(1024, 64, 256, defaultIncompat)
	im.file(3000, flagExtents, extents(0, leaf(0, 1, 20), leaf(2, 1, 10)))
	im.fill(20, 'a')
	im.fill(10, 'b')
	want := []byte(strings.Repeat("a", 1024) + strings.Repeat("\x00", 1024) + strings.Repeat("b", 952))
	fs, err := im.open()
	if err != nil {
		t.Fatal(err)
	}
	f, err := fs.Lookup("f")
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.Open()
	if err != nil {
		t.Fatal(err)
	}
	for _, off := range []int{0, 1, 1023, 1024, 1025, 2047, 2048, 2999, 3000, 3001} {
		for _, n := range []int{0, 1, 2, 1024, 1025, 2049, 3000, 4000} {
			got := bytes.Repeat([]byte{'x'}, n)
			k, err := r.ReadAt(got, int64(off))
			rest := want[min(off, 3000):]
			if k != min(n, len(rest)) || !bytes.Equal(got[:k], rest[:k]) || k < n && err != io.EOF || k == n && err != nil && err != io.EOF {
				t.Errorf("%d at %d: %d, %v", n, off, k, err)
			}
		}
	}
}

func TestConcurrent(t *testing.T) {
	fs := openAsset(t, "inline.ext4")
	want, err := describe(fs)
	if err != nil {
		t.Fatal(err)
	}
	f, err := fs.Lookup("f5000")
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.Open()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got, err := describe(fs); err != nil || !slices.Equal(got, want) {
				t.Errorf("walk: %v", err)
			}
			if l, err := fs.Lookup("small/a"); err != nil || l.Size != 2 {
				t.Errorf("lookup: %v", err)
			}
			b := make([]byte, 5000)
			if _, err := r.ReadAt(b, 0); err != nil || !bytes.Equal(b, inlineContent(5000)) {
				t.Errorf("read: %v", err)
			}
		})
	}
	wg.Wait()
}

// Directories nested so that the path of the last is 256 bytes for each.
func TestPathLength(t *testing.T) {
	for _, tt := range []struct {
		depth int
		err   error
	}{{255, nil}, {256, nil}, {257, ErrCorrupt}} {
		im := newImage(1024, 1024, 256, defaultIncompat)
		im.moreInodes(512, 100)
		name := strings.Repeat("n", 255)
		copy(im.block(im.root), im.dir(subdir(12, name)))
		for i := range tt.depth {
			im.setInode(12+i, modeDir|0o700, 1024, flagExtents, extents(0, leaf(0, 1, 300+i)))
			copy(im.block(300+i), im.dir(subdir(uint32(13+i), name)))
		}
		im.setInode(12+tt.depth, modeRegular, 0, 0, nil)
		fs, err := im.open()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := describe(fs); !errors.Is(err, tt.err) {
			t.Errorf("depth %d: got %v", tt.depth, err)
		}
	}
}

// FuzzImage checks that what an image yields is consistent, however little sense
// the image makes. Run it with -fuzzminimizetime 10x: by default, minimizing the
// first new input takes a minute.
func FuzzImage(f *testing.F) {
	for _, build := range []func() *image{
		func() *image {
			im := newImage(1024, 16, 256, defaultIncompat)
			im.file(6000, flagExtents, extents(1, index(0, 10), index(4, 11)))
			copy(im.block(10), extents(0, leaf(0, 1, 12)))
			copy(im.block(11), extents(0, leaf(5, 1, 13)))
			return im
		},
		func() *image {
			im := newImage(1024, 16, 128, incompatFiletype)
			im.setInode(rootInode, modeDir|0o755, 1024, 0, pointers(im.root))
			im.file(20<<10, 0, pointers(8, 0, 9, 0, 0, 0, 0, 0, 0, 0, 0, 0, 10, 11))
			copy(im.block(10), pointers(12, 0, 13))
			return im
		},
		func() *image {
			im := newImage(1024, 16, 256, defaultIncompat|incompatInlineData|incompat64bit)
			put16(im.sb(), 0xFE, 64)
			im.setInode(rootInode, modeDir|0o755, 60, flagInlineData, append(pointers(2), records(56, dirent(12, "f"), dirent(13, "l"))...))
			im.file(70, flagInlineData, []byte("inline"))
			b := im.inode(fileInode)
			put32(b, 160, xattrMagic)
			copy(b[164:], []byte{4, 7, 40, 0, 0, 0, 0, 0, 10, 0, 0, 0, 0, 0, 0, 0, 'd', 'a', 't', 'a'})
			im.setInode(13, modeSymlink|0o777, 4, 0, []byte("here"))
			return im
		},
		func() *image {
			im := newImage(1024, 16, 256, defaultIncompat|incompatEAInode)
			xattrImage(im)
			return im
		},
	} {
		f.Add(build().b)
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 1<<20 {
			return
		}
		fs, err := Open(bytes.NewReader(b), int64(len(b)))
		if err != nil {
			return
		}
		seen := map[string]uint32{}
		twice := map[string]bool{} // of which Lookup finds the first
		fs.Walk(func(e *File) error {
			if e.Path == "" || e.Name == "" || strings.HasPrefix(e.Path, "/") || e.Name == "." || e.Name == ".." || strings.Contains(e.Name, "/") {
				t.Fatalf("path %q, name %q", e.Path, e.Name)
			}
			if _, err := e.Extents(); err == nil {
				checkExtents(t, b, e)
			}
			e.Xattrs()
			if e.FileMode()&iofs.ModeSymlink != 0 {
				e.Target()
			}
			if e.IsDir {
				list, _ := e.ReadDir()
				for _, c := range list {
					if _, err := c.Extents(); err == nil {
						checkExtents(t, b, c)
					}
				}
			}
			if _, ok := seen[e.Path]; ok || twice[strings.TrimSuffix(e.Path, "/"+e.Name)] {
				twice[e.Path] = true
			}
			seen[e.Path] = e.Inode
			return nil
		})
		if files, err := fs.Files(); err == nil {
			Create(make(dirty, 1<<20), 1<<20, files, Options{UUID: uuid})
		}
		looked := 0
		for p, inode := range seen {
			if twice[p] {
				continue
			}
			if l, err := fs.Lookup(p); err != nil || l.Inode != inode {
				t.Fatalf("lookup of %q: %v", p, err)
			}
			if looked++; looked == 100 {
				break
			}
		}
	})
}

// A thousand files of 85 extents each.
func BenchmarkWalkExtents(b *testing.B) {
	im := newImage(4096, 4096, 256, defaultIncompat)
	const files = 1000
	im.moreInodes(2048, 100)
	var fragments, list [][]byte
	for i := range 85 {
		fragments = append(fragments, leaf(i, 1, 3000+2*i))
	}
	for i := range files {
		list = append(list, dirent(uint32(12+i), fmt.Sprintf("file-%04d", i)))
		im.setInode(12+i, modeRegular|0o644, 85*4096, flagExtents, extents(1, index(0, 1000+i)))
		copy(im.block(1000+i), extents(0, fragments...))
	}
	var dir []byte
	for len(list) > 0 {
		n := min(200, len(list))
		dir = append(dir, im.dir(list[:n]...)...)
		list = list[n:]
	}
	copy(im.b[500*4096:], dir)
	im.setInode(rootInode, modeDir|0o755, len(dir), flagExtents, extents(0, leaf(0, len(dir)/4096, 500)))
	fs, err := im.open()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		n := 0
		err := fs.Walk(func(f *File) error { e, err := f.Extents(); n += len(e); return err })
		if err != nil || n != files*85 {
			b.Fatal(n, err)
		}
	}
}
