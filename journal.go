package ext4

import (
	"encoding/binary"
	"fmt"
	"io"
)

const (
	journalMagic  = 0xC03B3998
	journalHeader = 12

	journalDescriptor = 1
	journalCommit     = 2
	journalSuperV1    = 3
	journalSuperV2    = 4
	journalRevoke     = 5

	journalCompatChecksum = 0x1

	journalIncompatRevoke      = 0x1
	journalIncompat64bit       = 0x2
	journalIncompatAsyncCommit = 0x4
	journalIncompatCsumV2      = 0x8
	journalIncompatCsumV3      = 0x10
	journalIncompatFastCommit  = 0x20
	journalIncompatSupported   = journalIncompatRevoke | journalIncompat64bit | journalIncompatAsyncCommit |
		journalIncompatCsumV2 | journalIncompatCsumV3 | journalIncompatFastCommit

	tagEscaped  = 0x1
	tagSameUUID = 0x2
	tagLast     = 0x8

	defaultFastCommitBlocks = 256
	fastCommitHead          = 9
)

// Recover returns the image as replaying its journal leaves it, for [Open] and whatever reads by
// the extents that gives: they are of what Recover returns, not of r, as some of it is only in the
// journal. Nothing is written. It returns r itself if [FS.NeedsRecovery] is false.
//
// As in Linux, a transaction without its commit is left out, and one that was damaged after it is
// ErrCorrupt. What Linux does once it has replayed is not done: freeing files that were deleted
// while open, and ending truncations. Fast commits that are yet to be replayed are
// ErrUnsupported, as is a journal on another device.
func Recover(r io.ReaderAt, size int64) (io.ReaderAt, error) {
	fs, err := Open(r, size)
	if err != nil {
		return nil, err
	}
	if !fs.NeedsRecovery() {
		return r, nil
	}
	v := &recovered{fs: fs, blocks: map[uint64]logged{}}
	if err := v.replay(); err != nil {
		return nil, fmt.Errorf("journal: %w", err)
	}
	return v, nil
}

// recovered is an image with some blocks replaced.
type recovered struct {
	fs     *FS
	log    *io.SectionReader
	blocks map[uint64]logged
}

// logged is a block's content: data, or if that is nil what is at a place in the log.
type logged struct {
	at   int64
	data []byte
}

func (v *recovered) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("ext4: offset %d", off)
	}
	var end error
	if left := max(0, v.fs.size-off); int64(len(p)) > left {
		p, end = p[:left], io.EOF
	}
	bs := v.fs.blockSize
	for n := 0; n < len(p); {
		at := off + int64(n)
		b, in := p[n:], at%bs
		l, ok := v.blocks[uint64(at/bs)]
		if ok {
			b = b[:min(int64(len(b)), bs-in)]
		} else {
			// As much as is the image's own.
			to := bs - in
			for ; to < int64(len(b)); to += bs {
				if _, ok := v.blocks[uint64((at+to)/bs)]; ok {
					break
				}
			}
			b = b[:min(int64(len(b)), to)]
		}
		var got int
		var err error
		switch {
		case !ok:
			got, err = v.fs.r.ReadAt(b, at)
		case l.data != nil:
			got = copy(b, l.data[in:])
		default:
			got, err = v.log.ReadAt(b, l.at+in)
		}
		n += got
		if got < len(b) {
			if err == nil {
				err = io.ErrUnexpectedEOF
			}
			return n, err
		}
	}
	return len(p), end
}

// block is a copy of one, as replaced so far.
func (v *recovered) block(n uint64) ([]byte, error) {
	off, err := v.fs.blockOffset(n, v.fs.blockSize)
	if err != nil {
		return nil, err
	}
	b := make([]byte, v.fs.blockSize)
	_, err = io.ReadFull(io.NewSectionReader(v, off, v.fs.blockSize), b)
	return b, err
}

