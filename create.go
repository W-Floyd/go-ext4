package ext4

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	iofs "io/fs"
	"math"
	"math/bits"
	"path"
	"slices"
	"time"
)

// ErrNoSpace is of a filesystem too small for the files it is to hold.
var ErrNoSpace = errors.New("ext4: the files do not fit")

// Options are how Create lays out a filesystem. Only UUID must be set.
type Options struct {
	UUID [16]byte
	// Label is of at most 16 bytes.
	Label string
	// BlockSize is 1024, 2048 or 4096, which it is if 0.
	BlockSize int64
	// Inodes is the least number of them, and so of files there can come to be: if 0, one for
	// each 16 KiB, and never fewer than are used.
	Inodes int64
	// Journal is its size in bytes, of 1024 blocks or more. If 0 it is as mke2fs has it, by the
	// filesystem's size: none below 2048 blocks. If NoJournal there is none.
	Journal int64
	// Time is when the filesystem was made, and that of files that have none.
	Time time.Time
	// Zeroed says that w holds only zeros, as a new file does. The journal is then not written
	// but for its start, and nor, once it is mounted, does Linux clear in the background what is
	// unused of the inode tables.
	Zeroed bool
	// Sparse makes holes of the blocks of a file that are only zeros, for which files are read twice.
	// Those of [FS.Files] have the holes they had in any case, and no more.
	Sparse bool
	// Attributes, if set, may change what is kept of the file or directory at path, "." for the
	// root.
	Attributes func(path string, a *Attributes) error
}

// NoJournal is for Options.Journal.
const NoJournal = -1

// Attributes are what an inode holds of a file besides its contents.
type Attributes struct {
	// Mode is as files has it. Its type cannot be changed.
	Mode iofs.FileMode
	// UID and GID, like all below, are empty unless files is of [FS.Files].
	UID, GID uint32
	Modified time.Time
	// Major and Minor are of a device.
	Major, Minor uint32
	// Xattrs are extended attributes, as [File.Xattrs] has them: of user, trusted and security, and
	// ACLs. Those of a file must fit a block, less what fits its inode. Mode is not changed to agree
	// with an ACL.
	Xattrs map[string][]byte
	// HardLink is the path of another file, not a directory, that this is to be the same as. The
	// rest is then ignored, and so are this one's contents.
	HardLink string
}

const (
	newInodeSize   = 256
	newExtraSize   = 32 // of it, past the first 128
	bytesPerInode  = 16384
	journalInode   = 8
	firstInode     = 11
	leastJournal   = 1024 // blocks
	mostJournal    = 10240000
	lostFoundName  = "lost+found"
	lostFoundSize  = 16384
	maxLinks       = 65000
	maxName        = 255
	maxGroupInode  = 65528 // what a descriptor counts, and whole blocks
	leastSpare     = 50    // blocks, in the last group, as mke2fs has it
	zeroChunk      = 1 << 20
	checksumTail   = 12 // of a directory's block
	extentSize     = 12
	rootExtents    = 4
	maxFileSectors = math.MaxUint32

	compatHasJournal = 0x4
	compatExtAttr    = 0x8
	compatDirIndex   = 0x20

	roCompatLargeFile    = 0x2
	roCompatDirNlink     = 0x20
	roCompatExtraIsize   = 0x40
	roCompatMetadataCsum = 0x400

	groupInodeUninit = 0x1
	groupInodeZeroed = 0x4
)

var le = binary.LittleEndian

// Create makes w, from its start, an ext4 filesystem that holds what files does; nil is an empty
// one. It is of size bytes, or a little less if a last block group would have room for no more than
// its own tables. What w held before is not read, and may be left where nothing is. The same
// arguments make the same bytes.
//
// Modes, symbolic links and times are kept, a file having the same for all its times. Owners,
// extended attributes, devices' numbers and that files are linked are kept of what [FS.Files] gives,
// and are otherwise for [Options.Attributes] to say. "lost+found" is made if files has none, and Attributes is not asked about
// it. That all fits is checked before w is written to; an error after that leaves it unusable.
func Create(w io.WriterAt, size int64, files iofs.FS, o Options) error {
	b := &builder{w: w, files: files, o: o, bs: o.BlockSize}
	if b.bs == 0 {
		b.bs = 4096
	}
	switch {
	case b.bs != 1024 && b.bs != 2048 && b.bs != 4096:
		return fmt.Errorf("ext4: blocks of %d bytes", b.bs)
	case o.UUID == [16]byte{}:
		return errors.New("ext4: no UUID")
	case len(o.Label) > 16:
		return fmt.Errorf("ext4: %q is longer than a label can be", o.Label)
	case size <= 0 || size/b.bs > math.MaxUint32:
		return fmt.Errorf("ext4: a filesystem of %d bytes, in blocks of %d", size, b.bs)
	case o.Inodes < 0 || o.Inodes > math.MaxUint32:
		return fmt.Errorf("ext4: %d inodes", o.Inodes)
	}
	b.seed = crc(math.MaxUint32, o.UUID[:])
	if err := b.read(); err != nil {
		return fmt.Errorf("ext4: %w", err)
	}
	if err := b.plan(size / b.bs); err != nil {
		return err
	}
	if err := b.addJournal(); err != nil {
		return err
	}
	for _, n := range b.inodes {
		if err := b.place(n); err != nil {
			return err
		}
	}

	// Last first, so that a file is made as long as was asked.
	if err := b.zeros(size-b.bs, b.bs); err != nil {
		return err
	}
	if err := b.groupTables(); err != nil {
		return err
	}
	for _, n := range b.inodes {
		if err := b.contents(n); err != nil {
			return fmt.Errorf("ext4: %s: %w", n.path, err)
		}
	}
	return nil
}

