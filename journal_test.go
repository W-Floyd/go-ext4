package ext4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"testing"
)

// journalImage is a filesystem of 1024-byte blocks whose journal is blocks 32 to 47 and has nothing
// but its superblock. Blocks 20 to 31 are of '.', for a journal to replace.
func journalImage(compat, incompat uint32) *image {
	im := newImage(1024, 64, 256, defaultIncompat|incompatRecover)
	put32(im.sb(), 0x5C, compatHasJournal)
	put32(im.sb(), 0xE0, journalInode)
	im.setInode(journalInode, modeRegular|0o600, 16<<10, flagExtents, extents(0, leaf(0, 16, 32)))
	for n := 20; n < 32; n++ {
		im.fill(n, '.')
	}
	b := im.block(32)
	for at, v := range map[int]uint32{0: 0xC03B3998, 0x04: 4, 0x0C: 1024, 0x10: 16, 0x14: 1, 0x18: 7, 0x1C: 1, 0x24: compat, 0x28: incompat, 0x40: 1} {
		binary.BigEndian.PutUint32(b[at:], v)
	}
	copy(b[0x30:], "the journal's id")
	if incompat&(journalIncompatCsumV2|journalIncompatCsumV3) != 0 {
		b[0x50] = 4
	}
	im.sumJournal()
	return im
}

func (im *image) sumJournal() {
	if b := im.block(32); b[0x50] == 4 {
		clear(b[0xFC:0x100])
		binary.BigEndian.PutUint32(b[0xFC:], crc(math.MaxUint32, b))
	}
}

// log puts blocks in the journal from one of its own on, in its circle of 1 to 15.
func (im *image) log(at int, blocks ...[]byte) {
	for i, b := range blocks {
		n := im.block(32 + 1 + (at-1+i)%15)
		clear(n)
		copy(n, b)
	}
}

