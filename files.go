package ext4

import (
	"errors"
	"io"
	iofs "io/fs"
	"path"
	"slices"
	"strings"
	"time"
)

// Files is all that is in the filesystem, as an [io/fs.FS]. Given it, [Create] keeps
// owners, devices, hard links and extended attributes too.
//
// Every directory is read before it returns, and any error of Walk's, or two
// entries of one name in a directory, is its error. Opening a symlink gives the
// link itself, whose content is its target: none are followed. Names need not be
// valid UTF-8. What Sys gives of a file is its [*File].
func (fs *FS) Files() (iofs.FS, error) {
	root, err := fs.Lookup("")
	if err != nil {
		return nil, err
	}
	t := &tree{treeEntry{file: *root}}
	in, at := &t.root, ""
	err = fs.Walk(func(f *File) error {
		if dir := strings.TrimSuffix(strings.TrimSuffix(f.Path, f.Name), "/"); dir != at {
			// Walk is done with a directory before it comes to what is in those below.
			if err := in.sort(); err != nil {
				return err
			}
			in, at = t.find(dir), dir
		}
		n := &treeEntry{file: *f}
		n.file.Path = "" // all of them could be far larger than the image
		in.entries = append(in.entries, n)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return t, in.sort()
}

type tree struct{ root treeEntry }

type treeEntry struct {
	file    File
	entries []*treeEntry // by name
}

func (n *treeEntry) sort() error {
	slices.SortFunc(n.entries, func(a, b *treeEntry) int { return strings.Compare(a.file.Name, b.file.Name) })
	for i := 1; i < len(n.entries); i++ {
		if name := n.entries[i].file.Name; name == n.entries[i-1].file.Name {
			return corrupt("directory inode %d has two entries %q", n.file.Inode, name)
		}
	}
	return nil
}

// find is nil if there is no such file.
func (t *tree) find(p string) *treeEntry {
	n := &t.root
	if p == "" || p == "." {
		return n
	}
	for name := range strings.SplitSeq(p, "/") {
		i, ok := slices.BinarySearchFunc(n.entries, name, func(n *treeEntry, name string) int { return strings.Compare(n.file.Name, name) })
		if !ok {
			return nil
		}
		n = n.entries[i]
	}
	return n
}

func (t *tree) get(op, p string) (*treeEntry, fileInfo, error) {
	err := iofs.ErrInvalid
	if iofs.ValidPath(strings.ToValidUTF8(p, "?")) {
		if n := t.find(p); n != nil {
			return n, n.info(p), nil
		}
		err = iofs.ErrNotExist
	}
	return nil, fileInfo{}, &iofs.PathError{Op: op, Path: p, Err: err}
}

func (n *treeEntry) info(p string) fileInfo {
	f := n.file
	if p != "." {
		f.Path = p
	}
	return fileInfo{&f}
}

func (t *tree) Open(p string) (iofs.File, error) {
	n, info, err := t.get("open", p)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return &openDir{info, n.list(p)}, nil
	}
	r := io.NewSectionReader(strings.NewReader(""), 0, 0)
	if format := info.f.Mode & modeFormat; format == modeRegular || format == modeSymlink {
		if r, err = info.f.Open(); err != nil {
			return nil, &iofs.PathError{Op: "open", Path: p, Err: err}
		}
	}
	return openFile{r, info}, nil
}

func (t *tree) Lstat(p string) (iofs.FileInfo, error) {
	_, info, err := t.get("lstat", p)
	if err != nil {
		return nil, err
	}
	return info, nil
}

func (t *tree) ReadLink(p string) (string, error) {
	_, info, err := t.get("readlink", p)
	if err != nil {
		return "", err
	}
	to, err := info.f.Target()
	if err != nil {
		return "", &iofs.PathError{Op: "readlink", Path: p, Err: err}
	}
	return to, nil
}

func (t *tree) ReadDir(p string) ([]iofs.DirEntry, error) {
	n, info, err := t.get("readdir", p)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, &iofs.PathError{Op: "readdir", Path: p, Err: errors.New("not a directory")}
	}
	return n.list(p), nil
}

func (n *treeEntry) list(p string) []iofs.DirEntry {
	out := make([]iofs.DirEntry, len(n.entries))
	for i, e := range n.entries {
		out[i] = dirEntry{e, p}
	}
	return out
}

type dirEntry struct {
	n  *treeEntry
	in string
}

func (e dirEntry) Name() string                 { return e.n.file.Name }
func (e dirEntry) IsDir() bool                  { return e.n.file.IsDir }
func (e dirEntry) Type() iofs.FileMode          { return e.n.file.FileMode().Type() }
func (e dirEntry) Info() (iofs.FileInfo, error) { return e.n.info(path.Join(e.in, e.Name())), nil }
func (e dirEntry) String() string               { return iofs.FormatDirEntry(e) }

type fileInfo struct{ f *File }

func (i fileInfo) Name() string {
	if i.f.Path == "" {
		return "."
	}
	return i.f.Name
}
func (i fileInfo) Size() int64         { return i.f.Size }
func (i fileInfo) Mode() iofs.FileMode { return i.f.FileMode() }
func (i fileInfo) ModTime() time.Time  { return i.f.Modified }
func (i fileInfo) IsDir() bool         { return i.f.IsDir }
func (i fileInfo) Sys() any            { return i.f }
func (i fileInfo) String() string      { return iofs.FormatFileInfo(i) }

type openFile struct {
	*io.SectionReader
	info fileInfo
}

func (f openFile) Stat() (iofs.FileInfo, error) { return f.info, nil }
func (f openFile) Close() error                 { return nil }

type openDir struct {
	info fileInfo
	left []iofs.DirEntry
}

func (d *openDir) Stat() (iofs.FileInfo, error) { return d.info, nil }
func (d *openDir) Close() error                 { return nil }

func (d *openDir) Read([]byte) (int, error) {
	return 0, &iofs.PathError{Op: "read", Path: d.info.f.Path, Err: errors.New("is a directory")}
}

func (d *openDir) ReadDir(n int) ([]iofs.DirEntry, error) {
	if n <= 0 || n > len(d.left) {
		if n > 0 && len(d.left) == 0 {
			return nil, io.EOF
		}
		n = len(d.left)
	}
	out := d.left[:n:n]
	d.left = d.left[n:]
	return out, nil
}
