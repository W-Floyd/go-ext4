package ext4

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

var (
	when = time.Date(2024, 2, 29, 23, 59, 59, 876543210, time.UTC)
	uuid = [16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}
)

func mapFile(n int, seed byte) *fstest.MapFile {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7+i>>8) + seed
	}
	return &fstest.MapFile{Data: b, Mode: 0o644, ModTime: when}
}

// holed is a file of zeros but for a byte at each of at.
func holed(size int, at ...int) *fstest.MapFile {
	f := &fstest.MapFile{Data: make([]byte, size), Mode: 0o644, ModTime: when}
	for _, i := range at {
		f.Data[i] = 'x'
	}
	return f
}

// sampleTree has a file of each type that fits no more than one way, sizes about a block's, and a
// directory of many blocks.
func sampleTree() fstest.MapFS {
	link := func(to string) *fstest.MapFile {
		return &fstest.MapFile{Data: []byte(to), Mode: fs.ModeSymlink | 0o777, ModTime: when}
	}
	m := fstest.MapFS{
		".":                                 {Mode: fs.ModeDir | 0o751, ModTime: when},
		"empty":                             mapFile(0, 0),
		"exact":                             mapFile(4096, 3),
		"over":                              mapFile(4097, 4),
		"large.bin":                         mapFile(20<<20+1, 5),
		"holes":                             holed(3<<20+5, 1, 8192, 1<<20, 2<<20+1),
		"Ünïcödé 😀":                         mapFile(10, 6),
		strings.Repeat("n", 255):            mapFile(1, 7),
		"a:b*c?\\d ":                        mapFile(1, 8),
		"readme":                            mapFile(1, 9),
		"README":                            mapFile(1, 10),
		"setuid":                            {Data: []byte("x"), Mode: fs.ModeSetuid | fs.ModeSetgid | 0o755, ModTime: when},
		"secret":                            {Data: []byte("x"), ModTime: when},
		"old":                               {Data: []byte("x"), Mode: 0o644, ModTime: time.Date(1901, 12, 31, 1, 2, 3, 4, time.UTC)},
		"far":                               {Data: []byte("x"), Mode: 0o644, ModTime: time.Date(2400, 1, 1, 0, 0, 0, 999999999, time.UTC)},
		"link":                              link("dir/of nothing"),
		"link of 59":                        link(strings.Repeat("x", 59)),
		"link of 60":                        link(strings.Repeat("x", 60)),
		"link of 1023":                      link(strings.Repeat("y", 1023)),
		"pipe":                              {Mode: fs.ModeNamedPipe | 0o600, ModTime: when},
		"socket":                            {Mode: fs.ModeSocket | 0o600, ModTime: when},
		"null":                              {Mode: fs.ModeDevice | fs.ModeCharDevice | 0o666, ModTime: when},
		"disk":                              {Mode: fs.ModeDevice | 0o660, ModTime: when},
		"tmp":                               {Mode: fs.ModeDir | fs.ModeSticky | 0o777, ModTime: when},
		"dir":                               {Mode: fs.ModeDir | 0o755, ModTime: when},
		"dir/of nothing":                    {Mode: fs.ModeDir | 0o700, ModTime: when},
		"dir/linked":                        mapFile(0, 0),
		"linked":                            mapFile(0, 0),
		strings.Repeat("deeper/", 30) + "f": mapFile(600, 11),
	}
	for i := range 1000 {
		m[fmt.Sprintf("dir/one of many files %d", i)] = mapFile(i%700, byte(i))
	}
	for p, f := range m { // the directories above, which would have no time
		for i := strings.LastIndexByte(p, '/'); i > 0; i = strings.LastIndexByte(p[:i], '/') {
			if m[p[:i]] == nil {
				m[p[:i]] = &fstest.MapFile{Mode: fs.ModeDir | 0o755, ModTime: f.ModTime}
			}
		}
	}
	return m
}

func xattrsOf(list ...string) map[string][]byte {
	m := map[string][]byte{}
	for i := 0; i < len(list); i += 2 {
		m[list[i]] = []byte(list[i+1])
	}
	return m
}

// sampleACL is u::rw-,u:1000:rwx,u:70000:r--,g::r--,g:5:---,m::rwx,o::---, as getxattr has it.
const sampleACL = "\x02\x00\x00\x00" +
	"\x01\x00\x06\x00\xFF\xFF\xFF\xFF" +
	"\x02\x00\x07\x00\xE8\x03\x00\x00" +
	"\x02\x00\x04\x00\x70\x11\x01\x00" +
	"\x04\x00\x04\x00\xFF\xFF\xFF\xFF" +
	"\x08\x00\x00\x00\x05\x00\x00\x00" +
	"\x10\x00\x07\x00\xFF\xFF\xFF\xFF" +
	"\x20\x00\x00\x00\xFF\xFF\xFF\xFF"

