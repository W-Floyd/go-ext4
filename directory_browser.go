package ext4

import (
	"bytes"
	"io"

	"encoding/binary"

	"github.com/dsoprea/go-logging"
)

// DirectoryBrowser provides high-level directory navigation.
type DirectoryBrowser struct {
	inodeReader *InodeReader

	dataSize uint64
	dataRead uint64

	// Set only for an inline directory, which is parsed up front; inlineErr is
	// returned once the entries before it have been.
	inline        bool
	inlineEntries []*DirectoryEntry
	inlineErr     error
}

func NewDirectoryBrowser(rs io.ReadSeeker, inode *Inode) *DirectoryBrowser {
	if inode.Flag(InodeFlagInlineData) {
		entries, err := inode.inlineDirectoryEntries()
		if err == nil {
			err = io.EOF
		}

		return &DirectoryBrowser{
			inline:        true,
			inlineEntries: entries,
			inlineErr:     err,
		}
	}

	en := NewExtentNavigatorWithReadSeeker(rs, inode)
	ir := NewInodeReader(en)

	return &DirectoryBrowser{
		inodeReader: ir,
		dataSize:    inode.Size(),
	}
}

// Next parses the next directory entry from the underlying inode data reader.
// Returns `io.EOF` when done. This will also return the "." and ".." entries.
func (db *DirectoryBrowser) Next() (de *DirectoryEntry, err error) {
	// Inode 0 marks an unused record: a deleted entry, the metadata_csum tail,
	// or an htree index block, whose fake entry spans the block. Skipping them
	// reads a hash-tree directory linearly.
	for {
		de, err = db.next()
		if err != nil || de.data.Inode != 0 {
			return de, err
		}
	}
}

func (db *DirectoryBrowser) next() (de *DirectoryEntry, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	if db.inline {
		if len(db.inlineEntries) == 0 {
			return nil, db.inlineErr
		}

		de, db.inlineEntries = db.inlineEntries[0], db.inlineEntries[1:]
		return de, nil
	}

	if db.dataRead >= db.dataSize {
		return nil, io.EOF
	}

	raw := new(Ext4DirEntry2)

	err = binary.Read(db.inodeReader, binary.LittleEndian, &raw.Inode)
	log.PanicIf(err)

	err = binary.Read(db.inodeReader, binary.LittleEndian, &raw.RecLen)
	log.PanicIf(err)

	// Read the remaining data, which is variable-length.

	offset := 0
	needBytes := int(raw.RecLen) - 6
	record := make([]byte, needBytes)

	for offset < needBytes {
		n, err := db.inodeReader.Read(record[offset:])
		log.PanicIf(err)

		offset += n
	}

	b := bytes.NewBuffer(record)

	err = binary.Read(b, binary.LittleEndian, &raw.NameLen)
	log.PanicIf(err)

	err = binary.Read(b, binary.LittleEndian, &raw.FileType)
	log.PanicIf(err)

	raw.Name = record[2 : 2+int(raw.NameLen)]

	// Done. Wrap up.

	db.dataRead += uint64(raw.RecLen)

	if db.dataRead > db.dataSize {
		log.Panicf("inode size is not aligned to the directory-entry record size (we ran over): (%d) > (%d)", db.dataRead, db.dataSize)
	}

	de = &DirectoryEntry{
		data: raw,
	}

	return de, nil
}