func (v *recovered) replay() error {
	fs, be := v.fs, binary.BigEndian
	sb := make([]byte, superblockSize)
	if err := fs.readAt(sb, superblockOffset); err != nil {
		return err
	}
	number := le.Uint32(sb[0xE0:])
	switch {
	case fs.features.Compat&compatHasJournal == 0:
		return corrupt("there is none to recover from")
	case number == 0 && le.Uint32(sb[0xE4:]) != 0:
		return fmt.Errorf("%w: it is on another device", ErrUnsupported)
	}
	f, err := (&inodeReader{fs: fs}).read(number)
	if err != nil {
		return err
	}
	if f.Mode&modeFormat != modeRegular || f.Inline {
		return corrupt("inode %d has mode %#o", number, f.Mode)
	}
	extents, err := f.Extents()
	if err != nil {
		return err
	}
	for _, e := range extents {
		if e.Off < 0 {
			return corrupt("it has a hole")
		}
	}
	if v.log, err = f.Open(); err != nil {
		return err
	}

	l := journalLog{v: v}
	super, err := l.open()
	if err != nil {
		return err
	}
	if start := int64(be.Uint32(super[0x1C:])); start != 0 {
		if err := l.scan(start, be.Uint32(super[0x18:])); err != nil {
			return err
		}
		if err := l.fastCommits(); err != nil {
			return err
		}
		if err := l.apply(); err != nil {
			return err
		}
		// Empty, and numbered past whatever is still in it.
		be.PutUint32(super[0x18:], l.next+1)
		be.PutUint32(super[0x1C:], 0)
		if l.checksums {
			clear(super[0xFC:0x100])
			be.PutUint32(super[0xFC:], crc(^uint32(0), super[:1024]))
		}
		v.blocks[uint64(extents[0].Off/fs.blockSize)] = logged{data: super}
	}

	n := uint64(superblockOffset / fs.blockSize)
	b, err := v.block(n)
	if err != nil {
		return err
	}
	sb = b[superblockOffset%fs.blockSize:][:superblockSize]
	le.PutUint32(sb[0x60:], le.Uint32(sb[0x60:])&^incompatRecover)
	if le.Uint32(sb[0x64:])&roCompatMetadataCsum != 0 {
		le.PutUint32(sb[0x3FC:], crc(^uint32(0), sb[:0x3FC]))
	}
	v.blocks[n] = logged{data: b}
	return nil
}

// journalLog reads what jbd2 wrote. Blocks of the log are counted from the journal's start, and
// those from first to before last are used in a circle.
type journalLog struct {
	v           *recovered
	first, last int64
	compat      uint32
	incompat    uint32
	checksums   bool // of version 2 or 3
	seed        uint32

	next    uint32 // the transaction after the last complete one
	writes  []logWrite
	revokes map[uint64]int // the last transaction to revoke a block
}

type logWrite struct {
	block       uint64
	at          int64 // block of the log
	transaction int   // from 0, as sequence numbers wrap
	sequence    uint32
	flags       uint32
	sum         uint32
}

func (l *journalLog) read(n int64) ([]byte, error) {
	bs := l.v.fs.blockSize
	b := make([]byte, bs)
	_, err := io.ReadFull(io.NewSectionReader(l.v.log, n*bs, bs), b)
	return b, err
}

// open reads the journal's superblock, and returns its block.
func (l *journalLog) open() ([]byte, error) {
	be, bs := binary.BigEndian, l.v.fs.blockSize
	if l.v.log.Size() < bs {
		return nil, corrupt("it is of %d bytes", l.v.log.Size())
	}
	b, err := l.read(0)
	if err != nil {
		return nil, err
	}
	kind := be.Uint32(b[4:])
	if be.Uint32(b) != journalMagic || kind != journalSuperV1 && kind != journalSuperV2 {
		return nil, corrupt("it has no superblock")
	}
	if kind == journalSuperV2 { // the first has no such fields
		l.compat, l.incompat = be.Uint32(b[0x24:]), be.Uint32(b[0x28:])
	}
	if bad := l.incompat &^ journalIncompatSupported; bad != 0 {
		return nil, fmt.Errorf("%w: incompat bits %#x", ErrUnsupported, bad)
	}
	v2, v3 := l.incompat&journalIncompatCsumV2 != 0, l.incompat&journalIncompatCsumV3 != 0
	l.checksums = v2 || v3
	if v2 && v3 || l.checksums && l.compat&journalCompatChecksum != 0 {
		return nil, corrupt("it has checksums of two versions")
	}
	if l.checksums {
		if b[0x50] != 4 {
			return nil, fmt.Errorf("%w: checksum type %d", ErrUnsupported, b[0x50])
		}
		sum := be.Uint32(b[0xFC:])
		clear(b[0xFC:0x100])
		if crc(^uint32(0), b[:1024]) != sum {
			return nil, corrupt("the superblock's checksum is wrong")
		}
		be.PutUint32(b[0xFC:], sum)
		l.seed = crc(^uint32(0), b[0x30:0x40])
	}

	size, start := int64(be.Uint32(b[0x10:])), int64(be.Uint32(b[0x1C:]))
	l.first, l.last = int64(be.Uint32(b[0x14:])), size
	if l.incompat&journalIncompatFastCommit != 0 {
		n := int64(be.Uint32(b[0x54:]))
		if n == 0 {
			n = defaultFastCommitBlocks
		}
		if size-n >= leastJournal { // or they are not used
			l.last -= n
		}
	}
	if int64(be.Uint32(b[0x0C:])) != bs || size > l.v.log.Size()/bs || l.first < 1 || l.first >= l.last ||
		start != 0 && (start < l.first || start >= l.last) {
		return nil, corrupt("blocks %d to %d of %d, of %d bytes, from %d", l.first, l.last, size, be.Uint32(b[0x0C:]), start)
	}
	return b, nil
}

