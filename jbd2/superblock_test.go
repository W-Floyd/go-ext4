package jbd2

import (
	"fmt"
	"io"
	"os"
	"testing"
)

func panicIf(err error) {
	if err != nil {
		panic(err)
	}
}

// openJournal reads the journal inode of assets/journal.ext4, which debugfs says
// is blocks 57, 60-73 and 395-1403.
func openJournal() (*os.File, io.Reader, error) {
	f, err := os.Open("assets/journal.ext4")
	if err != nil {
		return nil, nil, err
	}
	blocks := func(first, count int64) io.Reader { return io.NewSectionReader(f, first<<10, count<<10) }
	return f, io.MultiReader(blocks(57, 1), blocks(60, 14), blocks(395, 1009)), nil
}

func TestNewJournalSuperblock_NextBlock(t *testing.T) {
	f, ir, err := openJournal()
	panicIf(err)
	defer f.Close()

	jsb, err := NewJournalSuperblock(ir)
	panicIf(err)

	// Check first block.

	jb, err := jsb.NextBlock(ir)
	panicIf(err)

	if jb.Type() != BtDescriptor {
		t.Fatalf("Expected descriptor for first block.")
	} else if jb.String() != "DescriptorBlock<TAGS=(1) DATA-LENGTH=(1024)>" {
		t.Fatalf("Descriptor not correct in first block: [%s]", jb.String())
	}

	jdb := jb.(*JournalDescriptorBlock)

	if len(jdb.Tags) != 1 {
		t.Fatalf("exactly one tag was not found: (%d)", len(jdb.Tags))
	}

	tag := jdb.Tags[0]

	if tag.String() != "JournalBlockTag32<TBLOCKNR=(74) TCHECKSUM=(0) TFLAGS=(8) UUID=[00000000000000000000000000000000]>" {
		t.Fatalf("descriptor tag not as expected: [%s]", tag.String())
	}

	// Check second block.

	jb, err = jsb.NextBlock(ir)
	panicIf(err)

	if jb.Type() != BtBlockCommitRecord {
		t.Fatalf("Expected commit-block for second block.")
	} else if jb.String() != "CommitBlock<HChksumType=(0) HChksumSize=(0) CommitTime=[2018-09-18 03:34:36.58801818 +0000 UTC]>" {
		t.Fatalf("commit-block not correct in second block: [%s]", jb.String())
	}

	// Check third block.

	jb, err = jsb.NextBlock(ir)
	panicIf(err)

	if jb.Type() != BtDescriptor {
		t.Fatalf("Expected descriptor for third block.")
	} else if jb.String() != "DescriptorBlock<TAGS=(6) DATA-LENGTH=(1024)>" {
		t.Fatalf("Descriptor not correct in third block: [%s]", jb.String())
	}

	// Check that there are no more blocks.

	_, err = jsb.NextBlock(ir)
	if err == nil {
		t.Fatalf("expected EOF for no more journal blocks")
	} else if err != io.EOF {
		panic(err)
	}
}

func ExampleJournalSuperblock_NextBlock_blocks() {
	f, ir, err := openJournal()
	panicIf(err)
	defer f.Close()

	jsb, err := NewJournalSuperblock(ir)
	panicIf(err)

	for {
		jb, err := jsb.NextBlock(ir)
		if err != nil {
			if err == io.EOF {
				break
			}

			panic(err)
		}

		fmt.Printf("%s\n", jb)
	}

	// Output:
	//
	// DescriptorBlock<TAGS=(1) DATA-LENGTH=(1024)>
	// CommitBlock<HChksumType=(0) HChksumSize=(0) CommitTime=[2018-09-18 03:34:36.58801818 +0000 UTC]>
	// DescriptorBlock<TAGS=(6) DATA-LENGTH=(1024)>
}

func ExampleJournalSuperblock_NextBlock_descriptors() {
	f, ir, err := openJournal()
	panicIf(err)
	defer f.Close()

	jsb, err := NewJournalSuperblock(ir)
	panicIf(err)

	for {
		jb, err := jsb.NextBlock(ir)
		if err != nil {
			if err == io.EOF {
				break
			}

			panic(err)
		}

		if jb.Type() != BtDescriptor {
			continue
		}

		jdb := jb.(*JournalDescriptorBlock)
		jdb.Dump()
	}

	// Output:
	//
	// DescriptorBlock<TAGS=(1) DATA-LENGTH=(1024)>
	//
	//   TAG(0): JournalBlockTag32<TBLOCKNR=(74) TCHECKSUM=(0) TFLAGS=(8) UUID=[00000000000000000000000000000000]>
	//
	// DescriptorBlock<TAGS=(6) DATA-LENGTH=(1024)>
	//
	//   TAG(0): JournalBlockTag32<TBLOCKNR=(58) TCHECKSUM=(0) TFLAGS=(0) UUID=[00000000000000000000000000000000]>
	//   TAG(1): JournalBlockTag32<TBLOCKNR=(2) TCHECKSUM=(0) TFLAGS=(2) UUID=[00000000000000000000000000000000]>
	//   TAG(2): JournalBlockTag32<TBLOCKNR=(75) TCHECKSUM=(0) TFLAGS=(2) UUID=[00000000000000000000000000000000]>
	//   TAG(3): JournalBlockTag32<TBLOCKNR=(74) TCHECKSUM=(0) TFLAGS=(2) UUID=[00000000000000000000000000000000]>
	//   TAG(4): JournalBlockTag32<TBLOCKNR=(44) TCHECKSUM=(0) TFLAGS=(2) UUID=[00000000000000000000000000000000]>
	//   TAG(5): JournalBlockTag32<TBLOCKNR=(43) TCHECKSUM=(0) TFLAGS=(10) UUID=[00000000000000000000000000000000]>
}
