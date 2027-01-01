package ext4

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// contents is a line for every file, of all that a copy keeps.
func contents(t *testing.T, v *FS) []string {
	t.Helper()
	var out []string
	paths := map[uint32]string{}
	files := []*File{}
	root, err := v.Lookup("")
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, root)
	if err := v.Walk(func(f *File) error { files = append(files, f); return nil }); err != nil {
		t.Fatal(err)
	}
	for _, f := range files { // those linked are known by the least of their paths
		if p, ok := paths[f.Inode]; !ok || f.Path < p {
			paths[f.Inode] = f.Path
		}
	}
	for _, f := range files {
		x, err := f.Xattrs()
		if err != nil {
			t.Fatal(err)
		}
		s := fmt.Sprintf("%q %q %o %d:%d %d %d:%d %v %q", f.Path, paths[f.Inode], f.Mode, f.UID, f.GID, f.Links, f.Major, f.Minor, f.Modified, x)
		if format := f.Mode & modeFormat; format == modeRegular || format == modeSymlink {
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			h := sha256.New()
			if _, err := io.Copy(h, r); err != nil {
				t.Fatal(err)
			}
			s += fmt.Sprintf(" %d %x", f.Size, h.Sum(nil))
		}
		out = append(out, s)
	}
	slices.Sort(out)
	return out
}

func TestCopy(t *testing.T) {
	made := func() []byte {
		d := make(dirty, 64<<20)
		if err := Create(d, 64<<20, sampleTree(), sampleOptions()); err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, tt := range []struct {
		name  string
		image []byte
		size  int64
		has   string // in a line, lest nothing be compared
	}{
		{"made here", made(), 64 << 20, `"linked" "dir/linked" 100644 0:0 3`},
		{"block maps", asset(t, "blockmap.ext4"), 128 << 20, `"double.bin"`},
		{"inline data", asset(t, "inline.ext4"), 1 << 20, `map["user.note":"before"] 150 `},
		{"found elsewhere", asset(t, "hierarchy_32.ext4"), 4 << 20, `"directory1/subdirectory2/fortune8"`},
		{"names that are not UTF-8", func() []byte {
			im := newImage(1024, 16, 256, defaultIncompat)
			copy(im.block(im.root), im.dir(subdir(rootInode, "."), subdir(rootInode, ".."), dirent(fileInode, "\xFF")))
			im.file(5, flagExtents, extents(0, leaf(0, 1, 12)))
			im.fill(12, 'x')
			put16(im.inode(fileInode), 0x1A, 1)
			put16(im.inode(rootInode), 0x1A, 3) // lost+found is added
			return im.b
		}(), 1 << 20, `"\xff" "\xff" 100644 0:0 1 `},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v, err := Open(bytes.NewReader(tt.image), int64(len(tt.image)))
			if err != nil {
				t.Fatal(err)
			}
			want := contents(t, v)
			for range 2 { // and then a copy of the copy
				files, err := v.Files()
				if err != nil {
					t.Fatal(err)
				}
				d := make5A(tt.size)
				if err := Create(d, tt.size, files, Options{UUID: uuid}); err != nil {
					t.Fatal(err)
				}
				if v, err = Open(bytes.NewReader(d), tt.size); err != nil {
					t.Fatal(err)
				}
				got := contents(t, v)
				if !strings.Contains(strings.Join(want, "\n"), `"lost+found"`) {
					got = slices.DeleteFunc(got, func(l string) bool { return strings.HasPrefix(l, `"lost+found"`) })
				}
				if !strings.Contains(strings.Join(got, "\n"), tt.has) {
					t.Errorf("nothing has %s", tt.has)
				}
				for _, l := range got {
					if !slices.Contains(want, l) {
						t.Errorf("has %.300s", l)
					}
				}
				for _, l := range want {
					if !slices.Contains(got, l) {
						t.Errorf("has no %.300s", l)
					}
				}
			}
		})
	}
}

// without leaves one path out.
type without struct {
	fs.ReadLinkFS
	path string
}

func (w without) ReadDir(p string) ([]fs.DirEntry, error) {
	l, err := fs.ReadDir(w.ReadLinkFS, p)
	return slices.DeleteFunc(l, func(e fs.DirEntry) bool { return strings.TrimPrefix(p+"/"+e.Name(), "./") == w.path }), err
}