func (l *journalLog) wrap(n int64) int64 {
	return l.first + (n-l.first)%(l.last-l.first)
}

// scan gathers what the complete transactions have, as the kernel's do_one_pass does in its
// first two passes.
func (l *journalLog) scan(pos int64, sequence uint32) error {
	be := binary.BigEndian
	l.revokes = map[uint64]int{}
	l.next = sequence
	var (
		transaction int
		writes      []logWrite // of this transaction
		revokes     []uint64
		damaged     bool
		last        uint64 // when the one before was committed
		oldSum      = ^uint32(0)
	)
	// More blocks than the log has would be to read some of it twice.
	for left := l.last - l.first; left > 0; {
		b, err := l.read(pos)
		if err != nil {
			return err
		}
		if be.Uint32(b) != journalMagic || be.Uint32(b[8:]) != l.next {
			return nil
		}
		pos = l.wrap(pos + 1)
		left--

		switch be.Uint32(b[4:]) {
		case journalDescriptor:
			if !l.intact(b, len(b)-4) {
				damaged = true
			}
			tags := l.tags(b)
			left -= int64(len(tags))
			if l.compat&journalCompatChecksum != 0 {
				oldSum = crcBE(oldSum, b)
			}
			for _, w := range tags {
				w.at, w.transaction, w.sequence = pos, transaction, l.next
				writes = append(writes, w)
				pos = l.wrap(pos + 1)
				if l.compat&journalCompatChecksum != 0 {
					d, err := l.read(w.at)
					if err != nil {
						return err
					}
					oldSum = crcBE(oldSum, d)
				}
			}

		case journalRevoke:
			if !l.intact(b, len(b)-4) {
				damaged = true
				continue
			}
			r, err := l.revoked(b)
			if err != nil {
				return err
			}
			revokes = append(revokes, r...)

		case journalCommit:
			when := be.Uint64(b[0x30:])
			ok := !damaged && l.intact(b, 0x10)
			if l.compat&journalCompatChecksum != 0 {
				kind, size, sum := b[0x0C], b[0x0D], be.Uint32(b[0x10:])
				ok = ok && (kind == 1 && size == 4 && sum == oldSum || kind == 0 && size == 0 && sum == 0)
			}
			if !ok {
				// It may be left from before the log was last this far, with a number that
				// happens to be next, or not have been waited for.
				if when < last || !damaged && l.incompat&journalIncompatAsyncCommit != 0 {
					return nil
				}
				return corrupt("transaction %d is damaged", l.next)
			}
			l.writes = append(l.writes, writes...)
			for _, n := range revokes {
				l.revokes[n] = transaction
			}
			writes, revokes, last, oldSum = nil, nil, when, ^uint32(0)
			transaction++
			l.next++

		default:
			return nil
		}
	}
	return nil
}

// intact checks a block's own checksum, which is at a place in it.
func (l *journalLog) intact(b []byte, at int) bool {
	if !l.checksums {
		return true
	}
	s := crc(l.seed, b[:at])
	s = crc(s, make([]byte, 4))
	return crc(s, b[at+4:]) == binary.BigEndian.Uint32(b[at:])
}