// sampleAttributes are of sampleTree what it cannot say.
func sampleAttributes(p string, a *Attributes) error {
	switch p {
	case ".":
		a.Xattrs = xattrsOf("security.selinux", "u:object_r:root:s0\x00")
	case "exact":
		a.UID, a.GID = 1000, 100
		// All in the inode, to its last byte.
		a.Xattrs = xattrsOf("security.capability", "\x01\x00\x00\x02\x00\x20\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00", "user.a", "", "user.b", "")
	case "empty":
		// Some in the inode and some not, and those not in the order of their names.
		a.Xattrs = xattrsOf("user.zz", strings.Repeat("z", 90), "user.long", strings.Repeat("l", 101), "user.é", strings.Repeat("e", 102),
			"trusted.t", strings.Repeat("t", 103), "security.selinux", "u:object_r:empty:s0\x00", "user.yy", strings.Repeat("y", 91))
	case "large.bin":
		a.Xattrs = xattrsOf("user.most", strings.Repeat("m", 960))
	case "secret":
		a.UID = 7
		a.Xattrs = xattrsOf("system.posix_acl_access", sampleACL)
	case "dir":
		a.Xattrs = xattrsOf("system.posix_acl_default", sampleACL, "system.posix_acl_access", sampleACL)
	case "link", "link of 60", "pipe":
		a.Xattrs = xattrsOf("security.selinux", strings.Repeat("s", 200))
	case "over":
		a.UID, a.GID = 70000, 1<<32-2
	case "null":
		a.Major, a.Minor = 1, 3
	case "disk":
		a.Major, a.Minor = 259, 70000
	case "linked", "dir/linked":
		a.HardLink = "large.bin"
	}
	return nil
}

func sampleOptions() Options { return Options{UUID: uuid, Time: when, Attributes: sampleAttributes} }

// dirty is a disk, none of it zero beforehand.
type dirty []byte

func (d dirty) WriteAt(b []byte, at int64) (int, error) {
	if at < 0 || at+int64(len(b)) > int64(len(d)) {
		return 0, fmt.Errorf("%d bytes at %d of %d", len(b), at, len(d))
	}
	return copy(d[at:], b), nil
}

func make5A(n int64) dirty { return bytes.Repeat([]byte{0x5A}, int(n)) }

