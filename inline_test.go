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
	"strings"
	"testing"

	"github.com/dsoprea/go-logging"
)

// inlineContent mirrors scripts/make_inline_fixture.sh.
func inlineContent(n int) []byte {
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(33 + i%94)
	}
	return data
}

type inlineImage struct {
	raw  []byte
	bgdl *BlockGroupDescriptorList
}

func openInlineImage(t *testing.T) *inlineImage {
	raw, err := ioutil.ReadFile(path.Join(assetsPath, "inline.ext4"))
	log.PanicIf(err)

	image := &inlineImage{raw: raw}
	image.reload()
	return image
}

func (image *inlineImage) reload() {
	rs := bytes.NewReader(image.raw)

	_, err := rs.Seek(Superblock0Offset, io.SeekStart)
	log.PanicIf(err)

	sb, err := NewSuperblockWithReader(rs)
	log.PanicIf(err)

	image.bgdl, err = NewBlockGroupDescriptorListWithReadSeeker(rs, sb)
	log.PanicIf(err)
}

func (image *inlineImage) bgd(number int) *BlockGroupDescriptor {
	bgd, err := image.bgdl.GetWithAbsoluteInode(number)
	log.PanicIf(err)
	return bgd
}

func (image *inlineImage) inode(number int) *Inode {
	inode, err := NewInodeWithReadSeeker(image.bgd(number), bytes.NewReader(image.raw), number)
	log.PanicIf(err)
	return inode
}

// inodeBytes is the on-disk inode, to be modified in place.
func (image *inlineImage) inodeBytes(number int) []byte {
	sb := image.bgdl.sb
	size := int(sb.Data().SInodeSize)
	offset := int(image.bgd(number).InodeTableBlock())*int(sb.BlockSize()) +
		sb.BlockGroupInodeNumberWithAbsoluteInodeNumber(number)*size
	return image.raw[offset : offset+size]
}

func (image *inlineImage) read(inode *Inode) ([]byte, error) {
	return ioutil.ReadAll(NewInodeReader(NewExtentNavigatorWithReadSeeker(bytes.NewReader(image.raw), inode)))
}

// walk fails the test if the walk doesn't end.
func (image *inlineImage) walk(t *testing.T) (inodes map[string]int, err error) {
	dw, err := NewDirectoryWalk(bytes.NewReader(image.raw), image.bgd(InodeRootDirectory), InodeRootDirectory)
	log.PanicIf(err)

	inodes = make(map[string]int)
	for i := 0; i < 1000; i++ {
		fullPath, de, err := dw.Next()
		if err == io.EOF {
			return inodes, nil
		} else if err != nil {
			return inodes, err
		}
		inodes[fullPath] = int(de.Data().Inode)
	}

	t.Fatalf("walk did not end")
	return nil, nil
}

func TestInlineData_Walk(t *testing.T) {
	image := openInlineImage(t)

	inodes, err := image.walk(t)
	log.PanicIf(err)

	names := make([]string, 0)
	for name := range inodes {
		names = append(names, name)
	}
	sort.Strings(names)

	files := map[string][]byte{"small/a": []byte("a\n"), "small/b": []byte("b\n")}
	for _, n := range []int{0, 1, 59, 60, 61, 150, 5000} {
		files[fmt.Sprintf("f%d", n)] = inlineContent(n)
	}
	for i := 0; i < 10; i++ {
		files[fmt.Sprintf("spill/entry-%d", i)] = []byte(fmt.Sprintf("%d\n", i))
	}
	for i := 0; i < 60; i++ {
		files[fmt.Sprintf("grown/entry-%02d", i)] = []byte(fmt.Sprintf("%d\n", i))
	}

	files["grown/"+strings.Repeat("n", 255)] = []byte("long\n")

	// Neither inline nor in blocks: a short symlink's target is in i_block.
	fastSymlinks := map[string]bool{"links/l1": true, "links/l59": true}
	for _, n := range []int{1, 59, 60, 150, 500} {
		files[fmt.Sprintf("links/l%d", n)] = bytes.Repeat([]byte("t"), n)
	}

	expectedNames := []string{"grown", "links", "lost+found", "small", "spill"}
	for name := range files {
		expectedNames = append(expectedNames, name)
	}
	sort.Strings(expectedNames)

	if !reflect.DeepEqual(names, expectedNames) {
		t.Fatalf("hierarchy not correct: %v", names)
	}

	for name, expected := range files {
		inode := image.inode(inodes[name])

		if inline := name != "f5000" && name != "links/l500" && !fastSymlinks[name]; inode.Flag(InodeFlagInlineData) != inline {
			t.Fatalf("%s: fixture inode inline is not %v", name, inline)
		}

		actual, err := image.read(inode)
		log.PanicIf(err)
		if !bytes.Equal(actual, expected) {
			t.Fatalf("%s: bytes not read correctly", name)
		}

		if name != "f5000" && name != "links/l500" {
			_, _, err = NewExtentNavigatorWithReadSeeker(bytes.NewReader(image.raw), inode).PhysicalBlock(0)
			if err == nil {
				t.Fatalf("%s: inode without blocks has a block mapping", name)
			}
		}

		data, err := inode.InlineData()
		if !inode.Flag(InodeFlagInlineData) {
			if err == nil {
				t.Fatalf("%s: inline data returned for an inode without any", name)
			}
			continue
		}
		log.PanicIf(err)
		if !bytes.Equal(data, expected) {
			t.Fatalf("%s: inline data not correct", name)
		}
	}

	directories := []struct {
		number        int
		inline, spill bool
	}{
		{InodeRootDirectory, true, true},
		{inodes["small"], true, false},
		{inodes["spill"], true, true},
		{inodes["grown"], false, true},
	}
	for _, tc := range directories {
		inode := image.inode(tc.number)
		if inode.Flag(InodeFlagInlineData) != tc.inline || (inode.Size() > 60) != tc.spill {
			t.Fatalf("directory inode (%d) is not laid out as the fixture intends", tc.number)
		}

		db := NewDirectoryBrowser(bytes.NewReader(image.raw), inode)
		for _, expected := range []struct {
			name   string
			number int
		}{{".", tc.number}, {"..", InodeRootDirectory}} {
			de, err := db.Next()
			log.PanicIf(err)
			if de.Name() != expected.name || int(de.Data().Inode) != expected.number || !de.IsDirectory() {
				t.Fatalf("directory inode (%d): unexpected entry %s", tc.number, de)
			}
		}
	}
}

