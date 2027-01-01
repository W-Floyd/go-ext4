package ext4

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
)

const (
	dirEntryMinSize    = 12
	dirEntryHeaderSize = 8
	// maxPath bounds what nested directories cost. Linux takes 4096 in one call.
	maxPath = 1 << 16
)

// entryFormats are the format bits of a mode by a directory entry's file type.
var entryFormats = [...]uint16{0, modeRegular, modeDir, modeCharDev, modeBlockDev, modeFIFO, modeSocket, modeSymlink}

// Walk calls fn for every entry of every directory but the root itself, "." and
// "..", and stops at fn's first error. The order is that of the directories on
// disk, breadth-first: a directory's entries come together, and what is in its
// subdirectories only once every directory listed before them is done.
//
// The filesystem is read as fn is called, not checked beforehand: if Walk returns
// an error of its own, what fn was given is incomplete. A directory listed twice
// is such an error, as it could contain itself. Files that share blocks are not,
// and nor is one whose extents are bad: that is for Extents to say.
func (fs *FS) Walk(fn func(*File) error) error {
	// A directory's path is made only once it is read: together, those waiting
	// could be far larger than the image.
	type dir struct {
		parent *dir
		file   File
	}
	inodes := inodeReader{fs: fs}
	root, err := fs.root(&inodes)
	if err != nil {
		return err
	}
	listed := map[uint32]bool{root.Inode: true}
	queue := []*dir{{file: root}}
	left := fs.size
	for len(queue) > 0 {
		d := queue[0]
		queue[0], queue = nil, queue[1:]

		var names []string
		for p := d; p.parent != nil; p = p.parent {
			names = append(names, p.file.Name)
		}
		slices.Reverse(names)
		path := strings.Join(names, "/")
		prefix := ""
		if path != "" {
			prefix = path + "/"
		}
		if len(path) > maxPath {
			return corrupt("directory %q...: path of %d bytes", path[:64], len(path))
		}
		// Directories do not share blocks, so what they hold is bounded.
		if !d.file.Inline {
			if left -= d.file.Size; left < 0 {
				return corrupt("directory %q: directories are larger than the image", path)
			}
		}

		var fnErr error
		err := d.file.entries(func(name string, inode uint32, _ uint16) error {
			f, err := inodes.read(inode)
			if err != nil {
				return fmt.Errorf("entry %q: %w", name, err)
			}
			f.Name = name
			if f.IsDir {
				if listed[inode] {
					return corrupt("entry %q: directory inode %d is listed more than once", name, inode)
				}
				listed[inode] = true
				queue = append(queue, &dir{d, f})
			}
			f.Path = prefix + name
			fnErr = fn(&f)
			return fnErr
		})
		if fnErr != nil {
			return fnErr
		}
		if err != nil {
			return fmt.Errorf("directory %q: %w", path, err)
		}
	}
	return nil
}

func (fs *FS) root(inodes *inodeReader) (File, error) {
	root, err := inodes.read(rootInode)
	if err == nil && !root.IsDir {
		err = corrupt("root has mode %#o", root.Mode)
	}
	return root, err
}

// Lookup finds one path without reading the rest of the filesystem. The path is
// as in File.Path, "" or "." being the root. Symlinks in it are not followed. If
// there is no such file, the error is fs.ErrNotExist.
func (fs *FS) Lookup(path string) (*File, error) {
	inodes := inodeReader{fs: fs}
	f, err := fs.root(&inodes)
	if err != nil {
		return nil, err
	}
	if path == "" || path == "." {
		return &f, nil
	}
	for name := range strings.SplitSeq(path, "/") {
		if f, err = f.child(&inodes, name); err != nil {
			return nil, fmt.Errorf("ext4: %q: %w", path, err)
		}
	}
	f.Path = path
	return &f, nil
}

var errFound = errors.New("found")

func (f *File) child(inodes *inodeReader, name string) (File, error) {
	if !f.IsDir {
		return File{}, fs.ErrNotExist
	}
	var inode uint32
	err := f.entries(func(n string, i uint32, _ uint16) error {
		if n != name {
			return nil
		}
		inode = i
		return errFound
	})
	switch err {
	case nil:
		return File{}, fs.ErrNotExist
	case errFound:
		c, err := inodes.read(inode)
		c.Name = name
		return c, err
	}
	return File{}, err
}