func be32(v ...uint32) []byte {
	var b []byte
	for _, v := range v {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	return b
}

func record(kind, sequence uint32, rest ...[]byte) []byte {
	return append(be32(0xC03B3998, kind, sequence), bytes.Join(rest, nil)...)
}

// describes is a descriptor without checksums: the last of the blocks is marked so.
func describes(sequence uint32, blocks ...uint32) []byte {
	var tags [][]byte
	for i, n := range blocks {
		flags := uint32(2)
		if i == 0 {
			flags = 0
		}
		if i == len(blocks)-1 {
			flags |= 8
		}
		tags = append(tags, be32(n, flags))
		if i == 0 {
			tags = append(tags, make([]byte, 16))
		}
	}
	return record(1, sequence, tags...)
}

func commits(sequence uint32, when uint32) []byte {
	return record(2, sequence, make([]byte, 0x34-12), be32(when))
}

func revokes(sequence uint32, blocks ...uint32) []byte {
	return record(5, sequence, be32(uint32(16+4*len(blocks))), be32(blocks...))
}

func blockOf(c byte) []byte { return bytes.Repeat([]byte{c}, 1024) }

// summed gives blocks checksums of version 2 or 3, those that are described too.
func summed(version int, blocks ...[]byte) [][]byte {
	be := binary.BigEndian
	seed := crc(math.MaxUint32, []byte("the journal's id"))
	var out [][]byte
	for i, b := range blocks {
		b = append(bytes.Clone(b), make([]byte, 1024-len(b))...)
		if be.Uint32(b) == 0xC03B3998 {
			switch be.Uint32(b[4:]) {
			case 1:
				old := bytes.Clone(b[12:])
				clear(b[12:])
				to := b[12:]
				for n := 1; ; n++ {
					block, flags := be.Uint32(old), be.Uint32(old[4:])
					old = old[8:]
					sum := crc(crc(seed, b[8:12]), blocks[i+n])
					size := 10
					if version == 3 {
						copy(to, be32(block, flags, 0, sum))
						size = 16
					} else {
						copy(to, be32(block, sum<<16|flags))
					}
					to = to[size:]
					if flags&2 == 0 {
						old, to = old[16:], to[16:]
					}
					if flags&8 != 0 {
						break
					}
				}
				be.PutUint32(b[1020:], crc(seed, b))
			case 2:
				be.PutUint32(b[0x10:], crc(seed, b))
			case 5:
				be.PutUint32(b[1020:], crc(seed, b))
			}
		}
		out = append(out, b)
	}
	return out
}

func TestRecover(t *testing.T) {
	const (
		v2   = journalIncompatCsumV2
		v3   = journalIncompatCsumV3
		dots = "............"
	)
	one := [][]byte{describes(7, 20, 21), blockOf('a'), blockOf('b'), commits(7, 100)}
	two := [][]byte{describes(8, 21, 22), blockOf('c'), blockOf('d'), commits(8, 200)}
	both := slices.Concat(one, two)
	flip := func(blocks [][]byte, n, at int) [][]byte {
		blocks[n][at] ^= 1
		return blocks
	}
	log := func(at int, blocks ...[]byte) func(*image) { return func(im *image) { im.log(at, blocks...) } }
	super := func(at int, v uint32, blocks ...[]byte) func(*image) {
		return func(im *image) {
			im.log(1, blocks...)
			binary.BigEndian.PutUint32(im.block(32)[at:], v)
			im.sumJournal()
		}
	}
	escaped := describes(7, 20)
	escaped[12+7] |= 1
	oldSummed := func(sum uint32, kind byte) [][]byte {
		c := commits(7, 100)
		c[12], c[13] = kind, 4
		binary.BigEndian.PutUint32(c[16:], sum)
		return [][]byte{one[0], one[1], one[2], c}
	}
	full := append([][]byte{describes(7, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 20)}, make([][]byte, 13)...)
	for i := range 13 {
		full[1+i] = blockOf('a' + byte(i))
	}
	full = append(full, commits(7, 1))

	for _, tt := range []struct {
		name             string
		compat, incompat uint32
		edit             func(*image)
		want             string // a byte of each of blocks 20 to 31, or the error
		is               error
	}{
		{"nothing", 0, 0, log(1), dots, nil},
		{"one", 0, 0, log(1, one...), "ab..........", nil},
		{"two", 0, 0, log(1, both...), "acd.........", nil},
		{"an empty log", 0, 0, super(0x1C, 0, both...), dots, nil},
		{"no commit", 0, 0, log(1, slices.Concat(one, two[:3])...), "ab..........", nil},
		{"only what is described", 0, 0, log(1, one[:2]...), dots, nil},
		{"another number", 0, 0, log(1, slices.Concat(one, [][]byte{describes(9, 21), blockOf('c'), commits(9, 200)})...), "ab..........", nil},
		{"the number before", 0, 0, log(1, slices.Concat(one, one)...), "ab..........", nil},
		{"another kind", 0, 0, log(1, slices.Concat(one, [][]byte{record(6, 8)}, two)...), "ab..........", nil},
		{"two descriptors", 0, 0, log(1, describes(7, 20), blockOf('a'), describes(7, 21), blockOf('b'), commits(7, 1)), "ab..........", nil},
		{"round the end", 0, 0, func(im *image) { super(0x1C, 13)(im); im.log(13, both...) }, "acd.........", nil},
		{"all of the log", 0, 0, log(1, full...), "mbcdefghijkl", nil},
		{"more than the log", 0, 0, log(1, describes(7, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 20, 21, 22)), dots, nil},
		{"more than the log, and then a commit", 0, 0, log(1, describes(7, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 20, 21, 22, 23), blockOf('a'), commits(7, 1)), dots, nil},
		{"descriptors without end", 0, 0, log(1, slices.Repeat([][]byte{record(1, 7, be32(20, 8))}, 15)...), dots, nil},
		{"revocations without end", 0, 0, log(1, slices.Repeat([][]byte{revokes(7, 20)}, 15)...), dots, nil},
		{"numbers that wrap", 0, 0, func(im *image) {
			super(0x18, math.MaxUint32)(im)
			im.log(1, describes(math.MaxUint32, 20, 21), blockOf('a'), blockOf('b'), commits(math.MaxUint32, 1),
				describes(0, 21, 22), blockOf('c'), blockOf('d'), revokes(0, 20), commits(0, 2))
		}, ".cd.........", nil},
		{"escaped", 0, 0, log(1, escaped, append(make([]byte, 4), blockOf('a')[4:]...), commits(7, 1)), "\xC0...........", nil},

		{"revoked later", 0, 1, log(1, slices.Concat(one, [][]byte{revokes(8, 20), commits(8, 1)})...), ".b..........", nil},
		{"revoked in the same", 0, 1, log(1, describes(7, 20, 21), blockOf('a'), blockOf('b'), revokes(7, 21), commits(7, 1)), "a...........", nil},
		{"revoked before", 0, 1, log(1, slices.Concat([][]byte{revokes(7, 21), commits(7, 1)}, two)...), ".cd.........", nil},
		{"revoked without a commit", 0, 1, log(1, slices.Concat(one, [][]byte{revokes(8, 20)})...), "ab..........", nil},
		{"revoked and written", 0, 1, log(1, slices.Concat(one, [][]byte{revokes(8, 21)}, [][]byte{commits(8, 1)},
			[][]byte{describes(9, 21), blockOf('e'), commits(9, 1)})...), "ae..........", nil},
		{"revocations cut short", 0, 1, log(1, record(5, 7, be32(15))), "revocations of 15 bytes", ErrCorrupt},
		{"revocations past the block", 0, 1, log(1, record(5, 7, be32(1025))), "revocations of 1025 bytes", ErrCorrupt},
		{"revocations over a checksum", 0, 1 | v3, log(1, summed(3, record(5, 7, be32(1021)))...), "revocations of 1021 bytes", ErrCorrupt},

		{"64-bit", 0, 2, log(1, record(1, 7, be32(20, 2, 0, 21, 10, 0)), blockOf('a'), blockOf('b'), record(5, 7, be32(24), be32(0, 20)), commits(7, 1)), ".b..........", nil},
		{"a high block", 0, 2, log(1, record(1, 7, be32(20, 10, 1)), blockOf('a'), commits(7, 1)), "block 4294967316 is outside", ErrCorrupt},
		{"a block past the last", 0, 0, log(1, describes(7, 64), blockOf('a'), commits(7, 1)), "block 64 is outside", ErrCorrupt},
		{"a block past the last, revoked", 0, 1, log(1, describes(7, 64), blockOf('a'), revokes(7, 64), commits(7, 1)), dots, nil},

		{"checksums of version 2", 0, 1 | v2, log(1, summed(2, slices.Concat(both, [][]byte{revokes(9, 20), commits(9, 300)})...)...), ".cd.........", nil},
		{"checksums of version 3", 0, 1 | v3, log(1, summed(3, slices.Concat(both, [][]byte{revokes(9, 20), commits(9, 300)})...)...), ".cd.........", nil},
		{"a damaged block, of 2", 0, v2, log(1, flip(summed(2, both...), 5, 500)...), "block 21 of transaction 8 has a wrong checksum", ErrCorrupt},
		{"a damaged block, of 3", 0, v3, log(1, flip(summed(3, both...), 1, 0)...), "block 20 of transaction 7 has a wrong checksum", ErrCorrupt},
		{"a damaged commit", 0, v3, log(1, flip(summed(3, both...), 7, 900)...), "transaction 8 is damaged", ErrCorrupt},
		{"a damaged commit, not waited for", 0, v3 | 4, log(1, flip(summed(3, both...), 7, 900)...), "ab..........", nil},
		{"a damaged descriptor", 0, v3, log(1, flip(summed(3, both...), 4, 900)...), "transaction 8 is damaged", ErrCorrupt},
		{"a damaged descriptor, not waited for", 0, v3 | 4, log(1, flip(summed(3, both...), 4, 900)...), "transaction 8 is damaged", ErrCorrupt},
		{"a damaged first descriptor", 0, v3, log(1, flip(summed(3, one...), 0, 900)...), "transaction 7 is damaged", ErrCorrupt},
		{"a damaged descriptor without a commit", 0, v3, log(1, flip(summed(3, slices.Concat(one, two[:3])...), 4, 900)...), "ab..........", nil},
		{"damaged revocations", 0, 1 | v3, log(1, flip(summed(3, slices.Concat(one, [][]byte{revokes(8, 20), commits(8, 200)})...), 4, 900)...), "transaction 8 is damaged", ErrCorrupt},
		{"a damaged transaction from before", 0, v3, log(1, flip(summed(3, slices.Concat(one, two[:3], [][]byte{commits(8, 99)})...), 4, 900)...), "ab..........", nil},
		{"a damaged commit from before", 0, v3, log(1, flip(summed(3, slices.Concat(one, two[:3], [][]byte{commits(8, 99)})...), 7, 900)...), "ab..........", nil},
		{"no checksums where there should be", 0, v3, log(1, one...), dots, nil},

		// Of the descriptor and the two blocks, by another implementation.
		{"old checksum", 1, 0, log(1, oldSummed(0x67348136, 1)...), "ab..........", nil},
		{"two old checksums", 1, 0, log(1, slices.Concat(oldSummed(0x67348136, 1), two[:3], [][]byte{append(record(2, 8, []byte{1, 4, 0, 0}, be32(0x888F41F0)), make([]byte, 40)...)})...), "acd.........", nil},
		{"wrong old checksum", 1, 0, log(1, oldSummed(0x67348136^1, 1)...), "transaction 7 is damaged", ErrCorrupt},
		{"old checksum of another kind", 1, 0, log(1, oldSummed(0x67348136, 2)...), "transaction 7 is damaged", ErrCorrupt},
		{"wrong old checksum, not waited for", 1, 4, log(1, oldSummed(0x67348136^1, 1)...), dots, nil},
		{"no old checksum", 1, 0, log(1, one...), "ab..........", nil},

		{"first superblock", 0, 0, func(im *image) { super(4, 3, one...)(im); super(0x28, 0xFFFFFFFF, one...)(im) }, "ab..........", nil},
		{"no superblock", 0, 0, super(0, 0xC03B3999), "no superblock", ErrCorrupt},
		{"a commit for a superblock", 0, 0, super(4, 2), "no superblock", ErrCorrupt},
		{"a damaged superblock", 0, v3, func(im *image) { im.block(32)[0x200] ^= 1 }, "the superblock's checksum is wrong", ErrCorrupt},
		{"two versions", 0, v2 | v3, log(1), "two versions", ErrCorrupt},
		{"an old version too", 1, v3, log(1), "two versions", ErrCorrupt},
		{"another checksum", 0, v3, func(im *image) { im.block(32)[0x50] = 1 }, "checksum type 1", ErrUnsupported},
		{"unknown feature", 0, 0x40, log(1), "incompat bits 0x40", ErrUnsupported},
		{"another block size", 0, 0, super(0x0C, 4096), "of 4096 bytes", ErrCorrupt},
		{"longer than its file", 0, 0, super(0x10, 17), "blocks 1 to 17", ErrCorrupt},
		{"no blocks", 0, 0, super(0x10, 1), "blocks 1 to 1", ErrCorrupt},
		{"log over the superblock", 0, 0, super(0x14, 0), "blocks 0 to 16", ErrCorrupt},
		{"start past the end", 0, 0, super(0x1C, 16), "from 16", ErrCorrupt},
		{"start before the first", 0, 0, func(im *image) { super(0x14, 3)(im); super(0x1C, 2)(im) }, "from 2", ErrCorrupt},

		{"no journal", 0, 0, func(im *image) { put32(im.sb(), 0x5C, 0) }, "there is none", ErrCorrupt},
		{"no inode", 0, 0, func(im *image) { put32(im.sb(), 0xE0, 0) }, "no inode 0", ErrCorrupt},
		{"on another device", 0, 0, func(im *image) { put32(im.sb(), 0xE0, 0); put32(im.sb(), 0xE4, 0x801) }, "another device", ErrUnsupported},
		{"a directory", 0, 0, func(im *image) { put32(im.sb(), 0xE0, rootInode) }, "inode 2 has mode 040755", ErrCorrupt},
		{"an empty file", 0, 0, func(im *image) { put32(im.sb(), 0xE0, fileInode) }, "of 0 bytes", ErrCorrupt},
		{"a hole", 0, 0, func(im *image) {
			im.setInode(journalInode, modeRegular|0o600, 16<<10, flagExtents, extents(0, leaf(0, 15, 32)))
		}, "a hole", ErrCorrupt},
		{"cut short", 0, 0, func(im *image) { im.b = im.b[:40<<10] }, "block 32", ErrTruncated},
	} {
		t.Run(tt.name, func(t *testing.T) {
			im := journalImage(tt.compat, tt.incompat)
			tt.edit(im)
			before := bytes.Clone(im.b)
			r, err := Recover(bytes.NewReader(im.b), int64(len(im.b)))
			if tt.is != nil {
				if !errors.Is(err, tt.is) || !strings.Contains(err.Error(), tt.want) || !strings.HasPrefix(err.Error(), "journal: ") {
					t.Errorf("got %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(io.NewSectionReader(r, 0, 1<<40))
			if err != nil || len(got) != len(im.b) {
				t.Fatalf("%d bytes, %v", len(got), err)
			}
			if !bytes.Equal(im.b, before) {
				t.Error("the image was changed")
			}
			have := ""
			for n := 20; n < 32; n++ {
				have += string(got[n<<10 : n<<10+1])
			}
			if have != tt.want {
				t.Errorf("got %q, want %q", have, tt.want)
			}
			v, err := Open(r, int64(len(got)))
			if err != nil || v.NeedsRecovery() {
				t.Errorf("recovered is %+v, %v", v, err)
			}
			if again, err := Recover(r, int64(len(got))); err != nil || again != r {
				t.Errorf("recovered again is %v, %v", again, err)
			}
		})
	}
}

// TestRecoveredEnds is of what Linux next uses of the journal, and of a filesystem's superblock
// that is itself in it.
func TestRecoveredEnds(t *testing.T) {
	im := journalImage(0, journalIncompatCsumV3)
	sb := bytes.Clone(im.sb())
	copy(sb[0x78:], "newer")
	put32(sb, 0x64, roCompatMetadataCsum)
	im.log(1, summed(3, describes(7, 1, 20), sb, blockOf('a'), commits(7, 1))...)
	r, err := Recover(bytes.NewReader(im.b), int64(len(im.b)))
	if err != nil {
		t.Fatal(err)
	}
	v, err := Open(r, int64(len(im.b)))
	if err != nil || v.Label() != "newer" || v.NeedsRecovery() {
		t.Fatalf("%+v, %v", v, err)
	}
	b := make([]byte, 1024)
	if _, err := r.ReadAt(b, 1024); err != nil || le.Uint32(b[0x3FC:]) != crc(math.MaxUint32, b[:0x3FC]) {
		t.Errorf("the superblock has checksum %x, %v", b[0x3FC:], err)
	}
	if _, err := r.ReadAt(b, 32<<10); err != nil {
		t.Fatal(err)
	}
	if got := b[0x18:0x20]; !bytes.Equal(got, []byte{0, 0, 0, 9, 0, 0, 0, 0}) { // 8 may be there in part
		t.Errorf("the journal is from %x", got)
	}
	sum := bytes.Clone(b[0xFC:0x100])
	clear(b[0xFC:0x100])
	if !bytes.Equal(sum, be32(crc(math.MaxUint32, b))) {
		t.Errorf("the journal has checksum %x", sum)
	}
	// Every range of a few blocks, by its ends.
	all, err := io.ReadAll(io.NewSectionReader(r, 0, int64(len(im.b))))
	if err != nil {
		t.Fatal(err)
	}
	for from := 18 << 10; from < 23<<10; from += 341 {
		for to := from; to < 23<<10; to += 127 {
			b := make([]byte, to-from)
			if n, err := r.ReadAt(b, int64(from)); n != len(b) || err != nil || !bytes.Equal(b, all[from:to]) {
				t.Fatalf("%d to %d: %d, %v", from, to, n, err)
			}
		}
	}
	for _, off := range []int64{-1, 64 << 10, 64<<10 - 3} {
		n, err := r.ReadAt(make([]byte, 4), off)
		if want := max(0, min(64<<10-off, 4)) * map[bool]int64{true: 1}[off >= 0]; err == nil || int64(n) != want {
			t.Errorf("at %d: %d, %v", off, n, err)
		}
	}
}

// TestFastCommits are refused only if they are of the next transaction. Linux puts them at the end
// of a journal of at least 1024 blocks more.
func TestFastCommits(t *testing.T) {
	for _, tt := range []struct {
		name     string
		size, fc int
		at       int
		tid      uint32
		is       error
	}{
		{"next", 1100, 76, 1025, 8, ErrUnsupported},
		{"default count", 1280, 0, 1025, 8, ErrUnsupported},
		{"replayed", 1100, 76, 1025, 7, nil},
		{"elsewhere", 1100, 76, 1026, 8, nil},
		{"no room for them", 1099, 76, 1024, 8, nil},
	} {
		im := newImage(1024, 1400, 256, defaultIncompat|incompatRecover)
		from := journalImage(0, journalIncompatFastCommit)
		copy(im.b, from.b)
		put32(im.sb(), 0x04, 1400)
		im.setInode(journalInode, modeRegular|0o600, tt.size<<10, flagExtents, extents(0, leaf(0, tt.size, 32)))
		im.log(1, describes(7, 20), blockOf('a'), commits(7, 1))
		be := binary.BigEndian
		be.PutUint32(im.block(32)[0x10:], uint32(tt.size))
		be.PutUint32(im.block(32)[0x54:], uint32(tt.fc))
		copy(im.block(32+tt.at), []byte{9, 0, 8, 0, 0, 0, 0, 0, byte(tt.tid)})
		if _, err := Recover(bytes.NewReader(im.b), int64(len(im.b))); !errors.Is(err, tt.is) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}
}

func FuzzRecover(f *testing.F) {
	blocks := [][]byte{describes(7, 20, 7), blockOf('a'), blockOf('b'), commits(7, 100), revokes(8, 20), describes(8, 21, 1), blockOf('c'), blockOf('d'), commits(8, 200)}
	for _, incompat := range []uint32{1, 1 | 2, 1 | journalIncompatCsumV2, 1 | journalIncompatCsumV3, 1 | journalIncompatFastCommit} {
		for compat := range uint32(2) {
			if incompat > 3 && compat > 0 {
				continue
			}
			im := journalImage(compat, incompat)
			switch incompat {
			case 1 | journalIncompatCsumV2:
				im.log(1, summed(2, blocks...)...)
			case 1 | journalIncompatCsumV3:
				im.log(1, summed(3, blocks...)...)
			default:
				im.log(1, blocks...)
			}
			f.Add(im.b)
		}
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		if len(b) > 1<<20 {
			return
		}
		r, err := Recover(bytes.NewReader(b), int64(len(b)))
		if err != nil {
			return
		}
		got, err := io.ReadAll(io.NewSectionReader(r, 0, 1<<40))
		if err != nil || len(got) != len(b) {
			t.Fatalf("%d bytes of %d, %v", len(got), len(b), err)
		}
		if fs, err := Open(r, int64(len(b))); err == nil {
			if fs.NeedsRecovery() {
				t.Fatal("still needs recovery")
			}
			fs.Walk(func(e *File) error {
				if _, err := e.Extents(); err == nil {
					checkExtents(t, got, e)
				}
				return nil
			})
		}
	})
}