func TestCreate(t *testing.T) {
	for _, tt := range []struct {
		name   string
		size   int64
		files  fs.FS
		change func(*Options)
		blocks int64
	}{
		{"one group", 64 << 20, sampleTree(), func(o *Options) {}, 16384},
		{"blocks of 1024", 64 << 20, sampleTree(), func(o *Options) { o.BlockSize = 1024; o.Label = "sixteen of bytes" }, 65536},
		{"blocks of 2048", 64 << 20, sampleTree(), func(o *Options) { o.BlockSize = 2048; o.Zeroed = true; o.Sparse = true }, 32768},
		{"many inodes", 64 << 20, sampleTree(), func(o *Options) { o.Inodes = 30000 }, 16384},
		{"few inodes", 64 << 20, sampleTree(), func(o *Options) { o.Inodes = 1 }, 16384},
		{"two groups", 200 << 20, sampleTree(), func(o *Options) {}, 51200},
		{"a last group too small", 128<<20 + 64<<10, sampleTree(), func(o *Options) {}, 32768},
		{"part of a block over", 64<<20 + 1000, sampleTree(), func(o *Options) {}, 16384},
		{"no journal", 64 << 20, sampleTree(), func(o *Options) { o.Journal = NoJournal }, 16384},
		{"a journal over groups", 64 << 20, sampleTree(), func(o *Options) { o.BlockSize = 1024; o.Journal = 20 << 20 }, 65536},
		{"empty", 1 << 20, nil, func(o *Options) {}, 256},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := sampleOptions()
			tt.change(&o)
			d := make5A(tt.size)
			if err := Create(d, tt.size, tt.files, o); err != nil {
				t.Fatal(err)
			}
			v, err := Open(bytes.NewReader(d), tt.size)
			if err != nil {
				t.Fatal(err)
			}
			if v.UUID() != uuid || v.Label() != o.Label || v.BlockCount() != tt.blocks || v.NeedsRecovery() {
				t.Errorf("got UUID %x, label %q, %d blocks", v.UUID(), v.Label(), v.BlockCount())
			}
			want, _ := tt.files.(fstest.MapFS)
			seen := map[string]bool{".": true, "lost+found": true}
			inodes := map[string]uint32{}
			if tt.files != nil {
				root, err := v.Lookup(".")
				if err != nil {
					t.Fatal(err)
				}
				checkAttributes(t, root, ".")
			}
			if err := v.Walk(func(f *File) error {
				checkExtents(t, d, f)
				inodes[f.Path] = f.Inode
				if f.Path == "lost+found" {
					if f.Inode != 11 || f.Size != 16384 || f.FileMode() != fs.ModeDir|0o700 || !f.Modified.Equal(when) {
						t.Errorf("lost+found is %+v", f)
					}
					return nil
				}
				w := want[f.Path]
				if f.Path == "linked" || f.Path == "dir/linked" {
					w = want["large.bin"]
				}
				if w == nil {
					return fmt.Errorf("%s was not asked for", f.Path)
				}
				seen[f.Path] = true
				links := 1
				if f.IsDir {
					links = 2
					for p, w := range want {
						if w.Mode.IsDir() && path.Dir(p) == f.Path {
							links++
						}
					}
				} else if w == want["large.bin"] {
					links = 3
				}
				if int(f.Links) != links {
					t.Errorf("%s has %d links, not %d", f.Path, f.Links, links)
				}
				is := f.Path
				if w == want["large.bin"] {
					is = "large.bin"
				}
				checkAttributes(t, f, is)
				if x, err := f.Extents(); err == nil && f.Size%v.BlockSize() != 0 && !f.Inline && len(x) > 0 && x[len(x)-1].Off >= 0 {
					end, rest := x[len(x)-1].Off+x[len(x)-1].Len, v.BlockSize()-f.Size%v.BlockSize()
					if !bytes.Equal(d[end:end+rest], make([]byte, rest)) {
						t.Errorf("%s: what was there before is after its end", f.Path)
					}
				}
				if f.FileMode() != w.Mode || f.Path != "far" && f.Path != "old" && (!f.Modified.Equal(w.ModTime) || !f.Created.Equal(w.ModTime) || !f.Accessed.Equal(w.ModTime) || !f.Changed.Equal(w.ModTime)) {
					t.Errorf("%s is %v, %v", f.Path, f.FileMode(), f.Modified)
				}
				var got []byte
				switch {
				case w.Mode.IsRegular():
					r, err := f.Open()
					if err != nil {
						return err
					}
					if got, err = io.ReadAll(r); err != nil {
						return err
					}
				case w.Mode&fs.ModeSymlink != 0:
					to, err := f.Target()
					if err != nil {
						return err
					}
					got = []byte(to)
				}
				if !bytes.Equal(got, w.Data) {
					t.Errorf("%s: %d bytes are not as they were", f.Path, len(got))
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for p := range want {
				if !seen[p] {
					t.Errorf("no %s", p)
				}
			}
			if inodes["linked"] != inodes["large.bin"] || inodes["dir/linked"] != inodes["large.bin"] {
				t.Error("files linked are not the same")
			}
			again := make(dirty, tt.size)
			if err := Create(again, tt.size, tt.files, o); err != nil {
				t.Fatal(err)
			}
			for i := range again { // what was never written
				if d[i] != again[i] && (d[i] != 0x5A || again[i] != 0) {
					t.Fatalf("made again, it differs at %d", i)
				}
			}
		})
	}
}

// checkAttributes compares f with what sampleAttributes says of p.
func checkAttributes(t *testing.T, f *File, p string) {
	t.Helper()
	var a Attributes
	if err := sampleAttributes(p, &a); err != nil {
		t.Fatal(err)
	}
	if f.UID != a.UID || f.GID != a.GID || f.Major != a.Major || f.Minor != a.Minor {
		t.Errorf("%s is of %d:%d, device %d:%d", f.Path, f.UID, f.GID, f.Major, f.Minor)
	}
	if got, err := f.Xattrs(); err != nil || !maps.EqualFunc(got, a.Xattrs, bytes.Equal) {
		t.Errorf("%s has xattrs %q, %v", f.Path, got, err)
	}
}

// liar is a file that is not as long as it says.
type liar struct {
	fstest.MapFS
	is int
}

func (l liar) Open(p string) (fs.File, error) {
	if p == "f" {
		return fstest.MapFS{"f": mapFile(l.is, 0)}.Open(p)
	}
	return l.MapFS.Open(p)
}

func TestCreateRefuses(t *testing.T) {
	one := fstest.MapFS{"f": mapFile(10, 0), "d/g": mapFile(1, 0)}
	with := func(change func(p string, a *Attributes)) Options {
		return Options{UUID: uuid, Attributes: func(p string, a *Attributes) error { change(p, a); return nil }}
	}
	links := func(from, to string) Options {
		return with(func(p string, a *Attributes) {
			if p == from {
				a.HardLink = to
			}
		})
	}
	xattrs := func(list ...string) Options {
		return with(func(p string, a *Attributes) {
			if p == "f" {
				a.Xattrs = xattrsOf(list...)
			}
		})
	}
	acl := func(entries string) Options { return xattrs("system.posix_acl_access", "\x02\x00\x00\x00"+entries) }
	const (
		owner = "\x01\x00\x06\x00\xFF\xFF\xFF\xFF"
		named = "\x02\x00\x06\x00\x05\x00\x00\x00"
		group = "\x04\x00\x06\x00\xFF\xFF\xFF\xFF"
		mask  = "\x10\x00\x06\x00\xFF\xFF\xFF\xFF"
		other = "\x20\x00\x06\x00\xFF\xFF\xFF\xFF"
	)
	device := fstest.MapFS{"f": {Mode: fs.ModeDevice}}
	plain := Options{UUID: uuid}
	for _, tt := range []struct {
		name  string
		size  int64
		files fs.FS
		o     Options
		err   string
	}{
		{"no room for a file", 1 << 20, fstest.MapFS{"f": mapFile(1<<20, 0)}, plain, "the files do not fit: f needs"},
		{"no room for inodes", 1 << 20, nil, Options{UUID: uuid, Inodes: 5000}, "the files do not fit: 256 blocks are too few"},
		{"far too many inodes", 1 << 20, nil, Options{UUID: uuid, Inodes: 1 << 20}, "the files do not fit: 1048576 inodes"},
		{"too small", 4 << 10, nil, plain, "the files do not fit"},
		{"less than a block", 100, nil, plain, "the files do not fit"},
		{"nothing", 0, nil, plain, "a filesystem of 0 bytes"},
		{"less than nothing", -4096, nil, plain, "a filesystem of -4096 bytes"},
		{"too large", 1 << 45, nil, plain, "a filesystem of 35184372088832 bytes"},
		{"no UUID", 1 << 20, nil, Options{}, "no UUID"},
		{"odd blocks", 1 << 20, nil, Options{UUID: uuid, BlockSize: 3000}, "blocks of 3000"},
		{"large blocks", 1 << 20, nil, Options{UUID: uuid, BlockSize: 8192}, "blocks of 8192"},
		{"a long label", 1 << 20, nil, Options{UUID: uuid, Label: "seventeen of them"}, "longer than a label"},
		{"inodes less than none", 1 << 20, nil, Options{UUID: uuid, Inodes: -1}, "-1 inodes"},
		{"a journal too small", 64 << 20, nil, Options{UUID: uuid, Journal: 1023 << 12}, "a journal of 4190208 bytes"},
		{"a journal too large", 1 << 40, nil, Options{UUID: uuid, Journal: 10240001 << 12}, "a journal of"},
		{"part of a block of journal", 64 << 20, nil, Options{UUID: uuid, Journal: 4<<20 + 1}, "a journal of 4194305 bytes"},
		{"a journal less than none", 64 << 20, nil, Options{UUID: uuid, Journal: -2}, "a journal of -2 bytes"},
		{"no room for a journal", 2 << 20, nil, Options{UUID: uuid, Journal: 4 << 20}, "the files do not fit: the journal needs 1024 blocks"},
		{"a name too long", 1 << 20, fstest.MapFS{strings.Repeat("é", 128): mapFile(0, 0)}, plain, "too long"},
		{"a symlink to nothing", 1 << 20, fstest.MapFS{"f": {Mode: fs.ModeSymlink}}, plain, "a path of 0 bytes"},
		{"a symlink too long", 1 << 20, fstest.MapFS{"f": {Mode: fs.ModeSymlink, Data: make([]byte, 4096)}}, plain, "a path of 4096 bytes"},
		{"another type", 1 << 20, one, with(func(p string, a *Attributes) { a.Mode |= fs.ModeDir }), "d/g: its type cannot be changed"},
		{"a type there is not", 1 << 20, fstest.MapFS{"f": {Mode: fs.ModeIrregular}}, plain, "a file of mode"},
		{"a major number too large", 1 << 20, device, with(func(p string, a *Attributes) { a.Major = 4096 }), "numbers 4096, 0"},
		{"a minor number too large", 1 << 20, device, with(func(p string, a *Attributes) { a.Minor = 1 << 20 }), "numbers 0, 1048576"},
		{"a link to nothing there", 1 << 20, one, links("f", "x"), "f is to be a hard link to x"},
		{"a link to itself", 1 << 20, one, links("f", "f"), "f is to be a hard link to f"},
		{"a link to a directory", 1 << 20, one, links("f", "d"), "f is to be a hard link to d"},
		{"a directory as a link", 1 << 20, one, links("d", "f"), "d: a directory cannot be"},
		{"an xattr of no kind", 1 << 20, one, xattrs("selinux", "x"), `f: an extended attribute cannot be named "selinux"`},
		{"an xattr of a kind alone", 1 << 20, one, xattrs("user.", "x"), `cannot be named "user."`},
		{"an xattr of a kind in capitals", 1 << 20, one, xattrs("User.a", "x"), `cannot be named "User.a"`},
		{"an xattr of inline data", 1 << 20, one, xattrs("system.data", "x"), `cannot be named "system.data"`},
		{"an xattr past an ACL's name", 1 << 20, one, xattrs("system.posix_acl_access2", sampleACL), `cannot be named "system.posix_acl_access2"`},
		{"an xattr named with a NUL", 1 << 20, one, xattrs("user.a\x00", "x"), `cannot be named "user.a\x00"`},
		{"an xattr's name too long", 1 << 20, one, xattrs("user."+strings.Repeat("n", 251), "x"), `cannot be named "user.nnn`},
		{"an xattr too long", 1 << 20, one, xattrs("user.a", strings.Repeat("x", 4041)), "are more than a block holds"},
		{"xattrs too many", 1 << 20, one, xattrs("user.a", strings.Repeat("x", 2000), "user.b", strings.Repeat("x", 2021)), "are more than a block holds"},
		{"no room for xattrs", 1 << 20, fstest.MapFS{"f": mapFile(247<<12, 0)}, xattrs("user.a", strings.Repeat("x", 100)), "the files do not fit: f needs"},
		{"an ACL of nothing", 1 << 20, one, xattrs("system.posix_acl_access", ""), "f: system.posix_acl_access: not an ACL"},
		{"an ACL as stored", 1 << 20, one, xattrs("system.posix_acl_default", "\x01\x00\x00\x00"+owner+group+other), "system.posix_acl_default: not an ACL"},
		{"an ACL cut short", 1 << 20, one, acl(owner + group + other[:4]), "not an ACL"},
		{"an ACL of no entries", 1 << 20, one, acl(""), "lacks an entry"},
		{"an ACL without others", 1 << 20, one, acl(owner + group), "lacks an entry"},
		{"an ACL without a mask", 1 << 20, one, acl(owner + named + group + other), "lacks an entry"},
		{"an ACL out of order", 1 << 20, one, acl(owner + group + named + mask + other), "out of order"},
		{"an ACL of two owners", 1 << 20, one, acl(owner + owner + group + other), "out of order"},
		{"an ACL of nobody", 1 << 20, one, acl(owner + "\x02\x00\x06\x00\xFF\xFF\xFF\xFF" + group + mask + other), "has no ID"},
		{"an ACL of other permissions", 1 << 20, one, acl("\x01\x00\x08\x00\xFF\xFF\xFF\xFF" + group + other), "permissions 010"},
		{"an ACL of another tag", 1 << 20, one, acl(owner + group + other + "\x40\x00\x06\x00\xFF\xFF\xFF\xFF"), "of tag 0x40"},
		{"lost+found a file", 1 << 20, fstest.MapFS{"lost+found": mapFile(1, 0)}, plain, "lost+found is not a directory"},
		{"attributes' error", 1 << 20, one, Options{UUID: uuid, Attributes: func(string, *Attributes) error { return io.ErrNoProgress }}, io.ErrNoProgress.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := make5A(1 << 20)
			err := Create(d, tt.size, tt.files, tt.o)
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("error %v, want %q", err, tt.err)
			}
			if errors.Is(err, ErrNoSpace) != strings.Contains(tt.err, "do not fit") {
				t.Errorf("ErrNoSpace: %v", err)
			}
			if !bytes.Equal(d, make5A(1<<20)) {
				t.Error("it was written to")
			}
		})
	}
	for is, want := range map[int]string{9: "it has 9 bytes, not 10", 11: "it has more than 10 bytes"} {
		if err := Create(make5A(1<<20), 1<<20, liar{one, is}, plain); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v, want %q", err, want)
		}
	}
}

