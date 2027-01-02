# go-ext4

Reads *ext2*, *ext3* and *ext4* images in Go, and says exactly which bytes of the image each file occupies. It needs no privileges, FUSE or kernel support, and has no dependencies. It also makes new ext4 images, and never changes one.

This is a fork of [dsoprea/go-ext4](https://github.com/dsoprea/go-ext4), with a different API.

## Use

```go
fs, err := ext4.Open(r, size) // an io.ReaderAt and the image's length

// Every entry, breadth-first in directory order.
err = fs.Walk(func(f *ext4.File) error {
	extents, err := f.Extents() // []Extent{Off, Len}, adding up to f.Size; Off is -1 for a hole
	r, err := f.Open()          // *io.SectionReader
	...
})

// One path, or one directory, reading only what leads to it.
f, err := fs.Lookup("etc/hosts")
files, err := dir.ReadDir()
```

An `FS` is safe for concurrent use if its reader is. See the package documentation for the rest.

### Recovering an image

An image of a filesystem that was not unmounted may have its newest metadata only in its journal:

```go
r, err := ext4.Recover(r, size) // r itself, if there is nothing to do
fs, err := ext4.Open(r, size)
```

- **Nothing is written.** What `Recover` returns reads as the image does once replayed. Extents are of that, so read by them from it and not from the original. Copied out, it is a recovered image.
- **Files deleted while open** are not freed, nor truncations ended, as Linux does next.
- **Fast commits** (`fast_commit`, off by default) that are yet to be replayed are `ErrUnsupported`, as is a journal on another device.

### Making an image

```go
w, err := os.Create("root.img")
err = ext4.Create(w, 2<<30, os.DirFS("root"), ext4.Options{
	UUID:   uuid,
	Time:   made,
	Zeroed: true, // w is a new file
	Attributes: func(path string, a *ext4.Attributes) error {
		if strings.HasPrefix(path, "home/user") {
			a.UID, a.GID = 1000, 1000
		}
		a.Xattrs = map[string][]byte{"security.selinux": label(path)}
		return nil
	},
})
```

- **The files** are any `fs.FS`. Modes, symlinks and times are kept. All are root's, and hard links, device numbers and extended attributes are not known, unless `Attributes` says or the files are of another image (below).
- **The same arguments make the same bytes.** Files are in the order of their names.
- **The format** is ext4 with extents and metadata checksums. ext2 and ext3 are not made.
- **The journal** is empty, and of the size `mke2fs` would give it unless `Options.Journal` says.
- **Extended attributes**, and so ACLs, capabilities and SELinux labels, are those `Attributes` gives. A file's must fit its inode and one block.
- **Holes** are kept of another image's files, and with `Options.Sparse` are made of the blocks of other files that are only zeros.

### Copying an image

```go
files, err := fs.Files() // an io/fs.FS
err = ext4.Create(w, 4<<30, files, ext4.Options{UUID: uuid, Label: fs.Label()})
```

Owners, devices, hard links, holes and extended attributes are kept. `Attributes` may still change them, and wrapping `files` may leave some out. Not kept: times other than that of modification, and inode flags and numbers.

## Notes

- **Extents** are byte runs in file order, with adjacent ones merged. A block that is allocated but unwritten counts as a hole, because the image can hold anything there. For a `File` that is `Inline` (inline data, or a short symlink), they point into the inode table and are not aligned to blocks.
- **Files may share blocks** (deduplicated images do), and this is not reported.
- **Images are untrusted.** Whatever is inconsistent is an error wrapping `ErrCorrupt`; what lies past the end of a truncated image is `ErrTruncated` once it is needed. `ReadDir` still lists an entry whose inode is either, with its `Err` set; `Walk` and `Lookup` fail. A small image can still declare a sparse file of terabytes.
- **Supported:** extents and block maps, 1 KiB to 64 KiB blocks, `64bit`, `flex_bg`, `meta_bg`, `bigalloc`, `inline_data`, `large_dir`, `casefold`, hash-tree directories, and filesystems without `filetype`. A filesystem with an incompatible feature that is not supported (such as `encrypt` or `compression`) is refused with `ErrUnsupported`, naming the feature.
- **Extended attributes** (`File.Xattrs`) are as Linux's `getxattr` has them, wherever they are stored: in the inode, a block, or inodes of their own (`ea_inode`).
- **`Open` does not replay the journal.** `FS.NeedsRecovery` says whether it might hold newer metadata, and `Recover` is for that (above).
- **Checksums are not verified** when reading.

## Development

`scripts/` regenerates the images in `assets/` that are not original; it needs e2fsprogs.

    go test -race ./...
    EXT4_EXTERNAL=1 go test -run External . # e2fsck and Linux on images made here, in Docker
    go test -run '^$' -fuzz FuzzImage -fuzztime 60s -fuzzminimizetime 10x . # and FuzzRecover
