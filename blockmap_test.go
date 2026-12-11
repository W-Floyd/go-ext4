package ext4

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"io"
	"io/ioutil"
	"path"
	"reflect"
	"sort"
	"testing"

	"github.com/dsoprea/go-logging"
)

// blockmapPattern mirrors scripts/make_blockmap_fixture.sh: each 4-byte word
// holds its own file offset.
func blockmapPattern(buf []byte, off, n int) {
	for o := off; o < off+n; o += 4 {
		binary.LittleEndian.PutUint32(buf[o:], uint32(o))
	}
}

type blockmapRegion struct{ off, n int }

func blockmapExpected(size int, regions ...blockmapRegion) []byte {
	buf := make([]byte, size)
	for _, r := range regions {
		blockmapPattern(buf, r.off, r.n)
	}
	return buf
}

// Every inode in blockmap.ext4 (root included) uses the indirect block map;
// many/ is also a hash-tree directory, read linearly.
func TestBlockMap_Walk(t *testing.T) {
	filepath := path.Join(assetsPath, "blockmap.ext4")

	f, inode, err := GetInode(filepath, InodeRootDirectory)
	log.PanicIf(err)

	defer f.Close()

	if inode.Flag(InodeFlagExtents) {
		t.Fatalf("fixture root inode unexpectedly uses extents")
	}

	bgd := inode.BlockGroupDescriptor()

	dw, err := NewDirectoryWalk(f, bgd, InodeRootDirectory)
	log.PanicIf(err)

	inodes := make(map[string]int)
	names := make([]string, 0)
	for {
		fullPath, de, err := dw.Next()
		if err == io.EOF {
			break
		}
		log.PanicIf(err)

		inodes[fullPath] = int(de.Data().Inode)
		names = append(names, fullPath)
	}

	sort.Strings(names)

	expectedNames := []string{
		"double.bin",
		"lost+found",
		"many",
		"single.bin",
		"small.txt",
		"sparse.bin",
		"subdir",
		"subdir/nested.txt",
		"triple.bin",
	}
	for i := 0; i < 200; i++ {
		expectedNames = append(expectedNames, fmt.Sprintf("many/entry-%03d-with-a-long-name", i))
	}
	sort.Strings(expectedNames)

	if !reflect.DeepEqual(names, expectedNames) {
		t.Fatalf("hierarchy not correct: %v", names)
	}

	// The fixture's last block group is partial; an inode there must resolve.
	sb := bgd.Superblock()
	if (sb.BlockCount()-uint64(sb.Data().SFirstDataBlock))%uint64(sb.Data().SBlocksPerGroup) == 0 {
		t.Fatalf("fixture's last block group is not partial")
	}
	if sb.BlockGroupNumberWithAbsoluteInodeNumber(inodes["subdir/nested.txt"]) != int(sb.BlockGroupCount())-1 {
		t.Fatalf("fixture inode not in the last block group")
	}

	mf, manyInode, err := GetInode(filepath, inodes["many"])
	log.PanicIf(err)
	mf.Close()
	if !manyInode.Flag(InodeFlagIndex) {
		t.Fatalf("fixture many/ is not a hash-tree directory")
	}

	files := []struct {
		path     string
		expected []byte
	}{
		{"small.txt", []byte("hello, block map\n")},
		{"subdir/nested.txt", []byte("nested\n")},
		{"many/entry-199-with-a-long-name", []byte("199\n")},
		{"single.bin", blockmapExpected(100<<10, blockmapRegion{0, 100 << 10})},
		{"double.bin", blockmapExpected(400<<10, blockmapRegion{0, 400 << 10})},
		{"sparse.bin", blockmapExpected(600<<10,
			blockmapRegion{0, 4 << 10}, blockmapRegion{100 << 10, 4 << 10}, blockmapRegion{300 << 10, 4 << 10})},
		{"triple.bin", blockmapExpected((70<<20)+(4<<10), blockmapRegion{70 << 20, 4 << 10})},
	}

	holes := uint64(0)
	for _, tc := range files {
		t.Run(tc.path, func(t *testing.T) {
			ff, fileInode, err := GetInode(filepath, inodes[tc.path])
			log.PanicIf(err)

			defer ff.Close()

			if fileInode.Flag(InodeFlagExtents) {
				t.Fatalf("fixture inode unexpectedly uses extents")
			}

			actual, err := ioutil.ReadAll(NewInodeReader(NewExtentNavigatorWithReadSeeker(ff, fileInode)))
			log.PanicIf(err)

			if !bytes.Equal(actual, tc.expected) {
				t.Fatalf("bytes not read correctly")
			}

			holes += checkBlockRuns(t, ff, fileInode, actual)
		})
	}

	if holes == 0 {
		t.Fatalf("no fixture file exercised a hole")
	}
}