type inode struct {
	path   string
	number uint32
	mode   uint16
	a      Attributes
	links  int
	size   int64
	data   []byte // of a directory or long symlink
	parent *inode
	names  []name
	sparse bool  // data is followed by what is zeros already
	parts  []run // of a file with holes, what is not one, in its own blocks
	from   *File // whose holes parts leaves out

	iblock [iblockSize]byte
	flags  uint32
	runs   []run
	tree   []node
	blocks int64 // all it has

	inXattrs, outXattrs []byte // in the inode, and in a block
	xattrBlock          int64
}

type name struct {
	name string
	of   *inode
}

// run is count blocks from first.
type run struct {
	first, count int64
	logical      int64 // where in the file it is, once placed
}

// node is a block of an extent tree.
type node struct {
	at int64
	b  []byte
}

type builder struct {
	w     io.WriterAt
	files iofs.FS
	o     Options
	seed  uint32

	bs, blocks, first        int64 // the first block of group 0
	perGroup, inodesPerGroup int64
	descBlocks, tableBlocks  int64
	groups                   []group
	current                  int // the group next to have a block used
	inodes                   []*inode
	journal                  *inode
}

type group struct {
	start, blocks int64
	super         bool
	used          int64 // blocks, all at its start
	dirs          int64
}

// read gathers the tree, and gives inodes their numbers in the order of its names.
func (b *builder) read() error {
	root := &inode{path: ".", mode: modeDir | 0o755, a: Attributes{Modified: b.o.Time}}
	root.parent = root
	b.inodes = []*inode{root}
	all := map[string]*inode{".": root}
	type link struct {
		in         *inode
		name, path string
		to         string
	}
	var links []link
	type origin struct {
		fs    *FS
		inode uint32
	}
	first := map[origin]string{} // of the hard links to it, the path
	visit := func(p string, d iofs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		n := &inode{path: p, a: Attributes{Mode: info.Mode(), Modified: info.ModTime()}}
		if p == "." {
			n = root
			n.a = Attributes{Mode: info.Mode(), Modified: info.ModTime()}
		}
		if n.a.Modified.IsZero() {
			n.a.Modified = b.o.Time
		}
		// Set if it is a hard link, or the first of some.
		var linked *File
		if f, ok := info.Sys().(*File); ok {
			n.a.UID, n.a.GID, n.a.Major, n.a.Minor = f.UID, f.GID, f.Major, f.Minor
			if !f.IsDir && f.Links > 1 {
				linked = f
				n.a.HardLink = first[origin{f.fs, f.Inode}]
			}
			if n.a.HardLink == "" {
				if n.a.Xattrs, err = f.Xattrs(); err != nil {
					return fmt.Errorf("%s: %w", p, err)
				}
			}
		}
		if b.o.Attributes != nil {
			if err := b.o.Attributes(p, &n.a); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
			if n.a.Mode.Type() != info.Mode().Type() {
				return fmt.Errorf("%s: its type cannot be changed", p)
			}
		}
		if n.mode, err = rawMode(n.a.Mode); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if p == "." || n.a.HardLink == "" {
			if err := b.setXattrs(n); err != nil {
				return fmt.Errorf("%s: %w", p, err)
			}
		}
		if p == "." {
			if !d.IsDir() {
				return errors.New("the root is not a directory")
			}
			return nil
		}
		if len(p) > maxPath || len(d.Name()) > maxName {
			return fmt.Errorf("%.100q is too long", p)
		}
		in := all[path.Dir(p)]
		if n.a.HardLink != "" {
			if d.IsDir() {
				return fmt.Errorf("%s: a directory cannot be a hard link", p)
			}
			links = append(links, link{in, d.Name(), p, n.a.HardLink})
			return nil
		}
		if linked != nil {
			if of := (origin{linked.fs, linked.Inode}); first[of] == "" {
				first[of] = p
			}
		}
		in.names = append(in.names, name{d.Name(), n})
		n.parent = in
		all[p] = n
		b.inodes = append(b.inodes, n)
		return b.describe(n, info)
	}
	if b.files != nil {
		if err := iofs.WalkDir(b.files, ".", visit); err != nil {
			return err
		}
	}
	for _, l := range links {
		to := all[l.to]
		if to == nil || to.mode&modeFormat == modeDir {
			return fmt.Errorf("%s is to be a hard link to %s, which is not a file here", l.path, l.to)
		}
		l.in.names = append(l.in.names, name{l.name, to})
		if to.links++; to.links >= maxLinks {
			return fmt.Errorf("%s has too many hard links", l.to)
		}
	}

	found := all[lostFoundName]
	if found == nil {
		if slices.ContainsFunc(root.names, func(n name) bool { return n.name == lostFoundName }) {
			return errors.New(lostFoundName + " is not a directory")
		}
		found = &inode{path: lostFoundName, mode: modeDir | 0o700, a: Attributes{Modified: b.o.Time}, parent: root}
		root.names = append(root.names, name{lostFoundName, found})
		b.inodes = append(b.inodes, found)
	} else if found.mode&modeFormat != modeDir {
		return errors.New(lostFoundName + " is not a directory")
	}
	next := uint32(firstInode + 1)
	for _, n := range b.inodes {
		switch n {
		case root:
			n.number = rootInode
		case found:
			n.number = firstInode
		default:
			n.number = next
			next++
		}
	}
	for _, n := range b.inodes {
		n.links++
		if n.mode&modeFormat == modeDir {
			n.links++
			if n != root {
				n.parent.links++
			}
			least := int64(0)
			if n == found {
				least = lostFoundSize
			}
			b.directory(n, least)
		}
	}
	return nil
}

