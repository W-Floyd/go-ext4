package ext4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"testing"

	"io/ioutil"

	"github.com/dsoprea/go-logging"
)

func TestExtentNavigator_Read(t *testing.T) {
	f, inode, err := GetTestInode(TestFileInodeNumber)
	log.PanicIf(err)

	defer f.Close()

	en := NewExtentNavigatorWithReadSeeker(f, inode)

	inodeSize := inode.Size()
	actualBytes := make([]byte, inodeSize)

	for offset := uint64(0); offset < inodeSize; {
		data, err := en.Read(offset)
		log.PanicIf(err)

		copy(actualBytes[offset:], data)
		offset += uint64(len(data))
	}

	expectedBytes, err := ioutil.ReadFile("assets/thejungle.txt")
	log.PanicIf(err)

	if bytes.Compare(actualBytes, expectedBytes) != 0 {
		t.Fatalf("Bytes not read correctly.")
	}
}

func ExampleExtentNavigator_Read() {
	f, inode, err := GetTestInode(TestFileInodeNumber)
	log.PanicIf(err)

	defer f.Close()

	en := NewExtentNavigatorWithReadSeeker(f, inode)

	inodeSize := inode.Size()
	actualBytes := make([]byte, inodeSize)

	for offset := uint64(0); offset < inodeSize; {
		data, err := en.Read(offset)
		log.PanicIf(err)

		copy(actualBytes[offset:], data)
		offset += uint64(len(data))
	}

	// Take the first part, strip some nonprintable characters from the front,
	// and normalize the newlines so that this example tests properly.
	firstPart := string(actualBytes[3:100])
	firstPart = strings.Replace(firstPart, "\r\n", "\n", -1)

	fmt.Println(firstPart)

	// Output:
	//
	// The Project Gutenberg EBook of The Jungle, by Upton Sinclair
	//
	// This eBook is for the use of anyo
}

// checkBlockRuns asserts that BlockRuns, read straight from the image, yields
// `data` (the inode's content) with unmapped blocks as zeros, and that the runs
// are sorted, disjoint and maximal. It returns the number of holes.
func checkBlockRuns(t *testing.T, f *os.File, inode *Inode, data []byte) (holes uint64) {
	en := NewExtentNavigatorWithReadSeeker(f, inode)

	runs, err := en.BlockRuns()
	log.PanicIf(err)

	blockSize := uint64(inode.BlockGroupDescriptor().Superblock().BlockSize())
	size := uint64(len(data))
	nBlocks := (size + blockSize - 1) / blockSize

	mapped := make([]bool, nBlocks)
	for i, r := range runs {
		if r.Count == 0 || r.Logical+r.Count > nBlocks {
			t.Fatalf("run (%d) out of range: %+v", i, r)
		}
		if i > 0 {
			prev := runs[i-1]
			if prev.Logical+prev.Count > r.Logical {
				t.Fatalf("runs (%d) and (%d) unsorted or overlapping: %+v %+v", i-1, i, prev, r)
			}
			if prev.Logical+prev.Count == r.Logical && prev.Physical+prev.Count == r.Physical {
				t.Fatalf("runs (%d) and (%d) not merged: %+v %+v", i-1, i, prev, r)
			}
		}

		for j := uint64(0); j < r.Count; j++ {
			lBlock := r.Logical + j
			mapped[lBlock] = true

			pBlock, hole, err := en.PhysicalBlock(lBlock)
			log.PanicIf(err)
			if hole || pBlock != r.Physical+j {
				t.Fatalf("PhysicalBlock(%d) = (%d, %v), run says (%d)", lBlock, pBlock, hole, r.Physical+j)
			}
		}

		start := r.Logical * blockSize
		end := (r.Logical + r.Count) * blockSize
		if end > size {
			end = size
		}

		actual := make([]byte, end-start)
		_, err := f.ReadAt(actual, int64(r.Physical*blockSize))
		log.PanicIf(err)

		if !bytes.Equal(actual, data[start:end]) {
			t.Fatalf("run (%d) image bytes differ from inode data: %+v", i, r)
		}
	}

	zero := make([]byte, blockSize)
	for lBlock, ok := range mapped {
		if ok {
			continue
		}
		holes++

		_, hole, err := en.PhysicalBlock(uint64(lBlock))
		log.PanicIf(err)
		if !hole {
			t.Fatalf("logical block (%d) mapped but in no run", lBlock)
		}

		start := uint64(lBlock) * blockSize
		end := start + blockSize
		if end > size {
			end = size
		}
		if !bytes.Equal(data[start:end], zero[:end-start]) {
			t.Fatalf("hole at logical block (%d) not zero", lBlock)
		}
	}

	return holes
}

// TestExtentLeafLength maps blocks through one leaf extent, at physical block
// 1000, of each ee_len: 32768 is the longest written extent, above it unwritten
// ones, which read as holes.
func TestExtentLeafLength(t *testing.T) {
	tests := []struct {
		eeLen  uint16
		lBlock uint64
		hole   bool
	}{
		{1, 0, false},
		{1, 1, true},
		{32767, 32766, false},
		{32768, 0, false},
		{32768, 32767, false},
		{32768, 32768, true},
		{32769, 0, true},
		{65535, 32766, true},
		{65535, 32767, true},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.eeLen, "/", tt.lBlock), func(t *testing.T) {
			var b bytes.Buffer
			binary.Write(&b, binary.LittleEndian, ExtentHeaderNode{EhMagic: ExtentMagic, EhEntryCount: 1, EhMax: 4})
			binary.Write(&b, binary.LittleEndian, ExtentLeafNode{EeLogicalBlockCount: tt.eeLen, EeStartPhysicalBlockLo: 1000})
			pBlock, hole, err := (&ExtentNavigator{}).parseHeader(b.Bytes(), tt.lBlock, false)
			if err != nil || hole != tt.hole || !hole && pBlock != 1000+tt.lBlock {
				t.Fatalf("parseHeader = (%d, %v, %v), want hole %v", pBlock, hole, err, tt.hole)
			}
		})
	}
}