// In the fixture's inodes the xattr magic is at 160, the first entry at 164,
// and IBlock at 40.
func TestInlineData_Modified(t *testing.T) {
	const (
		iblock = 40
		magic  = 160
		first  = 164
	)

	put16 := func(offset int, value uint16) func(raw []byte) {
		return func(raw []byte) { binary.LittleEndian.PutUint16(raw[offset:], value) }
	}
	put32 := func(offset int, value uint32) func(raw []byte) {
		return func(raw []byte) { binary.LittleEndian.PutUint32(raw[offset:], value) }
	}
	// xattr entries replacing the inode's; each value goes where it says.
	entries := func(raw []byte, list ...[]byte) {
		area := raw[first:]
		for i := range area {
			area[i] = 0
		}
		offset := 0
		for _, entry := range list {
			offset += copy(area[offset:], entry)
		}
	}
	entry := func(index uint8, name string, valueOffset uint16, size uint32) []byte {
		b := make([]byte, 16+(len(name)+3)&^3)
		b[0], b[1] = uint8(len(name)), index
		binary.LittleEndian.PutUint16(b[2:], valueOffset)
		binary.LittleEndian.PutUint32(b[8:], size)
		copy(b[16:], name)
		return b
	}
	value := inlineContent(150)[60:]

	cases := []struct {
		name   string
		path   string
		modify func(raw []byte)
		ok     bool
	}{
		{"unmodified file", "f150", func(raw []byte) {}, true},
		{"unmodified directory", "spill", func(raw []byte) {}, true},
		{"other xattrs first", "f150", func(raw []byte) {
			entries(raw, entry(1, "data", 200, 4), entry(7, "dat", 204, 4), entry(7, "data", 100, 90))
			copy(raw[first+100:], value)
		}, true},
		{"value ends the inode", "f150", func(raw []byte) {
			entries(raw, entry(7, "data", 348-92, 90))
			copy(raw[first+348-92:], value)
		}, true},
		{"no xattrs, all in i_block", "f60", func(raw []byte) {
			entries(raw)
			put32(magic, 0)(raw)
		}, true},
		{"no extra inode size, all in i_block", "f60", put16(128, 0), true},

		{"bad xattr magic", "f150", put32(magic, 0xEA020001), false},
		{"no xattrs", "f150", put32(magic, 0), false},
		{"no extra inode size", "f150", put16(128, 0), false},
		{"extra inode size past the inode", "f150", put16(128, 0xfffc), false},
		{"extra inode size unaligned", "f150", put16(128, 33), false},
		{"extra inode size leaves no xattr space", "f150", put16(128, 384), false},
		{"no system.data", "f150", func(raw []byte) { entries(raw, entry(1, "data", 100, 90)) }, false},
		{"two system.data", "f150", func(raw []byte) {
			entries(raw, entry(7, "data", 100, 90), entry(7, "data", 100, 90))
		}, false},
		{"name past the inode", "f150", func(raw []byte) {
			entries(raw, entry(1, string(make([]byte, 255)), 0, 0), entry(1, "x", 0, 0))
			raw[first+16+256] = 255
		}, false},
		{"entries not terminated", "f150", func(raw []byte) {
			entries(raw)
			for i := first; i < len(raw); i++ {
				raw[i] = 1
			}
		}, false},
		{"value offset past the inode", "f150", put16(first+2, 0xffff), false},
		{"value offset in the entries", "f150", put16(first+2, 0), false},
		{"value size past the inode", "f150", put32(first+8, 0xffffffff), false},
		{"value in another inode", "f150", put32(first+4, 12), false},
		{"size over the inline bytes", "f150", put32(4, 151), false},
		{"size over the inline bytes, all in i_block", "f60", put32(4, 61), false},
		{"64-bit size", "f150", put32(108, 1), false},

		{"i_block rec_len 0", "spill", put16(iblock+4+4, 0), false},
		{"i_block rec_len too short for the name", "spill", put16(iblock+4+4, 12), false},
		{"i_block rec_len unaligned", "spill", put16(iblock+4+4, 17), false},
		{"i_block rec_len past its run", "spill", put16(iblock+4+4, 60), false},
		{"i_block rec_len leaves a partial record", "spill", put16(iblock+4+4, 48), false},
		{"xattr rec_len 0", "spill", func(raw []byte) {
			put16(first+int(binary.LittleEndian.Uint16(raw[first+2:]))+4, 0)(raw)
		}, false},
		{"xattr rec_len past its run", "spill", func(raw []byte) {
			put16(first+int(binary.LittleEndian.Uint16(raw[first+2:]))+4, 116)(raw)
		}, false},
		{"directory size over the inline bytes", "spill", put32(4, 173), false},
		{"directory lists itself", "spill", func(raw []byte) {
			copy(raw[iblock+4:], raw[iblock:iblock+4])
			binary.LittleEndian.PutUint32(raw[iblock+4:], InodeRootDirectory)
			raw[iblock+4+7] = FileTypeDirectory
		}, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			image := openInlineImage(t)
			inodes, err := image.walk(t)
			log.PanicIf(err)

			number := inodes[tc.path]
			raw := image.inodeBytes(number)
			if binary.LittleEndian.Uint32(raw[magic:]) != 0xEA020000 {
				t.Fatalf("fixture's xattrs are not where expected")
			}
			tc.modify(raw)

			if tc.path == "spill" {
				modified, err := image.walk(t)
				if (err == nil) != tc.ok {
					t.Fatalf("unexpected result: %v", err)
				}
				if tc.ok && !reflect.DeepEqual(modified, inodes) {
					t.Fatalf("hierarchy not correct: %v", modified)
				}
				return
			}

			var size int
			fmt.Sscanf(tc.path, "f%d", &size)

			inode := image.inode(number)
			data, dataErr := inode.InlineData()
			read, readErr := image.read(inode)
			if (dataErr == nil) != tc.ok || (readErr == nil) != tc.ok {
				t.Fatalf("unexpected result: %v, %v", dataErr, readErr)
			}
			if tc.ok && (!bytes.Equal(data, inlineContent(size)) || !bytes.Equal(read, data)) {
				t.Fatalf("bytes not read correctly")
			}
		})
	}
}

