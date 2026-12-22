package ext4

import (
	"bytes"
	"encoding/binary"
	"io"
	"io/ioutil"
	"os"
	"path"
	"testing"

	"github.com/dsoprea/go-logging"
)

func TestNewBlockGroupDescriptorListWithReadSeeker(t *testing.T) {
	filepath := path.Join(assetsPath, "tiny.ext4")

	f, err := os.Open(filepath)
	log.PanicIf(err)

	defer f.Close()

	// Skip over the boot-code at the front of the filesystem.
	_, err = f.Seek(Superblock0Offset, io.SeekStart)
	log.PanicIf(err)

	sb, err := NewSuperblockWithReader(f)
	log.PanicIf(err)

	bgdl, err := NewBlockGroupDescriptorListWithReadSeeker(f, sb)
	log.PanicIf(err)

	if len(bgdl.bgds) != 1 {
		t.Fatalf("Expected exactly one BGD: (%d)", len(bgdl.bgds))
	} else if bgdl.bgds[0].Data().BgChecksum != 0xeeda {
		t.Fatalf("BGD checksum is not correct: [%04x]", bgdl.bgds[0].Data().BgChecksum)
	}
}

func TestNewBlockGroupDescriptorListWithReadSeeker_Modified(t *testing.T) {
	const (
		blocksCountLo  = Superblock0Offset + 0x4
		firstDataBlock = Superblock0Offset + 0x14
		blocksPerGroup = Superblock0Offset + 0x20
		blocksCountHi  = Superblock0Offset + 0x150
	)

	put := func(raw []byte, offset int64, value uint32) {
		binary.LittleEndian.PutUint32(raw[offset:], value)
	}

	cases := []struct {
		name   string
		asset  string
		modify func(raw []byte) []byte
		groups int // 0 if it must fail.
	}{
		{"unmodified", "metabg.ext4", func(raw []byte) []byte { return raw }, 18},
		{"truncated after the descriptors", "blockmap.ext4", func(raw []byte) []byte { return raw[:4096] }, 2},
		{"truncated after the last meta_bg descriptors", "metabg.ext4", func(raw []byte) []byte { return raw[:4098*1024] }, 18},
		{"truncated before the last meta_bg descriptors", "metabg.ext4", func(raw []byte) []byte { return raw[:4097*1024] }, 0},
		{"block count far past the image", "inline.ext4", func(raw []byte) []byte {
			put(raw, blocksCountHi, 1<<15)
			put(raw, blocksPerGroup, 8)
			return raw
		}, 0},
		{"block count far past the image, meta_bg", "metabg.ext4", func(raw []byte) []byte {
			put(raw, blocksCountHi, 1<<15)
			put(raw, blocksPerGroup, 8)
			return raw
		}, 0},
		{"largest block count", "inline.ext4", func(raw []byte) []byte {
			put(raw, blocksCountHi, 0xffffffff)
			put(raw, blocksCountLo, 0xffffffff)
			return raw
		}, 0},
		{"no blocks per group", "inline.ext4", func(raw []byte) []byte {
			put(raw, blocksPerGroup, 0)
			return raw
		}, 0},
		{"block count below the first data block", "inline.ext4", func(raw []byte) []byte {
			put(raw, blocksCountLo, 1)
			put(raw, firstDataBlock, 2)
			return raw
		}, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := ioutil.ReadFile(path.Join(assetsPath, tc.asset))
			log.PanicIf(err)

			rs := bytes.NewReader(tc.modify(raw))

			_, err = rs.Seek(Superblock0Offset, io.SeekStart)
			log.PanicIf(err)

			var bgdl *BlockGroupDescriptorList
			sb, err := NewSuperblockWithReader(rs)
			if err == nil {
				if !sb.Is64Bit() && tc.groups == 0 {
					t.Fatalf("fixture is not 64bit")
				}
				bgdl, err = NewBlockGroupDescriptorListWithReadSeeker(rs, sb)
			}

			if tc.groups == 0 {
				if err == nil {
					t.Fatalf("opened without an error")
				}
				return
			}

			log.PanicIf(err)
			if len(bgdl.bgds) != tc.groups {
				t.Fatalf("group count not correct: (%d) != (%d)", len(bgdl.bgds), tc.groups)
			}
		})
	}
}