// ReadDir lists a directory, in its order on disk, without "." and "..". An entry
// whose inode is past the end of the image, or corrupt, is listed with its Err
// set. An error of the image's reader fails the whole of it.
func (f *File) ReadDir() ([]*File, error) {
	if !f.IsDir {
		return nil, fmt.Errorf("ext4: %q is not a directory", f.Path)
	}
	prefix := ""
	if f.Path != "" {
		prefix = f.Path + "/"
	}
	inodes := inodeReader{fs: f.fs}
	var out []*File
	err := f.entries(func(name string, inode uint32, format uint16) error {
		c, err := inodes.read(inode)
		if errors.Is(err, ErrTruncated) || errors.Is(err, ErrCorrupt) {
			c = File{Inode: inode, Mode: format, IsDir: format == modeDir, Err: err, fs: f.fs}
		} else if err != nil {
			return fmt.Errorf("entry %q: %w", name, err)
		}
		c.Name, c.Path = name, prefix+name
		out = append(out, &c)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("directory %q: %w", f.Path, err)
	}
	return out, nil
}

// entries calls fn for each entry but "." and "..", with the format bits of its
// mode if the directory has them, or 0.
func (f *File) entries(fn func(name string, inode uint32, format uint16) error) error {
	if f.Inline {
		value, _, err := f.inlineXattr()
		if err != nil {
			return err
		}
		if f.Size > iblockSize+int64(len(value)) {
			return corrupt("size %d is more than its inline data, %d", f.Size, iblockSize+len(value))
		}
		// i_block starts with the parent's inode number. The kernel reads both runs
		// whole, whatever the size.
		if err := f.fs.parseEntries(f.iblock[4:], fn); err != nil {
			return err
		}
		return f.fs.parseEntries(value, fn)
	}

	if f.Size > f.fs.size {
		return corrupt("directory of %d bytes is larger than the image", f.Size)
	}
	extents, err := f.Extents()
	if err != nil {
		return err
	}
	buf := make([]byte, f.fs.blockSize)
	for _, e := range extents {
		if e.Off < 0 {
			return corrupt("directory has a hole")
		}
		// Every extent is whole blocks, except perhaps for the last block of all.
		for ; e.Len > 0; e.Off, e.Len = e.Off+f.fs.blockSize, e.Len-f.fs.blockSize {
			b := buf[:min(e.Len, f.fs.blockSize)]
			if err := f.fs.readAt(b, e.Off); err != nil {
				return err
			}
			if err := f.fs.parseEntries(b, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// parseEntries reads the records that fill b. One with inode 0 is unused: a
// deleted entry, the checksum at a block's end, or an index block of a hash-tree
// directory, whose one record spans the block. Skipping them reads such a
// directory as a linear one.
func (fs *FS) parseEntries(b []byte, fn func(name string, inode uint32, format uint16) error) error {
	le := binary.LittleEndian
	for len(b) > 0 {
		if len(b) < dirEntryMinSize {
			return corrupt("directory record runs past its block")
		}
		inode, n, nameLen := le.Uint32(b), int(le.Uint16(b[4:])), int(b[6])
		if fs.blockSize == 1<<16 && (n == 0 || n == 1<<16-1) {
			n = 1 << 16 // which does not fit rec_len
		}
		if n < dirEntryMinSize || n%4 != 0 || n < dirEntryHeaderSize+nameLen || n > len(b) {
			return corrupt("directory record of %d bytes, with %d left and a name of %d", n, len(b), nameLen)
		}
		name := string(b[dirEntryHeaderSize : dirEntryHeaderSize+nameLen])
		// Without the filetype feature, this byte is the high half of name_len.
		if inode != 0 && !fs.incompat(incompatFiletype) && b[7] != 0 {
			return corrupt("directory entry name of %d bytes", nameLen|int(b[7])<<8)
		}
		var format uint16
		if kind := int(b[7]); kind < len(entryFormats) {
			format = entryFormats[kind]
		}
		b = b[n:]
		if inode == 0 || name == "." || name == ".." {
			continue
		}
		if name == "" || strings.ContainsAny(name, "/\x00") {
			return corrupt("directory entry named %q", name)
		}
		if err := fn(name, inode, format); err != nil {
			return err
		}
	}
	return nil
}
