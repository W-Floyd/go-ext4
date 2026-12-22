package ext4

import (
	"io"

	"github.com/dsoprea/go-logging"
)

type BlockGroupDescriptorList struct {
	sb   *Superblock
	bgds []*BlockGroupDescriptor
}

// NewBlockGroupDescriptorListWithReadSeeker returns a
// `BlockGroupDescriptorsList`, which has all block-group-descriptors in a big
// slice. flex_bg doesn't move the descriptors, only the bitmaps and inode
// tables they point to; meta_bg does.
func NewBlockGroupDescriptorListWithReadSeeker(rs io.ReadSeeker, sb *Superblock) (bgdl *BlockGroupDescriptorList, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	// QUESTION(dustin): This whole group is replicated/backed-up along with the superblock?

	descriptorSize := sb.blockGroupDescriptorSize()
	if descriptorSize < 32 || descriptorSize > int(sb.BlockSize()) {
		log.Panicf("group-descriptor size not valid: (%d)", descriptorSize)
	}

	perBlock := uint64(int(sb.BlockSize()) / descriptorSize)
	blockGroupsCount := sb.BlockGroupCount()

	if sb.HasIncompatibleFeature(SbFeatureIncompatMetaBg) &&
		uint64(sb.Data().SFirstMetaBg) > (blockGroupsCount+perBlock-1)/perBlock {
		log.Panicf("first meta block-group not valid: (%d)", sb.Data().SFirstMetaBg)
	}

	// The count is unchecked, so nothing is allocated from it: one past the end
	// of the image ends in a read error. It isn't compared with the image's
	// size, as a truncated image can still have all its descriptors.
	bgds := make([]*BlockGroupDescriptor, 0)

	for i := uint64(0); i < blockGroupsCount; i++ {
		if i%perBlock == 0 {
			offset := sb.blockGroupDescriptorBlock(i/perBlock) * uint64(sb.BlockSize())

			_, err = rs.Seek(int64(offset), io.SeekStart)
			log.PanicIf(err)
		}

		bgd, err := NewBlockGroupDescriptorWithReader(rs, sb)
		log.PanicIf(err)

		bgds = append(bgds, bgd)
	}

	bgdl = &BlockGroupDescriptorList{
		sb:   sb,
		bgds: bgds,
	}

	return bgdl, nil
}

func (bgdl *BlockGroupDescriptorList) GetWithAbsoluteInode(n int) (bgd *BlockGroupDescriptor, err error) {
	defer func() {
		if state := recover(); state != nil {
			err = log.Wrap(state.(error))
		}
	}()

	blockGroupNumber := bgdl.sb.BlockGroupNumberWithAbsoluteInodeNumber(n)
	return bgdl.bgds[blockGroupNumber], nil
}
