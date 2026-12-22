package ext4

import (
	"encoding/binary"

	"github.com/dsoprea/go-logging"
)

const (
	inodeBaseSize = 128

	xattrIbodyMagic      = uint32(0xEA020000)
	xattrIbodyHeaderSize = 4
	xattrEntrySize       = 16
	xattrIndexSystem     = 7
	xattrInlineDataName  = "data"

	// An inline directory starts with its parent's inode number.
	inlineDirectoryParentSize = 4

	directoryEntryHeaderSize = 8
	directoryEntryMinSize    = 12
)

// InlineData returns the content, `Size()` bytes, of an inode that has
// `InodeFlagInlineData`. It is an error to call it for any other. A directory's
// content is not laid out as in blocks: read it with a `DirectoryBrowser`.
func (inode *Inode) InlineData() (data []byte, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	value, err := inode.inlineXattrValue()
	log.PanicIf(err)

	data = append(append([]byte{}, inode.data.IBlock[:]...), value...)

	if inode.Size() > uint64(len(data)) {
		log.Panicf("inode size (%d) is more than its inline data (%d)", inode.Size(), len(data))
	}

	return data[:inode.Size()], nil
}

// inlineXattrValue returns the content past IBlock, the value of the in-inode
// xattr "system.data", or nil if the inode doesn't have that xattr. The checks
// are those of the kernel's check_xattrs.
func (inode *Inode) inlineXattrValue() (value []byte, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	if !inode.Flag(InodeFlagInlineData) {
		log.Panicf("inode does not have inline data")
	} else if !inode.bgd.Superblock().HasIncompatibleFeature(SbFeatureIncompatInlineData) {
		log.Panicf("inode has inline data but the filesystem doesn't have the feature")
	}

	// IExtraIsize is itself past the base inode.
	if len(inode.raw) <= inodeBaseSize || inode.data.IExtraIsize == 0 {
		return nil, nil
	}

	start := inodeBaseSize + int(inode.data.IExtraIsize)
	if start > len(inode.raw) || start%4 != 0 {
		log.Panicf("extra inode size not valid: (%d)", inode.data.IExtraIsize)
	}

	area := inode.raw[start:]
	if len(area) < xattrIbodyHeaderSize+4 {
		return nil, nil
	}

	magic := binary.LittleEndian.Uint32(area)
	if magic == 0 {
		return nil, nil
	} else if magic != xattrIbodyMagic {
		log.Panicf("in-inode xattr magic-bytes not correct: (%08x)", magic)
	}

	// Value offsets count from the first entry.
	area = area[xattrIbodyHeaderSize:]

	var found []byte
	offset := 0
	for {
		if offset+4 > len(area) {
			log.Panicf("in-inode xattr entries are not terminated")
		} else if binary.LittleEndian.Uint32(area[offset:]) == 0 {
			break
		} else if offset+xattrEntrySize > len(area) {
			log.Panicf("in-inode xattr entry out of bounds")
		}

		entry := area[offset:]
		nameEnd := xattrEntrySize + int(entry[0])
		if nameEnd > len(entry) {
			log.Panicf("in-inode xattr name out of bounds")
		}

		if entry[1] == xattrIndexSystem && string(entry[xattrEntrySize:nameEnd]) == xattrInlineDataName {
			if found != nil {
				log.Panicf("inode has more than one inline-data xattr")
			}
			found = entry
		}

		offset += (nameEnd + 3) &^ 3
	}

	if found == nil {
		return nil, nil
	}

	valueOffset := uint64(binary.LittleEndian.Uint16(found[2:]))
	valueInode := binary.LittleEndian.Uint32(found[4:])
	valueSize := uint64(binary.LittleEndian.Uint32(found[8:]))

	if valueInode != 0 {
		log.Panicf("inline data stored outside the inode, in inode (%d), is not supported", valueInode)
	} else if valueSize == 0 {
		return nil, nil
	} else if valueOffset < uint64(offset+4) || valueOffset+valueSize > uint64(len(area)) {
		log.Panicf("inline-data xattr value out of bounds: offset (%d) size (%d)", valueOffset, valueSize)
	}

	return area[valueOffset : valueOffset+valueSize], nil
}

// inlineDirectoryEntries returns every record of an inline directory. "." and
// ".." have none on disk; they are added here, as the kernel does, so that
// callers see the same as for a directory in blocks. On an error, the entries
// before the malformed one are returned with it.
func (inode *Inode) inlineDirectoryEntries() (entries []*DirectoryEntry, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	_, err = inode.InlineData()
	log.PanicIf(err)

	// The kernel reads both runs whole, whatever the inode's size.
	value, err := inode.inlineXattrValue()
	log.PanicIf(err)

	iblock := inode.data.IBlock[:]

	entries = []*DirectoryEntry{
		inlineDotEntry(".", uint32(inode.number)),
		inlineDotEntry("..", binary.LittleEndian.Uint32(iblock)),
	}

	for _, run := range [][]byte{iblock[inlineDirectoryParentSize:], value} {
		for len(run) > 0 {
			if len(run) < directoryEntryMinSize {
				log.Panicf("inline directory-entry out of bounds")
			}

			raw := &Ext4DirEntry2{
				Inode:    binary.LittleEndian.Uint32(run),
				RecLen:   binary.LittleEndian.Uint16(run[4:]),
				NameLen:  run[6],
				FileType: run[7],
			}

			recLen := int(raw.RecLen)
			nameEnd := directoryEntryHeaderSize + int(raw.NameLen)
			if recLen < directoryEntryMinSize || recLen%4 != 0 || recLen < nameEnd || recLen > len(run) {
				log.Panicf("inline directory-entry record size not valid: (%d) with (%d) bytes left", recLen, len(run))
			}

			raw.Name = append([]byte{}, run[directoryEntryHeaderSize:nameEnd]...)

			entries = append(entries, &DirectoryEntry{data: raw})
			run = run[recLen:]
		}
	}

	return entries, nil
}

func inlineDotEntry(name string, inodeNumber uint32) *DirectoryEntry {
	return &DirectoryEntry{
		data: &Ext4DirEntry2{
			Inode:    inodeNumber,
			RecLen:   directoryEntryMinSize,
			NameLen:  uint8(len(name)),
			FileType: FileTypeDirectory,
			Name:     []byte(name),
		},
	}
}
