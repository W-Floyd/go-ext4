package ext4

import (
	"fmt"
	"io"
	"io/ioutil"
	"path"
	"testing"

	"github.com/dsoprea/go-logging"
)

func TestMetaBg_Walk(t *testing.T) {
	filepath := path.Join(assetsPath, "metabg.ext4")

	f, inode, err := GetInode(filepath, InodeRootDirectory)
	log.PanicIf(err)

	defer f.Close()

	sb := inode.BlockGroupDescriptor().Superblock()
	if !sb.HasIncompatibleFeature(SbFeatureIncompatMetaBg) {
		t.Fatalf("fixture does not have meta_bg")
	}

	dw, err := NewDirectoryWalk(f, inode.BlockGroupDescriptor(), InodeRootDirectory)
	log.PanicIf(err)

	files, lastGroup := 0, 0
	for {
		name, de, err := dw.Next()
		if err == io.EOF {
			break
		}
		log.PanicIf(err)

		if !de.IsRegular() {
			continue
		}
		files++

		number := int(de.Data().Inode)
		if group := sb.BlockGroupNumberWithAbsoluteInodeNumber(number); group > lastGroup {
			lastGroup = group
		}

		ff, fileInode, err := GetInode(filepath, number)
		log.PanicIf(err)

		actual, err := ioutil.ReadAll(NewInodeReader(NewExtentNavigatorWithReadSeeker(ff, fileInode)))
		ff.Close()
		log.PanicIf(err)

		var i int
		fmt.Sscanf(name, "f%d", &i)
		if string(actual) != fmt.Sprintf("%d\n", i) {
			t.Fatalf("%s: bytes not read correctly: %q", name, actual)
		}
	}

	if files != 128 {
		t.Fatalf("hierarchy not correct: (%d) files", files)
	} else if lastGroup < 16 {
		t.Fatalf("no fixture inode is in a group described outside the first descriptor block")
	}
}

// The expected blocks are those dumpe2fs reports for images of each layout.
func TestSuperblock_blockGroupDescriptorBlock(t *testing.T) {
	const metaBg, is64Bit = SbFeatureIncompatMetaBg, SbFeatureIncompat64bit

	cases := []struct {
		name      string
		blockSize uint32
		data      SuperblockData
		expected  map[uint64]uint64
	}{
		{"no meta_bg", 1024,
			SuperblockData{SFirstDataBlock: 1, SBlocksPerGroup: 256, SFeatureRoCompat: SbFeatureRoCompatSparseSuper},
			map[uint64]uint64{0: 2, 1: 3, 2: 4}},
		{"64-byte descriptors", 1024,
			SuperblockData{SFirstDataBlock: 1, SBlocksPerGroup: 256, SDescSize: 64, SFeatureIncompat: metaBg | is64Bit, SFeatureRoCompat: SbFeatureRoCompatSparseSuper},
			map[uint64]uint64{0: 2, 1: 4097, 2: 8193}},
		{"32-byte descriptors", 1024,
			SuperblockData{SFirstDataBlock: 1, SBlocksPerGroup: 256, SFeatureIncompat: metaBg, SFeatureRoCompat: SbFeatureRoCompatSparseSuper},
			map[uint64]uint64{0: 2, 1: 8193, 2: 16385}},
		{"4096-byte blocks", 4096,
			SuperblockData{SBlocksPerGroup: 256, SDescSize: 64, SFeatureIncompat: metaBg | is64Bit, SFeatureRoCompat: SbFeatureRoCompatSparseSuper},
			map[uint64]uint64{0: 1, 1: 16384}},
		{"superblock in every group", 1024,
			SuperblockData{SFirstDataBlock: 1, SBlocksPerGroup: 256, SDescSize: 64, SFeatureIncompat: metaBg | is64Bit},
			map[uint64]uint64{0: 2, 1: 4098, 2: 8194}},
		{"sparse_super2", 1024,
			SuperblockData{SFirstDataBlock: 1, SBlocksPerGroup: 256, SDescSize: 64, SBackupBgs: [2]uint32{1, 96}, SFeatureCompat: SbFeatureCompatSparseSuperblockV2, SFeatureIncompat: metaBg | is64Bit},
			map[uint64]uint64{0: 2, 1: 4097, 6: 24578}},
		{"converted by a resize", 1024,
			SuperblockData{SFirstDataBlock: 1, SBlocksPerGroup: 256, SDescSize: 64, SFirstMetaBg: 2, SFeatureIncompat: metaBg | is64Bit, SFeatureRoCompat: SbFeatureRoCompatSparseSuper},
			map[uint64]uint64{0: 2, 1: 3, 2: 8193}},
		{"1024-byte blocks with bigalloc", 1024,
			SuperblockData{SBlocksPerGroup: 4096, SDescSize: 64, SFeatureIncompat: metaBg | is64Bit, SFeatureRoCompat: SbFeatureRoCompatSparseSuper},
			map[uint64]uint64{0: 2}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := tc.data
			sb := &Superblock{data: &data, blockSize: tc.blockSize, is64Bit: data.SFeatureIncompat&is64Bit > 0}

			for n, expected := range tc.expected {
				if actual := sb.blockGroupDescriptorBlock(n); actual != expected {
					t.Fatalf("descriptor block (%d) not correct: (%d) != (%d)", n, actual, expected)
				}
			}
		})
	}
}
