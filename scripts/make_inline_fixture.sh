#!/bin/sh
# Regenerates assets/inline.ext4 (inline_data). 512-byte inodes hold up to 384
# bytes inline, 320 of them in the xattr. mke2fs -d neither spills an inline
# directory into its xattr nor makes the root inline, so both are converted from
# blocks here: each directory's records are repacked into the inode. e2fsck -fn
# then checks the result. Linux won't mount it, as it refuses any root with an
# i_blocks of 0; "debugfs -w -R 'sif / blocks 2'" on a copy gets past that. Contents must match inline_test.go.
set -eu
cd "$(dirname "$0")/.."
PATH="/opt/homebrew/opt/e2fsprogs/sbin:$PATH"
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT

python3 - "$stage/root" <<'PY'
import os, sys
root = sys.argv[1]

def write(path, data):
    path = os.path.join(root, path)
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "wb") as f:
        f.write(data)

for n in (0, 1, 59, 60, 61, 150, 5000):
    write("f%d" % n, bytes(33 + i % 94 for i in range(n)))
write("small/a", b"a\n")
write("small/b", b"b\n")
for i in range(10):
    write("spill/entry-%d" % i, b"%d\n" % i)
for i in range(60):
    write("grown/entry-%02d" % i, b"%d\n" % i)
write("grown/" + "n" * 255, b"long\n")
# Targets in i_block alone, inline, and in a block.
os.makedirs(os.path.join(root, "links"))
for n in (1, 59, 60, 150, 500):
    os.symlink("t" * n, os.path.join(root, "links", "l%d" % n))
PY

img=assets/inline.ext4
rm -f "$img"
mke2fs -q -t ext4 -O inline_data,^has_journal -I 512 -b 1024 -N 128 -E root_owner=0:0 -d "$stage/root" "$img" 512
# A second xattr beside system.data.
debugfs -w -R 'ea_set /f150 user.note before' "$img" 2>/dev/null

python3 - "$img" "$stage" <<'PY'
import re, struct, subprocess, sys
img, stage = sys.argv[1:]

def debugfs(*cmds):
    return subprocess.run(["debugfs", "-w", "-f", "-", img], input="\n".join(cmds) + "\n",
                          capture_output=True, text=True, check=True).stdout

def inline(path):
    ino = parent = None
    records = []
    # /inode/mode/uid/gid/name/size/
    for line in debugfs("ls -p " + path).splitlines():
        m = re.match(r"/(\d+)/(\d+)/\d*/\d*/([^/]+)/", line)
        if not m or m[1] == "0":
            continue
        n, name = int(m[1]), m[3].encode()
        if name == b".":
            ino = n
        elif name == b"..":
            parent = n
        else:
            records.append((n, 2 if m[2].startswith("04") else 1, name))

    runs = [(56, []), (320, [])]
    for rec in records:
        need = (8 + len(rec[2]) + 3) & ~3
        for i, (left, recs) in enumerate(runs):
            if left >= need:
                recs.append(rec)
                runs[i] = (left - need, recs)
                break
        else:
            raise SystemExit("%s does not fit inline" % path)

    def pack(recs, size=None):
        out = b""
        for i, (n, ftype, name) in enumerate(recs):
            rec_len = (8 + len(name) + 3) & ~3
            if size and i == len(recs) - 1:
                rec_len = size - len(out)  # the last record takes the run's slack
            out += struct.pack("<IHBB", n, rec_len, len(name), ftype) + name.ljust(rec_len - 8, b"\0")
        return out

    iblock = struct.pack("<I", parent) + pack(runs[0][1], 56)
    value = pack(runs[1][1])
    assert len(iblock) == 60 and value
    with open(stage + "/value", "wb") as f:
        f.write(value)
    words = struct.unpack("<15I", iblock)
    debugfs("sif <%d> flags 0x10000000" % ino, "sif <%d> blocks 0" % ino,
            *("sif <%d> block[%s] 0x%x" % (ino, k, w)
              for k, w in zip(list(range(12)) + ["IND", "DIND", "TIND"], words)),
            "ea_set -f %s/value <%d> system.data" % (stage, ino),
            "sif <%d> size %d" % (ino, 60 + len(value)))

inline("/spill")
inline("/")
PY

# Frees the converted directories' old blocks.
e2fsck -fy "$img" >/dev/null 2>&1 || [ $? -le 1 ]
e2fsck -fn "$img"
