#!/bin/sh
# Regenerates assets/blockmap.ext4: every inode uses the legacy indirect block
# map, but the superblock advertises the extent feature (set afterwards, which
# converts nothing), as on real images mixing both. 4000 blocks at 2048 per
# group leaves a partial last group, and -N 256 puts later inodes in it.
# e2fsck -D turns many/ into a hash-tree directory. Without flex_bg, as Android
# images are built, each group's inode table sits in that group. Contents must
# match blockmap_test.go.
set -eu
cd "$(dirname "$0")/.."
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT

python3 - "$stage" <<'PY'
import os, struct, sys
root = sys.argv[1]

def pattern(off, n):
    # Every 4-byte word is its own file offset, so a misplaced block shows.
    return b"".join(struct.pack("<I", o) for o in range(off, off + n, 4))

def write(path, size, regions):
    path = os.path.join(root, path)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "wb") as f:
        for off, n in regions:
            f.seek(off)
            f.write(pattern(off, n))
        f.truncate(size)

with open(os.path.join(root, "small.txt"), "w") as f:
    f.write("hello, block map\n")
write("single.bin", 100 << 10, [(0, 100 << 10)])
write("double.bin", 400 << 10, [(0, 400 << 10)])
write("sparse.bin", 600 << 10, [(0, 4 << 10), (100 << 10, 4 << 10), (300 << 10, 4 << 10)])
write("triple.bin", (70 << 20) + (4 << 10), [(70 << 20, 4 << 10)])
os.makedirs(os.path.join(root, "subdir"))
with open(os.path.join(root, "subdir", "nested.txt"), "w") as f:
    f.write("nested\n")
os.makedirs(os.path.join(root, "many"))
for i in range(200):
    with open(os.path.join(root, "many", "entry-%03d-with-a-long-name" % i), "w") as f:
        f.write("%d\n" % i)
PY

rm -f assets/blockmap.ext4
mke2fs -q -t ext4 -O ^extent,^64bit,^flex_bg -b 1024 -g 2048 -N 256 -E root_owner=0:0 \
    -d "$stage" assets/blockmap.ext4 4000
e2fsck -fyD assets/blockmap.ext4 >/dev/null 2>&1 || [ $? -le 1 ]
tune2fs -O extent assets/blockmap.ext4 >/dev/null
