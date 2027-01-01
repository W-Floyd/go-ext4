package ext4

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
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
	sizes := map[string]int64{"1024": 300 << 20, "2048": 300 << 20, "4096": 64 << 20, "zeroed": 1 << 30, "huge": 200 << 30, "large-1024": 20 << 30}
	for name, size := range sizes {
		o := sampleOptions()
		switch name {
		case "1024", "large-1024":
			o.BlockSize, o.Label = 1024, "of 1024"
		case "2048":
			o.BlockSize, o.Journal = 2048, NoJournal
		case "zeroed":
			o.Zeroed = true
		}
		f, err := os.Create(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		if err := Create(f, size, tree, o); err != nil {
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
(apt-get update && apt-get install -y e2fsprogs) >/dev/null 2>&1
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
	umount $m
	mount -t ext4 -o loop $v $m
	mkdir "$m/made by Linux"
	head -c 30000000 /dev/urandom > "$m/made by Linux/and filled"
	for i in $(seq 2000); do : > "$m/dir/another $i"; done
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
	cmp $m/large.bin $m/dir/linked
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