// tags are the blocks that follow a descriptor.
func (l *journalLog) tags(b []byte) []logWrite {
	be := binary.BigEndian
	size := 8
	if l.incompat&journalIncompat64bit != 0 {
		size += 4
	}
	v3 := l.incompat&journalIncompatCsumV3 != 0
	switch {
	case v3:
		size = 16
	case l.checksums:
		size += 2 // unused, but there
	}
	if l.checksums {
		b = b[:len(b)-4]
	}
	var out []logWrite
	for b = b[journalHeader:]; len(b) >= size; {
		w := logWrite{block: uint64(be.Uint32(b))}
		if v3 {
			w.flags, w.sum = be.Uint32(b[4:]), be.Uint32(b[12:])
		} else {
			w.sum, w.flags = uint32(be.Uint16(b[4:])), uint32(be.Uint16(b[6:]))
		}
		if l.incompat&journalIncompat64bit != 0 {
			w.block |= uint64(be.Uint32(b[8:])) << 32
		}
		out = append(out, w)
		b = b[size:]
		if w.flags&tagSameUUID == 0 {
			b = b[min(16, len(b)):]
		}
		if w.flags&tagLast != 0 {
			break
		}
	}
	return out
}

// revoked are the blocks that a revoke block names.
func (l *journalLog) revoked(b []byte) ([]uint64, error) {
	be := binary.BigEndian
	end, size := int64(be.Uint32(b[journalHeader:])), 4
	limit := int64(len(b))
	if l.checksums {
		limit -= 4
	}
	if end < journalHeader+4 || end > limit {
		return nil, corrupt("revocations of %d bytes", end)
	}
	if l.incompat&journalIncompat64bit != 0 {
		size = 8
	}
	var out []uint64
	for b = b[journalHeader+4 : end]; len(b) >= size; b = b[size:] {
		if size == 8 {
			out = append(out, be.Uint64(b))
		} else {
			out = append(out, uint64(be.Uint32(b)))
		}
	}
	return out, nil
}

// fastCommits refuses those of the transaction that was next, which are of operations and not of
// blocks.
func (l *journalLog) fastCommits() error {
	if l.incompat&journalIncompatFastCommit == 0 || (l.last+2)*l.v.fs.blockSize > l.v.log.Size() {
		return nil
	}
	b, err := l.read(l.last + 1) // where Linux begins
	if err != nil {
		return err
	}
	if le.Uint16(b) == fastCommitHead && le.Uint32(b[8:]) == l.next {
		return fmt.Errorf("%w: fast commits", ErrUnsupported)
	}
	return nil
}

// apply has the last write of each block that was not revoked then or since.
func (l *journalLog) apply() error {
	be := binary.BigEndian
	for _, w := range l.writes {
		if t, ok := l.revokes[w.block]; ok && t >= w.transaction {
			continue
		}
		if w.block >= l.v.fs.blockCount {
			return corrupt("block %d is outside the filesystem", w.block)
		}
		e := logged{at: w.at * l.v.fs.blockSize}
		if l.checksums || w.flags&tagEscaped != 0 {
			b, err := l.read(w.at)
			if err != nil {
				return err
			}
			if l.checksums {
				sum := crc(crc(l.seed, be.AppendUint32(nil, w.sequence)), b)
				if l.incompat&journalIncompatCsumV3 == 0 {
					sum &= 0xFFFF
				}
				if sum != w.sum {
					return corrupt("block %d of transaction %d has a wrong checksum", w.block, w.sequence)
				}
			}
			if w.flags&tagEscaped != 0 { // what began as a block of the log does
				be.PutUint32(b, journalMagic)
				e.data = b
			}
		}
		l.v.blocks[w.block] = e
	}
	return nil
}

// crcBE is the kernel's crc32_be, which hash/crc32 has only with its bits reversed.
func crcBE(state uint32, b []byte) uint32 {
	for _, c := range b {
		state = state<<8 ^ crcBETable[byte(state>>24)^c]
	}
	return state
}

var crcBETable = func() (t [256]uint32) {
	for i := range t {
		c := uint32(i) << 24
		for range 8 {
			if c&(1<<31) != 0 {
				c = c<<1 ^ 0x04C11DB7
			} else {
				c <<= 1
			}
		}
		t[i] = c
	}
	return t
}()