func TestDirectoryWalk_BlockLoop(t *testing.T) {
	image := openInlineImage(t)
	inodes, err := image.walk(t)
	log.PanicIf(err)

	inode := image.inode(inodes["grown"])
	block, _, err := NewExtentNavigatorWithReadSeeker(bytes.NewReader(image.raw), inode).PhysicalBlock(0)
	log.PanicIf(err)

	// The third record, after "." and "..", becomes the directory itself.
	record := image.raw[int(block)*int(image.bgdl.sb.BlockSize())+24:]
	binary.LittleEndian.PutUint32(record, uint32(inodes["grown"]))
	record[7] = FileTypeDirectory

	if _, err := image.walk(t); err == nil {
		t.Fatalf("directory that lists itself was walked without an error")
	}
}

func TestInlineData_FeatureMissing(t *testing.T) {
	image := openInlineImage(t)
	inodes, err := image.walk(t)
	log.PanicIf(err)

	features := image.raw[Superblock0Offset+0x60:]
	binary.LittleEndian.PutUint32(features, binary.LittleEndian.Uint32(features)&^SbFeatureIncompatInlineData)
	image.reload()

	if _, err := image.inode(inodes["f60"]).InlineData(); err == nil {
		t.Fatalf("inline data read without the feature")
	}
}
