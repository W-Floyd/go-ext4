package ext4

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestExternalCreate has Linux, in a container, check, read, write to and grow filesystems made
// here, and recover them from their journals.
func TestExternalCreate(t *testing.T) {
	if os.Getenv("EXT4_EXTERNAL") == "" {
		t.Skip("EXT4_EXTERNAL is not set")
	}
	tree := sampleTree()
	links := map[string]int{".": 6, "large.bin": 3, "dir": 3}
	for p := "deeper"; tree[p+"/deeper"] != nil; p += "/deeper" {
		links[p] = 3
	}
	var want []string
	if err := fs.WalkDir(tree, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		a := Attributes{}
		if err := sampleAttributes(p, &a); err != nil {
			return err
		}
		is := p
		if a.HardLink != "" {
			is = a.HardLink
			a = Attributes{}
		}
		info, err := fs.Lstat(tree, is)
		if err != nil {
			return err
		}
		mode, err := rawMode(info.Mode())
		if err != nil {
			return err
		}
		n := max(links[is], 1)
		if d.IsDir() {
			n = max(n, 2)
		}
		s := fmt.Sprintf("%s|%x %d:%d %d %x:%x %s", p, mode, a.UID, a.GID, n, a.Major, a.Minor, info.ModTime().UTC().Format("2006-01-02 15:04:05.000000000"))
		switch {
		case info.Mode().IsRegular():
			s += fmt.Sprintf(" %x", sha256.Sum256(tree[is].Data))
		case info.Mode()&fs.ModeSymlink != 0:
			s += " " + string(tree[p].Data)
		}
		want = append(want, s)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want = append(want, "lost+found|41c0 0:0 2 0:0 "+when.Format("2006-01-02 15:04:05.000000000"))

	dir := t.TempDir()
	sizes := map[string]int64{"1024": 300 << 20, "2048": 300 << 20, "4096": 64 << 20, "zeroed": 1 << 30, "huge": 200 << 30, "large-1024": 20 << 30, "copied": 128 << 20}
	for name, size := range sizes {
		o := sampleOptions()
		switch name {
		case "1024", "large-1024":
			o.BlockSize, o.Label = 1024, "of 1024"
		case "2048":
			o.BlockSize, o.Journal = 2048, NoJournal
		case "zeroed":
			o.Zeroed, o.Sparse = true, true
		}
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		files := fs.FS(tree)
		if name == "copied" {
			from := make(dirty, 64<<20)
			o.Sparse = true
			if err := Create(from, 64<<20, tree, o); err != nil {
				t.Fatal(err)
			}
			v, err := Open(bytes.NewReader(from), 64<<20)
			if err != nil {
				t.Fatal(err)
			}
			if files, err = v.Files(); err != nil {
				t.Fatal(err)
			}
			o.Attributes, o.Sparse = nil, false
		}
		if err := Create(f, size, files, o); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if st, err := f.Stat(); err != nil || st.Size() != size {
			t.Errorf("%s is of %v bytes, %v", name, st.Size(), err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Create(filepath.Join(dir, "vast"))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(4 << 30); err != nil {
		t.Fatal(err)
	}
	if err := Create(sparse{f}, 4<<30, vastTree(), Options{UUID: uuid, BlockSize: 1024}); err != nil {
		t.Fatal(err)
	}
	f.Close()
	cmd := exec.Command("docker", "run", "--rm", "-i", "--privileged", "-v", dir+":/d", "debian:stable-slim", "sh", "-s")
	cmd.Stdin = strings.NewReader(`
(apt-get update && apt-get install -y e2fsprogs attr acl) >/dev/null 2>&1
export TZ=UTC
mkdir /cut
mount -t tmpfs -o size=3G tmpfs /cut # not on the disk of whoever runs this
cd /d
for v in *; do
	(
	m=/m-$v
	mkdir $m
	(
	set -e
	e2fsck -fn $v
	if [ $v = vast ]; then
		mount -t ext4 -o loop,ro $v $m
		[ "$(stat -c %s $m/vast) $(tail -c 2 $m/vast | od -An -tx1)" = "3221225473  00 01" ]
		exit
	fi
	mount -t ext4 -o loop,ro $v $m
	(cd $m; find . | while IFS= read -r p; do
		h=; if [ -L "$p" ]; then h=" $(readlink "$p")"; elif [ -f "$p" ]; then h=" $(sha256sum < "$p" | cut -d' ' -f1)"; fi
		n=${p#./}
		echo "$n|$(stat -c '%f %u:%g %h %t:%T %y' "$p" | sed 's/ +0000//')$h"
	done) > /tmp/$v.list
	mv /tmp/$v.list $v.list
	(cd $m; getfattr -h -d -m - -e hex . exact empty large.bin linked secret dir link "link of 60" pipe; getfacl -cn secret) > /tmp/$v.xattrs
	mv /tmp/$v.xattrs $v.xattrs
	umount $m
	mount -t ext4 -o loop $v $m
	mkdir "$m/made by Linux"
	head -c 30000000 /dev/urandom > "$m/made by Linux/and filled"
	for i in $(seq 2000); do : > "$m/dir/another $i"; done
	case $v in zeroed|copied) blocks=32;; 1024|large-1024) blocks=6146;; 2048) blocks=6148;; *) blocks=6152;; esac
	[ $(stat -c %b $m/holes) = $blocks ]
	printf filled | dd of=$m/holes bs=1 seek=500000 conv=notrunc status=none
	printf more | dd of=$m/holes bs=1 seek=5000000 conv=notrunc status=none
	setfattr -n user.long -v shorter $m/empty
	setfattr -x user.zz $m/empty
	setfattr -n user.new -v "$(head -c 500 /dev/zero | tr '\0' n)" $m/exact
	setfacl -m u:5:r $m/secret
	rm $m/over $m/linked "$m/link of 60"
	rm -r $m/deeper
	umount $m
	e2fsck -fn $v
	[ $v != 2048 ] || tune2fs -j $v
	truncate -s +200M $v
	e2fsck -fp $v
	resize2fs $v
	e2fsck -fn $v
	mount -t ext4 -o loop $v $m
	[ "$(tr -d '\0' < $m/holes)" = xxfilledxxmore ]
	cmp $m/large.bin $m/dir/linked
	[ "$(getfattr --only-values -n user.long $m/empty)" = shorter ]
	getfacl -cn $m/secret | grep -q '^user:5:r--$'
	getfacl -cn "$m/dir/another 1" | grep -q '^user:1000:rwx'
	if [ $v = huge ]; then # slow to copy
		umount $m
		exit
	fi
	# What is on the disk while it is in use is what a power cut would leave.
	mkdir $m/lost-power
	for i in $(seq 300); do echo $i > $m/lost-power/$i; done
	sync -f $m
	for i in $(seq 300); do echo more >> $m/lost-power/$i; mv $m/lost-power/$i $m/lost-power/new$i; done
	sync $m/lost-power/new300
	dd if=$v of=/cut/$v bs=64K conv=sparse status=none
	umount $m
	dumpe2fs -h /cut/$v 2>/dev/null | grep -q needs_recovery
	dd if=/cut/$v of=/cut/$v-2 bs=64K conv=sparse status=none
	mount -t ext4 -o loop /cut/$v $m
	[ "$(cat $m/lost-power/new300 | tr '\n' ' ')" = "300 more " ]
	umount $m
	e2fsck -fn /cut/$v
	e2fsck -fy /cut/$v-2 || [ $? = 1 ]
	e2fsck -fn /cut/$v-2
	rm /cut/$v /cut/$v-2
	) > $v.log 2>&1
	[ $? != 0 ] || echo ok > $v.ok
	umount $m 2>/dev/null
	) &
done
wait
dmesg | grep -i 'ext4.*loop.*error' | tail -5
`)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	t.Logf("%s", out)
	sizes["vast"] = 0
	for name := range sizes {
		log, _ := os.ReadFile(filepath.Join(dir, name+".log"))
		if _, err := os.Stat(filepath.Join(dir, name+".ok")); err != nil {
			t.Errorf("%s: %s", name, log)
			continue
		}
		t.Logf("%s: %s", name, log)
		if name == "vast" {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, name+".list"))
		if err != nil {
			t.Fatal(err)
		}
		if x, err := os.ReadFile(filepath.Join(dir, name+".xattrs")); err != nil || sortedXattrs(string(x)) != sortedXattrs(wantXattrs) {
			t.Errorf("%s: xattrs %s, %v", name, x, err)
		}
		got := strings.Split(string(bytes.TrimSpace(b)), "\n")
		for _, l := range got {
			if !slices.Contains(want, l) {
				t.Errorf("%s: has %s", name, l)
			}
		}
		for _, l := range want {
			if !slices.Contains(got, l) {
				t.Errorf("%s: has no %s", name, l)
			}
		}
	}
}

// sortedXattrs are each file's in the order of their names, which getfattr does not have them in.
func sortedXattrs(s string) string {
	files := strings.Split(strings.TrimSpace(s), "\n\n")
	for i, f := range files {
		l := strings.Split(f, "\n")
		slices.Sort(l[1:])
		files[i] = strings.Join(l, "\n")
	}
	return strings.Join(files, "\n\n")
}

const hexACL = "0x0200000001000600ffffffff02000700e8030000020004007011010004000400ffffffff080000000500000010000700ffffffff20000000ffffffff"

var wantXattrs = `# file: .
security.selinux=0x753a6f626a6563745f723a726f6f743a733000

# file: exact
security.capability=0x0100000200200000000000000000000000000000
user.a=0x
user.b=0x

# file: empty
security.selinux=0x753a6f626a6563745f723a656d7074793a733000
trusted.t=0x` + strings.Repeat("74", 103) + `
user.long=0x` + strings.Repeat("6c", 101) + `
user.yy=0x` + strings.Repeat("79", 91) + `
user.zz=0x` + strings.Repeat("7a", 90) + `
user.é=0x` + strings.Repeat("65", 102) + `

# file: large.bin
user.most=0x` + strings.Repeat("6d", 960) + `

# file: linked
user.most=0x` + strings.Repeat("6d", 960) + `

# file: secret
system.posix_acl_access=` + hexACL + `

# file: dir
system.posix_acl_access=` + hexACL + `
system.posix_acl_default=` + hexACL + `

# file: link
security.selinux=0x` + strings.Repeat("73", 200) + `

# file: link of 60
security.selinux=0x` + strings.Repeat("73", 200) + `

# file: pipe
security.selinux=0x` + strings.Repeat("73", 200) + `

user::rw-
user:1000:rwx
user:70000:r--
group::r--
group:5:---
mask::rwx
other::---
`

// TestExternalAttributes reads what Linux set.
func TestExternalAttributes(t *testing.T) {
	if os.Getenv("EXT4_EXTERNAL") == "" {
		t.Skip("EXT4_EXTERNAL is not set")
	}
	dir := t.TempDir()
	cmd := exec.Command("docker", "run", "--rm", "-i", "--privileged", "-v", dir+":/d", "debian:stable-slim", "sh", "-s")
	cmd.Stdin = strings.NewReader(`
(apt-get update && apt-get install -y e2fsprogs attr acl) >/dev/null 2>&1
set -e
mkdir /cut /m
mount -t tmpfs -o size=1G tmpfs /cut
truncate -s 64M /cut/disk
mke2fs -q -t ext4 -O ea_inode,64bit /cut/disk
mount -o loop /cut/disk /m
cd /m
echo x > f
chown 70000:4294967294 f
ln f g
setfattr -n user.none f
setfattr -n user.small -v small f
setfattr -n user.medium -v "$(head -c 1000 /dev/zero | tr '\0' m)" f
setfattr -n user.large -v "$(head -c 30000 /dev/zero | tr '\0' l)" f
setfattr -n trusted.t -v t f
setfattr -n security.selinux -v label f
setfacl -m u:1000:rwx,g:5:- f
mkdir d
setfacl -d -m u:1000:rwx d
mknod -m 600 old c 1 3
mknod -m 600 new b 259 70000
mknod -m 600 none c 0 0
cd /
umount /m
e2fsck -fn /cut/disk
cp /cut/disk /d/disk
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	b, err := os.ReadFile(filepath.Join(dir, "disk"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := Open(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	const (
		owner = "\x01\x00\x06\x00\xFF\xFF\xFF\xFF"
		named = "\x02\x00\x07\x00\xE8\x03\x00\x00"
		group = "\x04\x00\x04\x00\xFF\xFF\xFF\xFF"
		five  = "\x08\x00\x00\x00\x05\x00\x00\x00"
		mask  = "\x10\x00\x07\x00\xFF\xFF\xFF\xFF"
		other = "\x20\x00\x04\x00\xFF\xFF\xFF\xFF"
	)
	f := map[string][]byte{
		"user.none": {}, "user.small": []byte("small"), "trusted.t": []byte("t"), "security.selinux": []byte("label"),
		"user.medium":             bytes.Repeat([]byte("m"), 1000),
		"user.large":              bytes.Repeat([]byte("l"), 30000),
		"system.posix_acl_access": []byte("\x02\x00\x00\x00" + owner + named + group + five + mask + other),
	}
	for _, tt := range []struct {
		path                   string
		uid, gid, major, minor uint32
		links                  uint16
		xattrs                 map[string][]byte
	}{
		{"f", 70000, 4294967294, 0, 0, 2, f},
		{"g", 70000, 4294967294, 0, 0, 2, f},
		{"d", 0, 0, 0, 0, 2, map[string][]byte{"system.posix_acl_default": []byte("\x02\x00\x00\x00" +
			"\x01\x00\x07\x00\xFF\xFF\xFF\xFF" + named + "\x04\x00\x05\x00\xFF\xFF\xFF\xFF" + mask + "\x20\x00\x05\x00\xFF\xFF\xFF\xFF")}},
		{"old", 0, 0, 1, 3, 1, nil},
		{"new", 0, 0, 259, 70000, 1, nil},
		{"none", 0, 0, 0, 0, 1, nil},
	} {
		e, err := v.Lookup(tt.path)
		if err != nil {
			t.Fatal(err)
		}
		x, err := e.Xattrs()
		if err != nil || !maps.EqualFunc(x, tt.xattrs, bytes.Equal) {
			t.Errorf("%s has xattrs %.300q, %v", tt.path, x, err)
		}
		if e.UID != tt.uid || e.GID != tt.gid || e.Major != tt.major || e.Minor != tt.minor || e.Links != tt.links {
			t.Errorf("%s is %+v", tt.path, e)
		}
	}
}