// TestCreateTimes has the ends of what an inode can hold, and what is past them.
func TestCreateTimes(t *testing.T) {
	for _, tt := range []struct{ is, want time.Time }{
		{time.Date(1960, 1, 1, 0, 0, 0, 5, time.UTC), time.Date(1960, 1, 1, 0, 0, 0, 5, time.UTC)},
		{time.Unix(1<<31, 7), time.Unix(1<<31, 7)},
		{time.Unix(1<<32, 7), time.Unix(1<<32, 7)},
		{time.Date(2446, 5, 10, 22, 38, 55, 999999999, time.UTC), time.Date(2446, 5, 10, 22, 38, 55, 999999999, time.UTC)},
		{time.Date(2446, 5, 10, 22, 38, 56, 1, time.UTC), time.Date(2446, 5, 10, 22, 38, 55, 0, time.UTC)},
		{time.Date(1901, 12, 13, 20, 45, 51, 1, time.UTC), time.Date(1901, 12, 13, 20, 45, 52, 0, time.UTC)},
		{time.Time{}, when},
	} {
		d := make5A(1 << 20)
		if err := Create(d, 1<<20, fstest.MapFS{"f": {ModTime: tt.is}}, Options{UUID: uuid, Time: when}); err != nil {
			t.Fatal(err)
		}
		v, err := Open(bytes.NewReader(d), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if f, err := v.Lookup("f"); err != nil || !f.Modified.Equal(tt.want) {
			t.Errorf("%v is %v, %v", tt.is, f.Modified.UTC(), err)
		}
	}
}

// vast is a file of zeros, but for its last byte.
type vast struct {
	fstest.MapFS
	size int64
}

type vastFile struct {
	fs.File
	left int64
}

type vastInfo struct {
	fs.FileInfo
	size int64
}

func (i vastInfo) Size() int64                { return i.size }
func (i vastInfo) Info() (fs.FileInfo, error) { return i, nil }
func (i vastInfo) Type() fs.FileMode          { return 0 }

func (v vast) ReadDir(p string) ([]fs.DirEntry, error) {
	l, err := v.MapFS.ReadDir(p)
	if err != nil {
		return nil, err
	}
	info, err := l[0].Info()
	return []fs.DirEntry{vastInfo{info, v.size}}, err
}

func (v vast) Open(p string) (fs.File, error) {
	f, err := v.MapFS.Open(p)
	return &vastFile{f, v.size}, err
}

func (f *vastFile) Read(b []byte) (int, error) {
	if f.left == 0 {
		return 0, io.EOF
	}
	n := int(min(int64(len(b)), f.left))
	clear(b[:n])
	if f.left -= int64(n); f.left == 0 {
		b[n-1] = 1
	}
	return n, nil
}

// sparse leaves zeros out of what is written to a disk of them.
type sparse struct{ io.WriterAt }

func (s sparse) WriteAt(b []byte, at int64) (int, error) {
	for i := 0; i < len(b); i += 4096 {
		part := b[i:min(i+4096, len(b))]
		if bytes.Count(part, []byte{0}) < len(part) {
			if _, err := s.WriterAt.WriteAt(part, at+int64(i)); err != nil {
				return i, err
			}
		}
	}
	return len(b), nil
}

const vastSize = 3<<30 + 1

func vastTree() fs.FS { return vast{fstest.MapFS{"vast": mapFile(0, 0)}, vastSize} }

// TestCreateVast needs an extent tree of two levels below the inode.
func TestCreateVast(t *testing.T) {
	f, err := os.Create(filepath.Join(t.TempDir(), "disk"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	const size = 4 << 30
	if err := f.Truncate(size); err != nil {
		t.Fatal(err)
	}
	if err := Create(sparse{f}, size, vastTree(), Options{UUID: uuid, BlockSize: 1024}); err != nil {
		t.Fatal(err)
	}
	v, err := Open(f, size)
	if err != nil {
		t.Fatal(err)
	}
	got, err := v.Lookup("vast")
	if err != nil {
		t.Fatal(err)
	}
	extents, err := got.Extents()
	if err != nil {
		t.Fatal(err)
	}
	if depth := le.Uint16(got.iblock[6:]); got.Size != vastSize || depth != 2 || len(extents) < 340 {
		t.Errorf("%d bytes, %d extents, depth %d", got.Size, len(extents), depth)
	}
	raw := make([]byte, 4)
	if _, err := f.ReadAt(raw, got.off+0x1C); err != nil || le.Uint32(raw) != 2*(3<<20+1+5+1) { // five leaves and an index
		t.Errorf("%d sectors, %v", le.Uint32(raw), err)
	}
	b := make([]byte, 1)
	r, err := got.Open()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadAt(b, vastSize-1); err != nil || b[0] != 1 {
		t.Errorf("the last byte is %d, %v", b[0], err)
	}
}

// TestHoles is of which blocks of a file are written: the first of each run in the file, and how many.
func TestHoles(t *testing.T) {
	var many []int
	for i := range 1000 {
		many = append(many, i*8192)
	}
	image := func(size int64, f *fstest.MapFile, o Options) *FS {
		t.Helper()
		d := make5A(size)
		o.UUID = uuid
		if err := Create(d, size, fstest.MapFS{"f": f}, o); err != nil {
			t.Fatal(err)
		}
		v, err := Open(bytes.NewReader(d), size)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	for _, tt := range []struct {
		name      string
		file      *fstest.MapFile
		sparse    bool
		blockSize int64  // of the image it is copied from, or 0
		want      string // in bytes
		blocks    uint32 // with those of its extent tree
	}{
		{"not asked for", holed(20000, 0), false, 0, "0+20000", 5},
		{"none", holed(8192, 0, 8191), true, 0, "0+8192", 2},
		{"first", holed(12288, 4096, 8192), true, 0, "4096+8192", 2},
		{"last", holed(12288, 4095), true, 0, "0+4096", 1},
		{"between", holed(16384, 0, 12288), true, 0, "0+4096 12288+4096", 2},
		{"the last of part of a block", holed(8193, 0), true, 0, "0+4096", 1},
		{"up to part of a block", holed(8193, 8192), true, 0, "8192+1", 1},
		{"all", holed(10000), true, 0, "", 0},
		{"empty", holed(0), true, 0, "", 0},
		{"past what is read at once", holed(3<<20, 1<<20-1, 1<<20, 2<<20), true, 0, "1044480+8192 2097152+4096", 3},
		{"an extent tree", holed(1000*8192, many...), true, 0, "", 1003},
		{"copied", holed(16384, 0, 12288), true, 4096, "0+4096 12288+4096", 2},
		{"copied, of none", holed(16384), true, 4096, "", 0},
		{"copied from smaller blocks", holed(20000, 1024, 3072, 9000, 17000), true, 1024, "0+4096 8192+4096 16384+3616", 3},
		{"copied from smaller blocks to one after another", holed(12288, 3072, 4096+1024), true, 1024, "0+8192", 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			v := image(64<<20, tt.file, Options{Sparse: tt.sparse, BlockSize: tt.blockSize})
			if tt.blockSize != 0 {
				files, err := v.Files()
				if err != nil {
					t.Fatal(err)
				}
				d := make5A(64 << 20)
				if err := Create(d, 64<<20, files, Options{UUID: uuid}); err != nil {
					t.Fatal(err)
				}
				if v, err = Open(bytes.NewReader(d), 64<<20); err != nil {
					t.Fatal(err)
				}
			}
			f, err := v.Lookup("f")
			if err != nil {
				t.Fatal(err)
			}
			extents, err := f.Extents()
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			at := int64(0)
			for _, e := range extents {
				if e.Off >= 0 {
					got = append(got, fmt.Sprintf("%d+%d", at, e.Len))
				}
				at += e.Len
			}
			if tt.name == "an extent tree" {
				if len(got) != 1000 || got[999] != "8183808+4096" {
					t.Errorf("%d runs", len(got))
				}
			} else if strings.Join(got, " ") != tt.want || int(le.Uint16(f.iblock[2:])) != len(got) {
				t.Errorf("got %s in %d extents, want %s", got, le.Uint16(f.iblock[2:]), tt.want)
			}
			raw := make([]byte, 4)
			if err := v.readAt(raw, f.off+0x1C); err != nil || le.Uint32(raw) != tt.blocks*8 {
				t.Errorf("%d sectors, %v", le.Uint32(raw), err)
			}
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			if b, err := io.ReadAll(r); err != nil || !bytes.Equal(b, tt.file.Data) {
				t.Errorf("its content differs, %v", err)
			}
		})
	}

	// One of far more than there is room for.
	im := newImage(1024, 16, 256, defaultIncompat)
	im.file(1<<40+5, flagExtents, extents(0, leaf(1<<30, 1, 12)))
	im.fill(12, 'x')
	v, err := im.open()
	if err != nil {
		t.Fatal(err)
	}
	files, err := v.Files()
	if err != nil {
		t.Fatal(err)
	}
	d := make5A(1 << 20)
	if err := Create(d, 1<<20, files, Options{UUID: uuid}); err != nil {
		t.Fatal(err)
	}
	if v, err = Open(bytes.NewReader(d), 1<<20); err != nil {
		t.Fatal(err)
	}
	f, err := v.Lookup("f")
	if err != nil {
		t.Fatal(err)
	}
	r, err := f.Open()
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	if _, err := r.ReadAt(b, 1<<40-1); err != nil || string(b) != "\x00xxxxx" {
		t.Errorf("it ends in %q, %v", b, err)
	}
}

// filled is files with something else in them than what their holes are of.
type filled struct {
	fs.ReadLinkFS
	with *fstest.MapFile
}

func (f filled) ReadDir(p string) ([]fs.DirEntry, error) { return fs.ReadDir(f.ReadLinkFS, p) }

func (f filled) Open(p string) (fs.File, error) {
	if p == "f" {
		return fstest.MapFS{"f": f.with}.Open(p)
	}
	return f.ReadLinkFS.Open(p)
}

// swapped has in "f" the content of another file.
type swapped struct {
	fs.ReadLinkFS
	from fs.FS
	path string
}

func (s swapped) ReadDir(p string) ([]fs.DirEntry, error) { return fs.ReadDir(s.ReadLinkFS, p) }

func (s swapped) Open(p string) (fs.File, error) {
	if p == "f" {
		return s.from.Open(s.path)
	}
	return s.ReadLinkFS.Open(p)
}

// changing is a file that is another each time it is opened.
type changing struct {
	fstest.MapFS
	then []*fstest.MapFile
}

func (c *changing) Open(p string) (fs.File, error) {
	if p != "f" {
		return c.MapFS.Open(p)
	}
	f := c.then[0]
	c.then = c.then[1:]
	return fstest.MapFS{"f": f}.Open(p)
}

func TestHolesFilled(t *testing.T) {
	sparse := Options{UUID: uuid, Sparse: true}
	d := make(dirty, 1<<20)
	if err := Create(d, 1<<20, fstest.MapFS{"f": holed(16384, 0)}, sparse); err != nil {
		t.Fatal(err)
	}
	v, err := Open(bytes.NewReader(d), 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	files, err := v.Files()
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		with *fstest.MapFile
		err  string
	}{
		{"with what was there", holed(16384, 0), ""},
		{"with something else", holed(16384, 1), ""},
		{"at a hole's start", holed(16384, 0, 4096), "f: it has something where it had a hole"},
		{"at a hole's end", holed(16384, 0, 16383), "f: it has something where it had a hole"},
		{"shorter", holed(16383, 0), "f: it has 16383 bytes, not 16384"},
		{"longer", holed(16385, 0), "f: it has more than 16384 bytes"},
	} {
		for from, files := range map[string]fs.FS{
			"image": filled{files.(fs.ReadLinkFS), tt.with},
			"files": &changing{fstest.MapFS{"f": holed(16384, 0)}, []*fstest.MapFile{holed(16384, 0), tt.with}},
		} {
			err := Create(make(dirty, 1<<20), 1<<20, files, sparse)
			if (err == nil) != (tt.err == "") || err != nil && !strings.Contains(err.Error(), tt.err) {
				t.Errorf("%s, %s: error %v, want %q", from, tt.name, err, tt.err)
			}
		}
	}
	// Another file of the same image, and one of the same inode number in another.
	var two [2]fs.FS
	for i, at := range []int{0, 5000} {
		d := make(dirty, 1<<20)
		if err := Create(d, 1<<20, fstest.MapFS{"f": holed(16384, at), "g": holed(16384, 5000)}, sparse); err != nil {
			t.Fatal(err)
		}
		v, err := Open(bytes.NewReader(d), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		if two[i], err = v.Files(); err != nil {
			t.Fatal(err)
		}
	}
	for _, files := range []swapped{{two[0].(fs.ReadLinkFS), two[0], "g"}, {two[0].(fs.ReadLinkFS), two[1], "f"}} {
		if err := Create(make(dirty, 1<<20), 1<<20, files, sparse); err == nil || !strings.Contains(err.Error(), "f: it has something where it had a hole") {
			t.Errorf("%s in place of f: %v", files.path, err)
		}
	}
	to := make5A(1 << 20)
	if err := Create(to, 1<<20, liar{fstest.MapFS{"f": mapFile(10, 0)}, 9}, sparse); err == nil || !strings.Contains(err.Error(), "it has 9 bytes, not 10") || !bytes.Equal(to, make5A(1<<20)) {
		t.Errorf("one shorter than it says: %v", err)
	}
}

func TestBitmap(t *testing.T) {
	for _, tt := range []struct {
		used, n int64
		want    string
	}{
		{0, 32, "\x00\x00\x00\x00"},
		{11, 32, "\xFF\x07\x00\x00"},
		{3, 21, "\x07\x00\xE0\xFF"},
		{21, 21, "\xFF\xFF\xFF\xFF"},
		{0, 1, "\xFE\xFF\xFF\xFF"},
	} {
		if got := string(bitmap(4, tt.used, tt.n)); got != tt.want {
			t.Errorf("%d of %d: %x", tt.used, tt.n, got)
		}
	}
}

// TestManyLinks is of a directory with more in it than are counted.
func TestManyLinks(t *testing.T) {
	for links, want := range map[int]uint16{64999: 64999, 65000: 1, 1 << 20: 1} {
		raw := make([]byte, newInodeSize)
		new(builder).inode(raw, &inode{mode: modeDir, links: links})
		if got := le.Uint16(raw[0x1A:]); got != want {
			t.Errorf("%d links are %d", links, got)
		}
	}
}

// TestFree is of a filesystem of 256 blocks: 4 before the inode table, its 4, and 5 of directories.
func TestFree(t *testing.T) {
	d := make5A(1 << 20)
	if err := Create(d, 1<<20, nil, Options{UUID: uuid}); err != nil {
		t.Fatal(err)
	}
	sb, desc := d[1024:], d[4096:]
	if le.Uint32(sb[0x0C:]) != 243 || le.Uint16(desc[0x0C:]) != 243 || le.Uint32(sb[0x10:]) != 53 || le.Uint16(desc[0x0E:]) != 53 || le.Uint16(desc[0x10:]) != 2 {
		t.Errorf("superblock %x, descriptor %x", sb[:0x14], desc[:0x20])
	}
}

// TestStoredXattrs is of what an inode has just room for, what it has not, and the order of a block.
func TestStoredXattrs(t *testing.T) {
	for _, tt := range []struct {
		name             string
		xattrs           map[string][]byte
		sectors          uint32
		inInode, inBlock string // entries, and the value at the end
	}{
		{"full inode", xattrsOf("user.a", strings.Repeat("a", 68)), 8,
			"\x01\x01\x18\x00\x00\x00\x00\x00\x44\x00\x00\x00", ""},
		{"over by one", xattrsOf("user.a", strings.Repeat("a", 69)), 16,
			"", "\x01\x01\xB8\x0F\x00\x00\x00\x00\x45\x00\x00\x00"},
		// By index, then length, then name.
		{"order", xattrsOf("security.a", strings.Repeat("1", 100), "user.bb", strings.Repeat("2", 100), "user.c", strings.Repeat("3", 100), "trusted.z", strings.Repeat("4", 100)), 16,
			"", "\x01\x01\x9C\x0F\x00\x00\x00\x00\x64\x00\x00\x00????c\x00\x00\x00" +
				"\x02\x01\x38\x0F\x00\x00\x00\x00\x64\x00\x00\x00????bb\x00\x00" +
				"\x01\x04\xD4\x0E\x00\x00\x00\x00\x64\x00\x00\x00????z\x00\x00\x00" +
				"\x01\x06\x70\x0E\x00\x00\x00\x00\x64\x00\x00\x00????a\x00\x00\x00"},
	} {
		d := make5A(1 << 20)
		o := Options{UUID: uuid, Attributes: func(p string, a *Attributes) error {
			if p == "f" {
				a.Xattrs = tt.xattrs
			}
			return nil
		}}
		if err := Create(d, 1<<20, fstest.MapFS{"f": mapFile(1, 0)}, o); err != nil {
			t.Fatal(err)
		}
		v, err := Open(bytes.NewReader(d), 1<<20)
		if err != nil {
			t.Fatal(err)
		}
		f, err := v.Lookup("f")
		if err != nil {
			t.Fatal(err)
		}
		if got := le.Uint32(d[f.off+0x1C:]); got != tt.sectors || (f.xattrBlock != 0) != (tt.inBlock != "") {
			t.Errorf("%s: %d sectors, xattrs in block %d", tt.name, got, f.xattrBlock)
			continue
		}
		at, want := f.off+164, tt.inInode
		if want == "" {
			at, want = int64(f.xattrBlock)<<12+32, tt.inBlock
		}
		got := bytes.Clone(d[at:][:len(want)])
		for i := range got { // the hashes, which e2fsck checks
			if want[i] == '?' {
				got[i] = '?'
			}
		}
		if string(got) != want {
			t.Errorf("%s: got  %q\nwant %q", tt.name, got, want)
		}
	}
}

// TestJournal is of where the journal is, and that nothing is left in it for Linux to take for a
// transaction.
func TestJournal(t *testing.T) {
	for _, tt := range []struct {
		size, journal, blocks int64
		zeroed                bool
	}{
		{2047 << 12, 0, 0, false},
		{2048 << 12, 0, 1024, false},
		{32767 << 12, 0, 1024, false},
		{32768 << 12, 0, 4096, false},
		{64 << 20, NoJournal, 0, false},
		{64 << 20, 1024 << 12, 1024, false},
		{64 << 20, 5000 << 12, 5000, true},
	} {
		d := make5A(tt.size)
		if tt.zeroed {
			clear(d)
		}
		if err := Create(d, tt.size, nil, Options{UUID: uuid, Time: when, Journal: tt.journal, Zeroed: tt.zeroed}); err != nil {
			t.Fatal(err)
		}
		v, err := Open(bytes.NewReader(d), tt.size)
		if err != nil {
			t.Fatal(err)
		}
		sb := d[1024:2048]
		if has := v.Features().Compat&4 != 0; has != (tt.blocks > 0) || le.Uint32(sb[0xE0:]) != map[bool]uint32{true: 8}[has] {
			t.Errorf("of %d: features %x, inode %d", tt.size, v.Features(), le.Uint32(sb[0xE0:]))
		}
		if tt.blocks == 0 {
			continue
		}
		f, err := (&inodeReader{fs: v}).read(8)
		if err != nil {
			t.Fatal(err)
		}
		if f.Size != tt.blocks<<12 || f.Mode != 0o100600 || sb[0xFD] != 1 || !f.Modified.Equal(when) || !bytes.Equal(sb[0x10C:0x148], f.iblock[:]) || int64(le.Uint32(sb[0x14C:])) != f.Size {
			t.Errorf("of %d: the journal is %+v", tt.size, f)
		}
		r, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(r)
		if err != nil {
			t.Fatal(err)
		}
		want := make([]byte, f.Size)
		copy(want, "\xC0\x3B\x39\x98\x00\x00\x00\x04\x00\x00\x00\x00\x00\x00\x10\x00")
		want[0x12], want[0x13] = byte(tt.blocks>>8), byte(tt.blocks)
		want[0x17], want[0x1B], want[0x43] = 1, 1, 1
		copy(want[0x30:], uuid[:])
		if !bytes.Equal(got, want) {
			t.Errorf("of %d: the journal holds something else: %x", tt.size, got[:0x50])
		}
	}
}
