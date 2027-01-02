package ext4

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestExternalRecover compares recovering what Linux left, as if its power had been cut, with
// e2fsck doing only that, by every byte, and with what Linux then mounts.
func TestExternalRecover(t *testing.T) {
	if os.Getenv("EXT4_EXTERNAL") == "" {
		t.Skip("EXT4_EXTERNAL is not set")
	}
	dir := t.TempDir()
	cmd := exec.Command("docker", "run", "--rm", "-i", "--privileged", "-v", dir+":/d", "debian:stable-slim", "sh", "-s")
	cmd.Stdin = strings.NewReader(`
(apt-get update && apt-get install -y e2fsprogs) >/dev/null 2>&1
for i in $(seq 0 40); do [ -e /dev/loop$i ] || mknod /dev/loop$i b 7 $i; done
mkdir /w
mount -t tmpfs -o size=4G tmpfs /w
cd /w
make() { # a name, how to mount it, and how to make it
	n=$1 o=$2 m=/m-$1
	shift 2
	mkdir $m
	truncate -s 64M $n
	mke2fs -q -F "$@" $n
	mount -o loop,commit=300,$o $n $m
	# The first leaves what it commits only in the journal, but may be a fast commit.
	save() { if [ $n = fast-none ]; then sync -f $m; else sync $m/escaped$round; fi; }
	for round in 1 2 3; do
		mkdir $m/d$round
		for i in $(seq 200); do
			echo $round $i > $m/d$round/$i
			ln -s $i $m/d$round/link$i
		done
		printf '\300\073\071\230 begins as the journal does' > $m/escaped$round
		head -c 300000 /dev/urandom > $m/large$round
		echo >> $m/escaped$round
		save
		rm -r $m/d$round/1*
		mv $m/d$round/2 $m/d$round/moved
		[ $round = 1 ] || rm -r $m/d$((round-1)) $m/large$((round-1)) # revokes, and uses again
		echo >> $m/escaped$round
		save
		echo more >> $m/d$round/3
		echo >> $m/escaped$round
		save
	done
	cp $n $n.cut
	umount $m
	finish $n
}
finish() {
	n=$1 m=/m-$1
	mkdir -p $m
	dumpe2fs -h $n.cut 2>/dev/null | grep -E 'needs_recovery|^Journal (features|start|sequence|checksum)' | tr -s ' \n' ' '
	debugfs -R 'logdump -a' $n.cut 2>/dev/null | grep -c 'Revoke FS' | sed 's/$/ revoked/'
	cp $n.cut $n.e2fsck
	e2fsck -y -E journal_only $n.e2fsck
	echo "e2fsck: $?"
	cp $n.cut $n.linux
	if mount -o loop $n.linux $m; then
		(cd $m; find . -mindepth 1 | while IFS= read -r p; do
			h=; if [ -L "$p" ]; then h=" $(readlink "$p")"; elif [ -f "$p" ]; then h=" $(sha256sum < "$p" | cut -d' ' -f1)"; fi
			echo "${p#./} $(stat -c %f "$p")$h"
		done) > /d/$n.list
		umount $m
	fi
	cp $n.cut $n.e2fsck /d
}
run() { ( make "$@" ) > /d/$1.log 2>&1; }
run plain defaults -t ext4 -b 4096 &
run data-4096 data=journal -t ext4 -b 4096 &
run data-1024 data=journal -t ext4 -b 1024 -J size=4 &
run small data=journal -t ext4 -b 1024 -J size=1 -O ^64bit &
run no-csum data=journal -t ext4 -b 1024 -O ^metadata_csum,^64bit &
run old-csum data=journal,journal_checksum -t ext4 -b 1024 -O ^metadata_csum &
run old-csum-32 journal_checksum -t ext4 -b 4096 -O ^metadata_csum,^64bit &
run async data=writeback,journal_async_commit -t ext4 -b 4096 &
run ext3 data=journal -t ext3 -b 2048 &
run fast defaults -t ext4 -b 4096 -O fast_commit &
run fast-none defaults -t ext4 -b 4096 -O fast_commit &
wait
# What Linux no longer writes.
for v in 2 3; do for o in 64bit ^64bit; do
	n=debugfs-$v-$o
	(
	truncate -s 16M $n.cut
	mke2fs -q -F -t ext4 -b 1024 -O $o $n.cut
	head -c 3072 /dev/urandom > $n.a
	printf '\300\073\071\230' > $n.b
	head -c 2044 /dev/urandom >> $n.b
	debugfs -w -f - $n.cut <<E
jo -c -v $v
jw -b 9000,9001,9002 $n.a
jw -b 9003,9004 $n.b
jw -r 9001,9003
jw -b 9003 $n.b
jc
E
	finish $n
	) > /d/$n.log 2>&1
done; done
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	logs, err := filepath.Glob(filepath.Join(dir, "*.log"))
	if err != nil || len(logs) != 15 {
		t.Fatalf("%d images, %v", len(logs), err)
	}
	for _, p := range logs {
		base := strings.TrimSuffix(p, ".log")
		t.Run(filepath.Base(base), func(t *testing.T) {
			log, _ := os.ReadFile(p)
			t.Logf("%s", log)
			cut, err := os.ReadFile(base + ".cut")
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(base + ".e2fsck")
			if err != nil {
				t.Fatal(err)
			}
			size := int64(len(cut))
			r, err := Recover(bytes.NewReader(cut), size)
			if filepath.Base(base) == "fast" {
				if !errors.Is(err, ErrUnsupported) {
					t.Errorf("got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(io.NewSectionReader(r, 0, size))
			if err != nil {
				t.Fatal(err)
			}
			v, err := Open(r, size)
			if err != nil {
				t.Fatal(err)
			}
			if sb := got[1024:2048]; le.Uint32(sb[0x64:])&roCompatMetadataCsum != 0 && le.Uint32(sb[0x3FC:]) != crc(^uint32(0), sb[:0x3FC]) {
				t.Error("the superblock's checksum is wrong")
			}
			if changed := len(r.(*recovered).blocks); changed < 5 {
				t.Errorf("only %d blocks were recovered", changed)
			}
			// e2fsck also says when it wrote and how much, and that no file is an orphan.
			for _, b := range [][]byte{got[1024:2048], want[1024:2048]} {
				clear(b[0x30:0x34])
				clear(b[0x178:0x180])
				clear(b[0x3FC:])
				b[0x66] &^= 1
			}
			for i := range int(size / 1024) {
				if g, w := got[i*1024:][:1024], want[i*1024:][:1024]; !bytes.Equal(g, w) {
					var at []string
					for j := range g {
						if g[j] != w[j] {
							at = append(at, fmt.Sprintf("%#x:%02x/%02x", j, g[j], w[j]))
						}
					}
					t.Errorf("KiB %d differs: %.600s", i, at)
				}
			}
			b, err := os.ReadFile(base + ".list")
			if err != nil {
				t.Fatal(err)
			}
			list := strings.Split(strings.TrimSpace(string(b)), "\n")
			var ours []string
			if err := v.Walk(func(f *File) error {
				s := fmt.Sprintf("%s %x", f.Path, f.Mode)
				if f.IsDir {
					ours = append(ours, s)
					return nil
				}
				r, err := f.Open()
				if err != nil {
					return err
				}
				b, err := io.ReadAll(r)
				if f.Mode&modeFormat == modeSymlink {
					s += " " + string(b)
				} else {
					s += fmt.Sprintf(" %x", sha256.Sum256(b))
				}
				ours = append(ours, s)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			slices.Sort(list)
			slices.Sort(ours)
			if !slices.Equal(list, ours) {
				t.Errorf("has %d entries, and in Linux %d", len(ours), len(list))
			}
		})
	}
}