// describe sets what depends on a file's type.
func (b *builder) describe(n *inode, info iofs.FileInfo) error {
	switch n.mode & modeFormat {
	case modeRegular:
		if n.size = info.Size(); n.size < 0 || n.size/512 > maxFileSectors {
			return fmt.Errorf("%s: %d bytes are more than a file can have", n.path, n.size)
		}
		var err error
		if f, ok := info.Sys().(*File); ok {
			n.from = f
			n.parts, err = b.dataOf(f)
		} else if b.o.Sparse {
			n.parts, err = b.nonzero(n)
		}
		if err != nil {
			return fmt.Errorf("%s: %w", n.path, err)
		}
	case modeSymlink:
		to, err := iofs.ReadLink(b.files, n.path)
		if err != nil {
			return err
		}
		if n.size = int64(len(to)); n.size == 0 || n.size >= b.bs {
			return fmt.Errorf("%s: a link to a path of %d bytes", n.path, n.size)
		}
		if n.size < iblockSize {
			copy(n.iblock[:], to)
		} else {
			n.data = []byte(to)
		}
	case modeCharDev, modeBlockDev:
		major, minor := n.a.Major, n.a.Minor
		switch {
		case major >= 1<<12 || minor >= 1<<20:
			return fmt.Errorf("%s: a device of numbers %d, %d", n.path, major, minor)
		case major < 256 && minor < 256:
			le.PutUint32(n.iblock[:], major<<8|minor)
		default:
			le.PutUint32(n.iblock[4:], minor&0xFF|major<<8|minor&^0xFF<<12)
		}
	}
	return nil
}

// dataOf is the blocks that what is no hole of f is in, which may be smaller there.
func (b *builder) dataOf(f *File) ([]run, error) {
	extents, err := f.Extents()
	if err != nil {
		return nil, err
	}
	parts := []run{}
	at := int64(0)
	for _, e := range extents {
		if e.Off >= 0 {
			parts = addPart(parts, at/b.bs, (at+e.Len+b.bs-1)/b.bs)
		}
		at += e.Len
	}
	return parts, nil
}

