package ext4

import (
	"bytes"
	"encoding/binary"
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

// Every inode in blockmap.ext4 (root included) uses the indirect block map.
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
		"single.bin",
		"small.txt",
		"sparse.bin",
		"subdir",
		"subdir/nested.txt",
		"triple.bin",
	}

	if !reflect.DeepEqual(names, expectedNames) {
		t.Fatalf("hierarchy not correct: %v", names)
	}

	files := []struct {
		path     string
		expected []byte
	}{
		{"small.txt", []byte("hello, block map\n")},
		{"subdir/nested.txt", []byte("nested\n")},
		{"single.bin", blockmapExpected(100<<10, blockmapRegion{0, 100 << 10})},
		{"double.bin", blockmapExpected(400<<10, blockmapRegion{0, 400 << 10})},
		{"sparse.bin", blockmapExpected(600<<10,
			blockmapRegion{0, 4 << 10}, blockmapRegion{100 << 10, 4 << 10}, blockmapRegion{300 << 10, 4 << 10})},
		{"triple.bin", blockmapExpected((70<<20)+(4<<10), blockmapRegion{70 << 20, 4 << 10})},
	}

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
		})
	}
}
