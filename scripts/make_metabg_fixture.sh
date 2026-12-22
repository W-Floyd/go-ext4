#!/bin/sh
# Regenerates assets/metabg.ext4 (meta_bg). A 1024-byte block holds 16 64-byte
# descriptors, so those of groups 16 and 17 are in group 16, not after the
# superblock. With 8 inodes per group, the last files' inodes are in those
# groups. Contents must match metabg_test.go.
set -eu
cd "$(dirname "$0")/.."
PATH="/opt/homebrew/opt/e2fsprogs/sbin:$PATH"
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT

i=0
while [ $i -lt 128 ]; do
    echo "$i" > "$stage/$(printf 'f%03d' $i)"
    i=$((i + 1))
done

rm -f assets/metabg.ext4
mke2fs -q -t ext4 -O meta_bg,64bit,^resize_inode,^has_journal -b 1024 -g 256 -N 144 \
    -E root_owner=0:0 -d "$stage" assets/metabg.ext4 4609
e2fsck -fn assets/metabg.ext4