// TestCopyChanged is of files linked as "dir/linked", "large.bin" and "linked", the first of which the
// others are to be the same as.
func TestCopyChanged(t *testing.T) {
	d := make(dirty, 64<<20)
	if err := Create(d, 64<<20, sampleTree(), sampleOptions()); err != nil {
		t.Fatal(err)
	}
	v, err := Open(bytes.NewReader(d), 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	all, err := v.Files()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name       string
		files      fs.FS
		attributes func(string, *Attributes) error
		links      map[string]uint16
		uid        uint32 // of large.bin
	}{
		{"as it was", all, nil, map[string]uint16{"dir/linked": 3, "large.bin": 3, "linked": 3}, 0},
		{"the first left out", without{all.(fs.ReadLinkFS), "dir/linked"}, nil, map[string]uint16{"large.bin": 2, "linked": 2}, 0},
		{"one no longer linked", all, func(p string, a *Attributes) error {
			if p == "large.bin" {
				if a.HardLink != "dir/linked" {
					return fmt.Errorf("it is a link to %q", a.HardLink)
				}
				a.HardLink, a.UID = "", 5
			}
			return nil
		}, map[string]uint16{"dir/linked": 2, "large.bin": 1, "linked": 2}, 5},
		{"the first linked to another", all, func(p string, a *Attributes) error {
			if p == "dir/linked" {
				a.HardLink = "exact"
			}
			return nil
		}, map[string]uint16{"dir/linked": 2, "exact": 2, "large.bin": 2, "linked": 2}, 0},
	} {
		to := make(dirty, 128<<20)
		if err := Create(to, 128<<20, tt.files, Options{UUID: uuid, Attributes: tt.attributes}); err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		c, err := Open(bytes.NewReader(to), 128<<20)
		if err != nil {
			t.Fatal(err)
		}
		for p, links := range tt.links {
			if f, err := c.Lookup(p); err != nil || f.Links != links {
				t.Errorf("%s: %s is %+v, %v", tt.name, p, f, err)
			}
		}
		if f, err := c.Lookup("large.bin"); err != nil || f.UID != tt.uid || f.Size != 20<<20+1 {
			t.Errorf("%s: large.bin is %+v, %v", tt.name, f, err)
		}
	}
}

func TestFiles(t *testing.T) {
	files := func(im *image) (fs.FS, error) {
		v, err := im.open()
		if err != nil {
			t.Fatal(err)
		}
		return v.Files()
	}
	for _, name := range []string{"hierarchy_32.ext4", "inline.ext4", "blockmap.ext4"} {
		v, err := openAsset(t, name).Files()
		if err != nil {
			t.Fatal(err)
		}
		if err := fstest.TestFS(v, map[string]string{"hierarchy_32.ext4": "directory1/subdirectory1/fortune3", "inline.ext4": "links/l150", "blockmap.ext4": "many/entry-199-with-a-long-name"}[name]); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	im := newImage(1024, 16, 256, defaultIncompat)
	im.setInode(13, modeCharDev|0o600, 5, 0, pointers(0x103))
	copy(im.block(im.root), im.dir(dirent(fileInode, "b"), dirent(13, "a")))
	v, err := files(im)
	if err != nil {
		t.Fatal(err)
	}
	if b, err := fs.ReadFile(v, "a"); err != nil || len(b) != 0 {
		t.Errorf("a device holds %q, %v", b, err)
	}
	for p, want := range map[string]error{"c": fs.ErrNotExist, "a/b": fs.ErrNotExist, "/a": fs.ErrInvalid, "../a": fs.ErrInvalid, "": fs.ErrInvalid, "\xFF": fs.ErrNotExist} {
		if _, err := v.Open(p); !errors.Is(err, want) {
			t.Errorf("%q: %v", p, err)
		}
	}

	copy(im.block(im.root), im.dir(dirent(fileInode, "b"), dirent(13, "a"), dirent(13, "b")))
	if _, err := files(im); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), `inode 2 has two entries "b"`) {
		t.Errorf("two of one name: %v", err)
	}
	im.setInode(13, modeDir|0o755, 1024, flagExtents, extents(0, leaf(0, 1, im.root)))
	copy(im.block(im.root), im.dir(subdir(13, "d"), dirent(fileInode, "b"), dirent(fileInode, "b")))
	put32(im.inode(13), iblockOffset+20, 12)
	copy(im.block(12), im.dir(dirent(fileInode, "x")))
	if _, err := files(im); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), `inode 2 has two entries "b"`) {
		t.Errorf("two of one name beside a directory: %v", err)
	}
	copy(im.block(im.root), im.dir(subdir(13, "b"), subdir(13, "a")))
	if _, err := files(im); !errors.Is(err, ErrCorrupt) || !strings.Contains(err.Error(), "listed more than once") {
		t.Errorf("a directory in itself: %v", err)
	}
}