// nonzero is the blocks of n that are not all zeros.
func (b *builder) nonzero(n *inode) ([]run, error) {
	f, err := b.files.Open(n.path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	parts := []run{}
	buf, zero := make([]byte, min(zeroChunk, (n.size+b.bs-1)/b.bs*b.bs)), make([]byte, b.bs)
	for at := int64(0); at < n.size; {
		part := buf[:min(int64(len(buf)), n.size-at)]
		if k, err := io.ReadFull(f, part); err == io.EOF || err == io.ErrUnexpectedEOF {
			return nil, fmt.Errorf("it has %d bytes, not %d", at+int64(k), n.size)
		} else if err != nil {
			return nil, err
		}
		for block := range slices.Chunk(part, int(b.bs)) {
			if !bytes.Equal(block, zero[:len(block)]) {
				parts = addPart(parts, at/b.bs, at/b.bs+1)
			}
			at += int64(len(block))
		}
	}
	return parts, nil
}

// addPart adds the blocks up to end, of which the first may be there already.
func addPart(parts []run, first, end int64) []run {
	if len(parts) > 0 {
		if last := &parts[len(parts)-1]; first <= last.first+last.count {
			last.count = end - last.first
			return parts
		}
	}
	return append(parts, run{first: first, count: end - first})
}

func rawMode(m iofs.FileMode) (uint16, error) {
	r := uint16(m.Perm())
	for _, b := range []struct {
		is  iofs.FileMode
		bit uint16
	}{{iofs.ModeSetuid, 0o4000}, {iofs.ModeSetgid, 0o2000}, {iofs.ModeSticky, 0o1000}} {
		if m&b.is != 0 {
			r |= b.bit
		}
	}
	switch m.Type() {
	case 0:
		return r | modeRegular, nil
	case iofs.ModeDir:
		return r | modeDir, nil
	case iofs.ModeSymlink:
		return r | modeSymlink, nil
	case iofs.ModeDevice | iofs.ModeCharDevice:
		return r | modeCharDev, nil
	case iofs.ModeDevice:
		return r | modeBlockDev, nil
	case iofs.ModeNamedPipe:
		return r | modeFIFO, nil
	case iofs.ModeSocket:
		return r | modeSocket, nil
	}
	return 0, fmt.Errorf("a file of mode %v", m)
}

// directory makes what n holds, of least bytes or more. An entry is in one block, and the last of
// each block reaches to its checksum.
func (b *builder) directory(n *inode, least int64) {
	end := int(b.bs) - checksumTail
	block := make([]byte, b.bs)
	at, last := 0, 0
	flush := func() {
		le.PutUint16(block[last+4:], uint16(end-last))
		tail := block[end:]
		le.PutUint16(tail[4:], checksumTail)
		tail[7] = 0xDE
		le.PutUint32(tail[8:], crc(b.inodeSeed(n), block[:end]))
		n.data = append(n.data, block...)
		clear(block)
		at, last = 0, 0
	}
	for _, e := range append([]name{{".", n}, {"..", n.parent}}, n.names...) {
		need := (dirEntryHeaderSize + len(e.name) + 3) &^ 3
		if at+need > end {
			flush()
		}
		last = at
		le.PutUint32(block[at:], e.of.number)
		le.PutUint16(block[at+4:], uint16(need))
		block[at+6] = byte(len(e.name))
		block[at+7] = byte(slices.Index(entryFormats[:], e.of.mode&modeFormat))
		copy(block[at+dirEntryHeaderSize:], e.name)
		at += need
	}
	flush()
	for int64(len(n.data)) < least {
		flush()
	}
	n.size = int64(len(n.data))
}

// plan divides the blocks into groups, each beginning with its own tables.
func (b *builder) plan(blocks int64) error {
	if b.bs == 1024 {
		b.first = 1 // block 0 is left to boot code
	}
	b.perGroup = 8 * b.bs
	used := int64(len(b.inodes)) + firstInode - 2
	inodes := max(used, b.o.Inodes)
	if b.o.Inodes == 0 {
		inodes = max(used, blocks*b.bs/bytesPerInode)
	}
	sparse := FS{features: Features{ROCompat: roCompatSparseSuper}}
	for {
		groups := (blocks - b.first + b.perGroup - 1) / b.perGroup
		if groups < 1 {
			return fmt.Errorf("%w: %d blocks are too few", ErrNoSpace, blocks)
		}
		b.descBlocks = (groups*32 + b.bs - 1) / b.bs
		in := max(b.bs/newInodeSize, 8)
		b.inodesPerGroup = ((inodes+groups-1)/groups + in - 1) / in * in
		if b.inodesPerGroup > min(8*b.bs, maxGroupInode) || groups*b.inodesPerGroup > math.MaxUint32 {
			return fmt.Errorf("%w: %d inodes are too many for %d blocks", ErrNoSpace, inodes, blocks)
		}
		b.tableBlocks = b.inodesPerGroup * newInodeSize / b.bs
		b.blocks = blocks
		b.groups = make([]group, groups)
		for i := range b.groups {
			g := &b.groups[i]
			g.start = b.first + int64(i)*b.perGroup
			g.blocks = min(b.perGroup, blocks-g.start)
			g.super = sparse.groupHasSuperblock(uint64(i))
			if g.used = 2 + b.tableBlocks; g.super {
				g.used += 1 + b.descBlocks
			}
		}
		last := b.groups[groups-1]
		if last.used+leastSpare <= last.blocks {
			break
		}
		if groups > 1 {
			blocks = last.start
			continue
		}
		if last.used >= last.blocks {
			return fmt.Errorf("%w: %d blocks are too few", ErrNoSpace, blocks)
		}
		break
	}
	// Any but the last is larger only if descriptors are very many.
	for _, g := range b.groups {
		if g.used > g.blocks {
			return fmt.Errorf("%w: a block group's tables are larger than it", ErrNoSpace)
		}
	}
	for _, n := range b.inodes {
		if n.mode&modeFormat == modeDir {
			b.groups[(int64(n.number)-1)/b.inodesPerGroup].dirs++
		}
	}
	return nil
}

// addJournal makes an empty one, first of what has blocks. Linux adds checksums to it once it is
// used.
func (b *builder) addJournal() error {
	size := b.o.Journal / b.bs
	switch {
	case b.o.Journal == NoJournal:
		return nil
	case b.o.Journal == 0:
		for _, d := range []struct{ blocks, size int64 }{
			{2048, 1024}, {32 << 10, 4 << 10}, {256 << 10, 8 << 10}, {512 << 10, 16 << 10},
			{4 << 20, 32 << 10}, {8 << 20, 64 << 10}, {16 << 20, 128 << 10}, {32 << 20, 256 << 10},
		} {
			if b.blocks >= d.blocks {
				size = d.size
			}
		}
		if size == 0 {
			return nil
		}
	case b.o.Journal%b.bs != 0 || size < leastJournal || size > mostJournal:
		return fmt.Errorf("ext4: a journal of %d bytes, in blocks of %d", b.o.Journal, b.bs)
	}
	j := make([]byte, b.bs)
	be := binary.BigEndian
	be.PutUint32(j, 0xC03B3998)
	be.PutUint32(j[0x04:], 4) // a superblock, version 2
	be.PutUint32(j[0x0C:], uint32(b.bs))
	be.PutUint32(j[0x10:], uint32(size))
	be.PutUint32(j[0x14:], 1) // the first block of the log, and of the transactions
	be.PutUint32(j[0x18:], 1)
	copy(j[0x30:], b.o.UUID[:])
	be.PutUint32(j[0x40:], 1) // the filesystems that use it
	b.journal = &inode{path: "the journal", number: journalInode, mode: modeRegular | 0o600, links: 1,
		a: Attributes{Modified: b.o.Time}, size: size * b.bs, data: j, sparse: b.o.Zeroed}
	b.inodes = slices.Insert(b.inodes, 0, b.journal)
	return nil
}

// take uses the next n blocks.
func (b *builder) take(n int64) ([]run, error) {
	var out []run
	for n > 0 {
		if b.current == len(b.groups) {
			return nil, ErrNoSpace
		}
		g := &b.groups[b.current]
		k := min(n, g.blocks-g.used)
		if k == 0 {
			b.current++
			continue
		}
		out = append(out, run{first: g.start + g.used, count: k})
		g.used += k
		n -= k
	}
	return out, nil
}

// place gives n its blocks, and the extents that say where they are.
func (b *builder) place(n *inode) error {
	if n.outXattrs != nil {
		at, err := b.take(1)
		if err != nil {
			return fmt.Errorf("%w: %s needs a block more than there are", err, n.path)
		}
		n.xattrBlock = at[0].first
		n.blocks++
		le.PutUint32(n.outXattrs[0x10:], crc(crc(b.seed, le.AppendUint64(nil, uint64(n.xattrBlock))), n.outXattrs))
	}
	format := n.mode & modeFormat
	if format != modeRegular && n.data == nil {
		return nil
	}
	n.flags = flagExtents
	parts := n.parts
	if parts == nil {
		parts = []run{{count: (n.size + b.bs - 1) / b.bs}}
	}
	for _, p := range parts {
		runs, err := b.take(p.count)
		if err != nil {
			return fmt.Errorf("%w: %s needs %d blocks more than there are", err, n.path, p.count)
		}
		at := p.first
		for _, r := range runs {
			r.logical = at
			at += r.count
			n.runs = append(n.runs, r)
		}
		n.blocks += p.count
	}
	// No run is as long as an extent can be: a group has no more blocks, and its own tables.
	entries := make([]byte, 0, len(n.runs)*extentSize)
	for _, r := range n.runs {
		entries = le.AppendUint32(entries, uint32(r.logical))
		entries = le.AppendUint16(entries, uint16(r.count))
		entries = le.AppendUint16(entries, 0)
		entries = le.AppendUint32(entries, uint32(r.first))
	}
	header := func(to []byte, entries []byte, most, depth int) {
		le.PutUint16(to, 0xF30A)
		le.PutUint16(to[2:], uint16(len(entries)/extentSize))
		le.PutUint16(to[4:], uint16(most))
		le.PutUint16(to[6:], uint16(depth))
		copy(to[extentSize:], entries)
	}
	depth := 0
	for most := int(b.bs-extentSize) / extentSize; len(entries) > rootExtents*extentSize; depth++ {
		var up []byte
		for part := range slices.Chunk(entries, most*extentSize) {
			at, err := b.take(1)
			if err != nil {
				return fmt.Errorf("%w: %s needs a block more than there are", err, n.path)
			}
			block := make([]byte, b.bs)
			header(block, part, most, depth)
			tail := extentSize * (1 + most)
			le.PutUint32(block[tail:], crc(b.inodeSeed(n), block[:tail]))
			n.tree = append(n.tree, node{at[0].first, block})
			n.blocks++
			up = append(up, part[:4]...)
			up = le.AppendUint32(up, uint32(at[0].first))
			up = le.AppendUint32(up, 0)
		}
		entries = up
	}
	header(n.iblock[:], entries, rootExtents, depth)
	if n.blocks*(b.bs/512) > maxFileSectors {
		return fmt.Errorf("ext4: %s: %d bytes are more than a file can have", n.path, n.size)
	}
	return nil
}

// groupTables writes the superblocks, and each group's descriptors, bitmaps and inodes.
func (b *builder) groupTables() error {
	bySlot := map[int64]*inode{}
	most := int64(firstInode)
	for _, n := range b.inodes {
		bySlot[int64(n.number)] = n
		most = max(most, int64(n.number))
	}
	var free int64
	desc := make([]byte, b.descBlocks*b.bs)
	for i := range b.groups {
		g := &b.groups[i]
		at := g.start
		if g.super {
			at += 1 + b.descBlocks
		}
		before := int64(i) * b.inodesPerGroup
		used := min(max(most-before, 0), b.inodesPerGroup)
		free += g.blocks - g.used

		blocks := bitmap(b.bs, g.used, g.blocks)
		inodes := bitmap(b.bs, used, b.inodesPerGroup)
		if err := b.put(blocks, at*b.bs); err != nil {
			return err
		}
		if err := b.put(inodes, (at+1)*b.bs); err != nil {
			return err
		}
		table := make([]byte, (used*newInodeSize+b.bs-1)/b.bs*b.bs)
		for j := range used {
			if n := bySlot[before+j+1]; n != nil {
				b.inode(table[j*newInodeSize:][:newInodeSize], n)
			}
		}
		if err := b.put(table, (at+2)*b.bs); err != nil {
			return err
		}

		d := desc[32*i:][:32]
		le.PutUint32(d, uint32(at))
		le.PutUint32(d[4:], uint32(at+1))
		le.PutUint32(d[8:], uint32(at+2))
		le.PutUint16(d[0x0C:], uint16(g.blocks-g.used))
		le.PutUint16(d[0x0E:], uint16(b.inodesPerGroup-used))
		le.PutUint16(d[0x10:], uint16(g.dirs))
		var flags uint16
		if used == 0 {
			flags |= groupInodeUninit
		}
		if b.o.Zeroed {
			flags |= groupInodeZeroed
		}
		le.PutUint16(d[0x12:], flags)
		le.PutUint16(d[0x18:], uint16(crc(b.seed, blocks)))
		le.PutUint16(d[0x1A:], uint16(crc(b.seed, inodes[:b.inodesPerGroup/8])))
		le.PutUint16(d[0x1C:], uint16(b.inodesPerGroup-used))
		le.PutUint16(d[0x1E:], uint16(crc(crc(b.seed, le.AppendUint32(nil, uint32(i))), d)))
	}

	sb := make([]byte, superblockSize)
	log := uint32(bits.TrailingZeros64(uint64(b.bs)) - 10)
	total := int64(len(b.groups)) * b.inodesPerGroup
	now := clampTime(b.o.Time)
	if b.o.Time.IsZero() {
		now = time.Unix(0, 0)
	}
	le.PutUint32(sb[0x00:], uint32(total))
	le.PutUint32(sb[0x04:], uint32(b.blocks))
	le.PutUint32(sb[0x0C:], uint32(free))
	le.PutUint32(sb[0x10:], uint32(total-most))
	le.PutUint32(sb[0x14:], uint32(b.first))
	le.PutUint32(sb[0x18:], log)
	le.PutUint32(sb[0x1C:], log)
	le.PutUint32(sb[0x20:], uint32(b.perGroup))
	le.PutUint32(sb[0x24:], uint32(b.perGroup))
	le.PutUint32(sb[0x28:], uint32(b.inodesPerGroup))
	le.PutUint16(sb[0x36:], math.MaxUint16) // no count of mounts to be checked after
	le.PutUint16(sb[0x38:], magic)
	le.PutUint16(sb[0x3A:], 1) // clean
	le.PutUint16(sb[0x3C:], 1) // go on after errors
	le.PutUint32(sb[0x4C:], 1)
	le.PutUint32(sb[0x54:], firstInode)
	le.PutUint16(sb[0x58:], newInodeSize)
	le.PutUint32(sb[0x5C:], compatExtAttr|compatDirIndex)
	le.PutUint32(sb[0x60:], incompatFiletype|incompatExtents)
	le.PutUint32(sb[0x64:], roCompatSparseSuper|roCompatLargeFile|roCompatDirNlink|roCompatExtraIsize|roCompatMetadataCsum)
	copy(sb[0x68:], b.o.UUID[:])
	copy(sb[0x78:], b.o.Label)
	copy(sb[0xEC:], b.o.UUID[:]) // the seed of names' hashes
	sb[0xFC] = 1                 // half MD4
	if j := b.journal; j != nil {
		le.PutUint32(sb[0x5C:], compatHasJournal|compatExtAttr|compatDirIndex)
		le.PutUint32(sb[0xE0:], journalInode)
		sb[0xFD] = 1 // what follows is a copy of where it is, should its inode be lost
		copy(sb[0x10C:], j.iblock[:])
		le.PutUint32(sb[0x148:], uint32(j.size>>32))
		le.PutUint32(sb[0x14C:], uint32(j.size))
	}
	le.PutUint16(sb[0x15C:], newExtraSize)
	le.PutUint16(sb[0x15E:], newExtraSize)
	le.PutUint32(sb[0x160:], 1) // the hash takes characters as signed
	sb[0x175] = 1               // CRC-32C
	for _, t := range []struct{ low, high int }{{0x30, 0x274}, {0x40, 0x277}, {0x108, 0x276}} {
		le.PutUint32(sb[t.low:], uint32(now.Unix()))
		sb[t.high] = byte(now.Unix() >> 32)
	}
	for i, g := range b.groups {
		if !g.super {
			continue
		}
		le.PutUint16(sb[0x5A:], uint16(i))
		le.PutUint32(sb[0x3FC:], crc(math.MaxUint32, sb[:0x3FC]))
		at, block := g.start*b.bs, sb
		if i == 0 {
			at, block = 0, append(make([]byte, superblockOffset), sb...)
		}
		if err := b.padded(block, at, (g.start+1)*b.bs-at); err != nil {
			return err
		}
		if err := b.put(desc, (g.start+1)*b.bs); err != nil {
			return err
		}
	}
	return nil
}

// bitmap is of a block, the first used of n set, and all past n.
func bitmap(size, used, n int64) []byte {
	m := make([]byte, size)
	set := func(from, to int64) {
		for ; from < to && from%8 != 0; from++ {
			m[from/8] |= 1 << (from % 8)
		}
		for ; from+8 <= to; from += 8 {
			m[from/8] = 0xFF
		}
		for ; from < to; from++ {
			m[from/8] |= 1 << (from % 8)
		}
	}
	set(0, used)
	set(n, 8*size)
	return m
}

func (b *builder) inode(to []byte, n *inode) {
	le.PutUint16(to[0x00:], n.mode)
	le.PutUint16(to[0x02:], uint16(n.a.UID))
	le.PutUint32(to[0x04:], uint32(n.size))
	le.PutUint16(to[0x18:], uint16(n.a.GID))
	links := n.links
	if links >= maxLinks && n.mode&modeFormat == modeDir {
		links = 1 // more than are counted
	}
	le.PutUint16(to[0x1A:], uint16(links))
	le.PutUint32(to[0x1C:], uint32(n.blocks*(b.bs/512)))
	le.PutUint32(to[0x20:], n.flags)
	copy(to[iblockOffset:], n.iblock[:])
	le.PutUint32(to[0x68:], uint32(n.xattrBlock))
	le.PutUint32(to[0x6C:], uint32(n.size>>32))
	le.PutUint16(to[0x78:], uint16(n.a.UID>>16))
	le.PutUint16(to[0x7A:], uint16(n.a.GID>>16))
	le.PutUint16(to[0x80:], newExtraSize)
	copy(to[oldInodeSize+newExtraSize:], n.inXattrs)
	t := time.Unix(0, 0)
	if !n.a.Modified.IsZero() {
		t = clampTime(n.a.Modified)
	}
	s := t.Unix()
	for _, at := range []struct{ low, high int }{{0x08, 0x8C}, {0x0C, 0x84}, {0x10, 0x88}, {0x90, 0x94}} {
		le.PutUint32(to[at.low:], uint32(s))
		le.PutUint32(to[at.high:], uint32((s-int64(int32(s)))>>32)&3|uint32(t.Nanosecond())<<2)
	}
	sum := crc(b.inodeSeed(n), to)
	le.PutUint16(to[0x7C:], uint16(sum))
	le.PutUint16(to[0x82:], uint16(sum>>16))
}

// clampTime brings t within what an inode can hold.
func clampTime(t time.Time) time.Time {
	const least, most = math.MinInt32, 3<<32 + math.MaxInt32
	switch s := t.Unix(); {
	case s < least:
		return time.Unix(least, 0)
	case s > most:
		return time.Unix(most, 0)
	}
	return t
}

// contents writes what n's blocks hold, its extent tree's and its xattrs'.
func (b *builder) contents(n *inode) error {
	if n.outXattrs != nil {
		if err := b.put(n.outXattrs, n.xattrBlock*b.bs); err != nil {
			return err
		}
	}
	for _, t := range n.tree {
		if err := b.put(t.b, t.at*b.bs); err != nil {
			return err
		}
	}
	if n.data != nil {
		rest := n.data
		for _, r := range n.runs {
			k := min(int64(len(rest)), r.count*b.bs)
			if n.sparse {
				return b.put(rest, r.first*b.bs)
			}
			if err := b.padded(rest[:k], r.first*b.bs, r.count*b.bs); err != nil {
				return err
			}
			rest = rest[k:]
		}
		return nil
	}
	if n.mode&modeFormat != modeRegular {
		return nil
	}
	f, err := b.files.Open(n.path)
	if err != nil {
		return err
	}
	defer f.Close()
	at := int64(0)
	for _, r := range n.runs {
		if err := n.skip(f, at, r.logical*b.bs); err != nil {
			return err
		}
		at = r.logical * b.bs
		want := min(n.size-at, r.count*b.bs)
		k, err := io.Copy(io.NewOffsetWriter(b.w, r.first*b.bs), io.LimitReader(f, want))
		if err != nil {
			return err
		}
		if at += k; k < want {
			return fmt.Errorf("it has %d bytes, not %d", at, n.size)
		}
		if err := b.zeros(r.first*b.bs+want, r.count*b.bs-want); err != nil {
			return err
		}
	}
	if err := n.skip(f, at, n.size); err != nil {
		return err
	}
	if k, err := io.ReadFull(f, make([]byte, 1)); k > 0 {
		return fmt.Errorf("it has more than %d bytes", n.size)
	} else if err != io.EOF {
		return err
	}
	return nil
}

// skip goes from at in f, which is n's content, past a hole that ends at to. What is there is read,
// lest it be no hole, unless f is what the holes are of.
func (n *inode) skip(f iofs.File, at, to int64) error {
	if o, ok := f.(openFile); ok && n.from != nil && o.info.f.fs == n.from.fs && o.info.f.Inode == n.from.Inode {
		_, err := o.Seek(to, io.SeekStart)
		return err
	}
	if at == to {
		return nil
	}
	buf := make([]byte, min(to-at, zeroChunk))
	zero := make([]byte, len(buf))
	for at < to {
		part := buf[:min(int64(len(buf)), to-at)]
		k, err := io.ReadFull(f, part)
		switch at += int64(k); {
		case err == io.EOF || err == io.ErrUnexpectedEOF:
			return fmt.Errorf("it has %d bytes, not %d", at, n.size)
		case err != nil:
			return err
		case !bytes.Equal(part, zero[:len(part)]):
			return errors.New("it has something where it had a hole")
		}
	}
	return nil
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// crc is CRC-32C from a state, and gives one, without the inversions.
func crc(state uint32, b []byte) uint32 { return ^crc32.Update(^state, castagnoli, b) }

// inodeSeed is where the checksums of what belongs to an inode begin. Its generation is 0.
func (b *builder) inodeSeed(n *inode) uint32 {
	return crc(b.seed, le.AppendUint32(le.AppendUint32(nil, n.number), 0))
}

// padded writes p and then zeros, size bytes in all.
func (b *builder) padded(p []byte, at, size int64) error {
	if err := b.put(p, at); err != nil {
		return err
	}
	return b.zeros(at+int64(len(p)), size-int64(len(p)))
}

func (b *builder) zeros(at, n int64) error {
	z := make([]byte, min(n, zeroChunk))
	for n > 0 {
		k := min(n, int64(len(z)))
		if err := b.put(z[:k], at); err != nil {
			return err
		}
		at, n = at+k, n-k
	}
	return nil
}

func (b *builder) put(p []byte, at int64) error {
	if _, err := b.w.WriteAt(p, at); err != nil {
		return fmt.Errorf("ext4: %w", err)
	}
	return nil
}
