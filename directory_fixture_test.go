package libxfs

import (
	"encoding/binary"
	"sort"
	"testing"
)

// Synthetic XFS image builder for directory tests.
//
// Existing tests poke absolute byte offsets by hand, which is why no v5
// directory fixture existed. This builder composes a superblock, AGI, inode
// b-tree and inodes so that a test can describe a directory rather than a
// byte layout.

const (
	fixtureBlockSize         = 4096
	fixtureInodeSize         = 256
	fixtureInodesPerBlock    = 16
	fixtureInodesPerBlockLog = 4
	fixtureAGBlocksLog       = 8
	fixtureAGBlocks          = 1 << fixtureAGBlocksLog

	fixtureRootInode  = 32
	fixtureFirstInode = 33

	// Inode accounting values, derived from the format rather than reused from
	// the parser: one inode b-tree record covers 64 inodes, agi_unlinked is a
	// 64 entry hash table, and NULLAGINO is all ones.
	fixtureInodesPerChunk  = 64
	fixtureUnlinkedBuckets = 64
	fixtureNullInode       = uint32(0xffffffff)
)

// Header sizes derived independently from the on-disk struct definitions in
// xfs_da_format.h.
//
// Fixtures must NOT reuse the parser's own constants. If both sides shared a
// value, a regression in the parser would be mirrored by the fixture and the
// test would keep passing against a broken parser.
const (
	// xfs_dir3_blk_hdr: magic(4) + crc(4) + blkno(8) + lsn(8) + uuid(16) + owner(8)
	fixtureDir3BlockHeaderSize = 4 + 4 + 8 + 8 + 16 + 8
	// xfs_dir3_data_hdr: xfs_dir3_blk_hdr + best_free[3] + pad(4)
	fixtureDir3DataHeaderSize = fixtureDir3BlockHeaderSize + 3*4 + 4
	// xfs_dir2_data_hdr: magic(4) + bestfree[3]
	fixtureDir2DataHeaderSize = 4 + 3*4
)

// fixtureEntryLength computes an entry's on-disk size independently of the
// parser: inumber(8) + namelen(1) + name + optional ftype(1) + tag(2), rounded
// up to an 8 byte boundary.
func fixtureEntryLength(nameLength int, hasFileType bool) int {
	length := 8 + 1 + nameLength + 2
	if hasFileType {
		length++
	}
	if remainder := length % 8; remainder != 0 {
		length += 8 - remainder
	}
	return length
}

type fixtureImage struct {
	data          []byte
	formatVersion uint8
	inodeVersion  uint8
	blockSize     uint32
	dirBlockSize  uint32
	// nextBlock is the next free filesystem block for payload allocation.
	// Blocks 0..7 are reserved for the superblock, AGI and inode area.
	nextBlock        uint64
	featuresIncompat uint32
	// lastLeafStartBlock records where the most recent addLeafDirectory placed
	// the leaf space, so a test can rewrite a leaf block after learning the
	// logical block numbers of its children.
	lastLeafStartBlock uint64
}

// leafBlockDiskOffset returns the byte offset of a leaf block written by the
// most recent addLeafDirectory call.
func (f *fixtureImage) leafBlockDiskOffset(index int) uint64 {
	blocksPerDirBlock := uint64(f.dirBlockSize) / uint64(f.blockSize)
	return (f.lastLeafStartBlock + uint64(index)*blocksPerDirBlock) * uint64(f.blockSize)
}

// newFixtureImage builds an empty image. dirBlockLog is log2 of the number of
// filesystem blocks per directory block (0 => directory block == fs block).
func newFixtureImage(formatVersion uint8, dirBlockLog uint8) *fixtureImage {
	image := &fixtureImage{
		data:          make([]byte, fixtureAGBlocks*fixtureBlockSize),
		formatVersion: formatVersion,
		blockSize:     fixtureBlockSize,
		dirBlockSize:  fixtureBlockSize << dirBlockLog,
		nextBlock:     8,
	}
	image.inodeVersion = 3
	if formatVersion == 4 {
		image.inodeVersion = 2
	}

	sb := image.data
	copy(sb[0:4], []byte("XFSB"))
	binary.BigEndian.PutUint32(sb[4:8], fixtureBlockSize)
	binary.BigEndian.PutUint64(sb[8:16], fixtureAGBlocks)
	binary.BigEndian.PutUint64(sb[48:56], 32)
	binary.BigEndian.PutUint64(sb[56:64], fixtureRootInode)
	binary.BigEndian.PutUint32(sb[84:88], fixtureAGBlocks)
	binary.BigEndian.PutUint32(sb[88:92], 1)
	binary.BigEndian.PutUint16(sb[100:102], 0x0010|uint16(formatVersion))
	binary.BigEndian.PutUint16(sb[102:104], 512)
	binary.BigEndian.PutUint16(sb[104:106], fixtureInodeSize)
	binary.BigEndian.PutUint16(sb[106:108], fixtureInodesPerBlock)
	copy(sb[108:120], []byte("FIXTURE"))
	sb[123] = fixtureInodesPerBlockLog
	sb[124] = fixtureAGBlocksLog
	sb[192] = dirBlockLog

	// sb_icount and sb_ifree, matching the single fully allocated inode chunk
	// the b-tree below describes.
	binary.BigEndian.PutUint64(sb[128:136], fixtureInodesPerChunk)
	binary.BigEndian.PutUint64(sb[136:144], 0)

	// AGI at sector 2, with the inode b-tree root at block 5.
	//
	// Offsets follow xfs_agi: seqno(8) length(12) count(16) root(20) level(24)
	// freecount(28) newino(32) dirino(36) unlinked(40).
	agi := 2 * 512
	copy(sb[agi:agi+4], []byte("XAGI"))
	binary.BigEndian.PutUint32(sb[agi+4:agi+8], 1)
	binary.BigEndian.PutUint32(sb[agi+8:agi+12], 0)
	binary.BigEndian.PutUint32(sb[agi+12:agi+16], fixtureAGBlocks)
	binary.BigEndian.PutUint32(sb[agi+16:agi+20], fixtureInodesPerChunk)
	binary.BigEndian.PutUint32(sb[agi+20:agi+24], 5)
	binary.BigEndian.PutUint32(sb[agi+24:agi+28], 1)
	binary.BigEndian.PutUint32(sb[agi+28:agi+32], 0)
	binary.BigEndian.PutUint32(sb[agi+32:agi+36], 0)

	// An empty unlinked bucket holds NULLAGINO, not zero. Leaving the array
	// zeroed would describe 64 chains that all start at the same inode.
	for bucket := 0; bucket < fixtureUnlinkedBuckets; bucket++ {
		at := agi + 40 + bucket*4
		binary.BigEndian.PutUint32(sb[at:at+4], fixtureNullInode)
	}

	// Inode b-tree root: one leaf record marking inodes [0, 64) allocated.
	btree := 5 * fixtureBlockSize
	recordOffset := btree + 56
	copy(sb[btree:btree+4], []byte("IAB3"))
	if formatVersion == 4 {
		copy(sb[btree:btree+4], []byte("IABT"))
		recordOffset = btree + 16
	}
	binary.BigEndian.PutUint16(sb[btree+4:btree+6], 0)
	binary.BigEndian.PutUint16(sb[btree+6:btree+8], 1)
	binary.BigEndian.PutUint32(sb[recordOffset:recordOffset+4], 0)
	binary.BigEndian.PutUint32(sb[recordOffset+4:recordOffset+8], 0)
	binary.BigEndian.PutUint64(sb[recordOffset+8:recordOffset+16], 0)

	return image
}

// setFeaturesIncompat sets the v5 sb_features_incompat word.
func (f *fixtureImage) setFeaturesIncompat(features uint32) {
	f.featuresIncompat = features
	binary.BigEndian.PutUint32(f.data[216:220], features)
}

func (f *fixtureImage) hasBigTime() bool {
	return f.featuresIncompat&FeatureIncompatBigTime != 0
}

func (f *fixtureImage) hasLargeExtentCounts() bool {
	return f.featuresIncompat&FeatureIncompatLargeExtentCounts != 0
}

// writeInodeTimestamps stamps all four inode timestamps, encoding them the way
// the image's feature flags say they should be stored.
func (f *fixtureImage) writeInodeTimestamps(inodeNumber uint64, unixNanos int64) {
	base := inodeNumber * fixtureInodeSize
	for _, offset := range []uint64{32, 40, 48, 144} {
		at := base + offset
		if f.hasBigTime() {
			// bigtime counts nanoseconds from 1901-12-13 20:45:52 UTC.
			raw := uint64(unixNanos/1_000_000_000+fixtureBigTimeEpochOffset)*1_000_000_000 +
				uint64(unixNanos%1_000_000_000)
			binary.BigEndian.PutUint64(f.data[at:at+8], raw)
			continue
		}
		binary.BigEndian.PutUint32(f.data[at:at+4], uint32(unixNanos/1_000_000_000))
		binary.BigEndian.PutUint32(f.data[at+4:at+8], uint32(unixNanos%1_000_000_000))
	}
}

// fixtureBigTimeEpochOffset is derived from the format definition rather than
// reused from the parser, so a regression in the parser cannot be mirrored by
// the fixture. It is -(int64)S32_MIN.
const fixtureBigTimeEpochOffset = int64(1) << 31

// hasFileType reports whether entries in this image carry an ftype byte.
func (f *fixtureImage) hasFileType() bool {
	return f.formatVersion == 5
}

func (f *fixtureImage) inodeHeaderSize() int {
	if f.inodeVersion == 3 {
		return 176
	}
	return 100
}

// allocateBlocks reserves count contiguous filesystem blocks.
func (f *fixtureImage) allocateBlocks(count uint64) uint64 {
	start := f.nextBlock
	f.nextBlock += count
	if f.nextBlock*uint64(f.blockSize) > uint64(len(f.data)) {
		panic("fixture image out of space")
	}
	return start
}

func (f *fixtureImage) writeAt(offset uint64, data []byte) {
	copy(f.data[offset:offset+uint64(len(data))], data)
}

// writeInode writes a minimal inode header.
func (f *fixtureImage) writeInode(inodeNumber uint64, mode uint16, forkType uint8, size uint64, extentCount uint32) uint64 {
	offset := inodeNumber * fixtureInodeSize
	buf := f.data

	copy(buf[offset:offset+2], []byte("IN"))
	binary.BigEndian.PutUint16(buf[offset+2:offset+4], mode)
	buf[offset+4] = f.inodeVersion
	buf[offset+5] = forkType
	binary.BigEndian.PutUint32(buf[offset+8:offset+12], 1000)
	binary.BigEndian.PutUint32(buf[offset+12:offset+16], 1000)
	binary.BigEndian.PutUint32(buf[offset+16:offset+20], 2)
	binary.BigEndian.PutUint64(buf[offset+56:offset+64], size)
	if f.hasLargeExtentCounts() {
		// nrext64 moves the data fork count to a 64-bit field at offset 24 and
		// widens the attribute fork count to 32 bits at offset 76.
		binary.BigEndian.PutUint64(buf[offset+24:offset+32], uint64(extentCount))
		binary.BigEndian.PutUint32(buf[offset+76:offset+80], 0)
	} else {
		binary.BigEndian.PutUint32(buf[offset+76:offset+80], extentCount)
		binary.BigEndian.PutUint16(buf[offset+80:offset+82], 0)
	}
	buf[offset+82] = 0
	buf[offset+83] = 0

	// di_next_unlinked sits immediately after the 96 byte core. An inode that
	// is not on an unlinked chain holds the NULLAGINO terminator here, and
	// leaving it zero would make every inode look like a chain member.
	binary.BigEndian.PutUint32(buf[offset+96:offset+100], fixtureNullInode)

	// v3 inodes record their own number at di_ino, which is what lets an inode
	// recovered by scanning prove it is not a stale copy of another.
	if f.inodeVersion == 3 {
		binary.BigEndian.PutUint64(buf[offset+152:offset+160], inodeNumber)
	}

	return offset + uint64(f.inodeHeaderSize())
}

// addShortFormDirectory writes an inline short-form directory inode.
func (f *fixtureImage) addShortFormDirectory(inodeNumber uint64, parentInode uint64, entries []fixtureEntry) {
	payload := []byte{byte(len(entries)), 0}
	parent := make([]byte, 4)
	binary.BigEndian.PutUint32(parent, uint32(parentInode))
	payload = append(payload, parent...)

	for _, entry := range entries {
		payload = append(payload, byte(len(entry.name)), 0, 0)
		payload = append(payload, entry.name...)
		if f.hasFileType() {
			payload = append(payload, entry.fileType)
		}
		child := make([]byte, 4)
		binary.BigEndian.PutUint32(child, uint32(entry.inodeNumber))
		payload = append(payload, child...)
	}

	forkOffset := f.writeInode(inodeNumber, FileTypeDirectory|0755, ForkTypeInlineData, uint64(len(payload)), 0)
	f.writeAt(forkOffset, payload)
}

// addBlockDirectory writes a directory inode backed by the supplied directory
// blocks, laid out contiguously starting at a freshly allocated block.
func (f *fixtureImage) addBlockDirectory(inodeNumber uint64, blocks [][]byte) {
	blocksPerDirBlock := uint64(f.dirBlockSize) / uint64(f.blockSize)
	totalBlocks := uint64(len(blocks)) * blocksPerDirBlock
	startBlock := f.allocateBlocks(totalBlocks)

	for i, block := range blocks {
		offset := (startBlock + uint64(i)*blocksPerDirBlock) * uint64(f.blockSize)
		f.writeAt(offset, block)
	}

	size := uint64(len(blocks)) * uint64(f.dirBlockSize)
	forkOffset := f.writeInode(inodeNumber, FileTypeDirectory|0755, ForkTypeExtents, size, 1)
	extent := encodeExtent(0, startBlock, uint32(totalBlocks), false)
	f.writeAt(forkOffset, extent[:])
}

// addMappedDirectory writes a directory whose blocks sit at chosen directory
// block indexes, each at freshly allocated physical blocks and mapped by its
// own extent. It returns the first physical block of each index.
//
// An index left out of blocks is mapped by nothing, which is what XFS leaves
// when it frees a directory data block. addBlockDirectory cannot express that:
// it maps every block it is given, so a block of zeros passed to it is a
// mapped block that happens to hold zeros.
func (f *fixtureImage) addMappedDirectory(inodeNumber uint64, size uint64, blocks map[uint64][]byte) map[uint64]uint64 {
	blocksPerDirBlock := uint64(f.dirBlockSize) / uint64(f.blockSize)

	indexes := make([]uint64, 0, len(blocks))
	for index := range blocks {
		indexes = append(indexes, index)
	}
	sort.Slice(indexes, func(i, j int) bool { return indexes[i] < indexes[j] })

	placed := make(map[uint64]uint64, len(indexes))
	forkOffset := f.writeInode(inodeNumber, FileTypeDirectory|0755, ForkTypeExtents, size, uint32(len(indexes)))
	for position, index := range indexes {
		start := f.allocateBlocks(blocksPerDirBlock)
		f.writeAt(start*uint64(f.blockSize), blocks[index])
		extent := encodeExtent(index*blocksPerDirBlock, start, uint32(blocksPerDirBlock), false)
		f.writeAt(forkOffset+uint64(position)*uint64(len(extent)), extent[:])
		placed[index] = start
	}
	return placed
}

// addBtreeDirectory writes a directory whose data fork is an extent b-tree
// rather than an inline extent list.
//
// The inode holds a bmbt root pointing at one BMA3/BMAP node block, which in
// turn holds the extent mapping the directory's data blocks. This is the
// layout XFS uses once a directory outgrows the inode's extent list.
func (f *fixtureImage) addBtreeDirectory(inodeNumber uint64, blocks [][]byte) {
	blocksPerDirBlock := uint64(f.dirBlockSize) / uint64(f.blockSize)
	totalBlocks := uint64(len(blocks)) * blocksPerDirBlock

	dataStart := f.allocateBlocks(totalBlocks)
	for i, block := range blocks {
		offset := (dataStart + uint64(i)*blocksPerDirBlock) * uint64(f.blockSize)
		f.writeAt(offset, block)
	}

	nodeBlock := f.allocateBlocks(1)
	nodeOffset := nodeBlock * uint64(f.blockSize)

	signature := "BMA3"
	nodeHeaderSize := uint64(72)
	if f.formatVersion == 4 {
		signature = "BMAP"
		nodeHeaderSize = 24
	}
	f.writeAt(nodeOffset, []byte(signature))
	binary.BigEndian.PutUint16(f.data[nodeOffset+4:nodeOffset+6], 0) // leaf level
	binary.BigEndian.PutUint16(f.data[nodeOffset+6:nodeOffset+8], 1) // one record

	extent := encodeExtent(0, dataStart, uint32(totalBlocks), false)
	f.writeAt(nodeOffset+nodeHeaderSize, extent[:])

	size := uint64(len(blocks)) * uint64(f.dirBlockSize)
	forkOffset := f.writeInode(inodeNumber, FileTypeDirectory|0755, ForkTypeBtree, size, 1)

	// bmbt root: level 1, one key/pointer pair. The pointer array follows the
	// key array, which is sized from the whole remaining fork space.
	forkSize := uint64(fixtureInodeSize) - uint64(f.inodeHeaderSize())
	binary.BigEndian.PutUint16(f.data[forkOffset:forkOffset+2], 1)
	binary.BigEndian.PutUint16(f.data[forkOffset+2:forkOffset+4], 1)
	pointerOffset := forkOffset + 4 + (forkSize-4)/16*8
	binary.BigEndian.PutUint64(f.data[pointerOffset:pointerOffset+8], nodeBlock)
}

// fixtureHashName is xfs_da_hashname, implemented independently of the parser
// so that a regression in the parser's hash cannot be mirrored by the fixture.
func fixtureHashName(name string) uint32 {
	rol := func(value uint32, count uint) uint32 {
		return value<<count | value>>(32-count)
	}
	var hash uint32
	bytes := []byte(name)
	i := 0
	for ; len(bytes)-i >= 4; i += 4 {
		hash = uint32(bytes[i])<<21 ^ uint32(bytes[i+1])<<14 ^
			uint32(bytes[i+2])<<7 ^ uint32(bytes[i+3]) ^ rol(hash, 28)
	}
	switch len(bytes) - i {
	case 3:
		return uint32(bytes[i])<<14 ^ uint32(bytes[i+1])<<7 ^ uint32(bytes[i+2]) ^ rol(hash, 21)
	case 2:
		return uint32(bytes[i])<<7 ^ uint32(bytes[i+1]) ^ rol(hash, 14)
	case 1:
		return uint32(bytes[i]) ^ rol(hash, 7)
	}
	return hash
}

// fixtureLeafEntry is one hash-index entry to place in a leaf block.
type fixtureLeafEntry struct {
	hash uint32
	// address is the entry's byte offset in the data space divided by 8.
	address uint32
}

// buildDirectoryLeafBlock lays out a leaf block holding a hash index.
//
// Header layout, derived independently of the parser: v4 leaf headers are
// xfs_da_blkinfo(12) + count(2) + stale(2); v5 add the CRC block info, giving
// da3_blkinfo(56) + count(2) + stale(2) + pad(4).
func (f *fixtureImage) buildDirectoryLeafBlock(entries []fixtureLeafEntry, leafN bool) []byte {
	block := make([]byte, f.dirBlockSize)

	headerSize := 16
	// count and stale follow the block info header. On v5 the header ends with
	// four bytes of padding after them, so they cannot be placed by counting
	// back from the end of the header.
	countOffset := 12
	magic := uint16(0xd2f1) // XFS_DIR2_LEAF1_MAGIC
	if leafN {
		magic = 0xd2ff // XFS_DIR2_LEAFN_MAGIC
	}
	if f.formatVersion == 5 {
		headerSize = 64
		countOffset = 56
		magic = 0x3df1 // XFS_DIR3_LEAF1_MAGIC
		if leafN {
			magic = 0x3dff // XFS_DIR3_LEAFN_MAGIC
		}
	}

	binary.BigEndian.PutUint16(block[8:10], magic)
	binary.BigEndian.PutUint16(block[countOffset:countOffset+2], uint16(len(entries)))
	binary.BigEndian.PutUint16(block[countOffset+2:countOffset+4], 0) // stale

	for i, entry := range entries {
		offset := headerSize + i*8
		binary.BigEndian.PutUint32(block[offset:offset+4], entry.hash)
		binary.BigEndian.PutUint32(block[offset+4:offset+8], entry.address)
	}
	return block
}

// buildDirectoryNodeBlock lays out an interior da node block pointing at
// children, which are logical filesystem-block numbers within the directory.
func (f *fixtureImage) buildDirectoryNodeBlock(children []uint32, level uint16) []byte {
	block := make([]byte, f.dirBlockSize)

	headerSize := 16
	magic := uint16(0xfebe) // XFS_DA_NODE_MAGIC
	if f.formatVersion == 5 {
		headerSize = 64
		magic = 0x3ebe // XFS_DA3_NODE_MAGIC
	}

	binary.BigEndian.PutUint16(block[8:10], magic)
	countOffset := 12
	if f.formatVersion == 5 {
		countOffset = 56
	}
	binary.BigEndian.PutUint16(block[countOffset:countOffset+2], uint16(len(children)))
	binary.BigEndian.PutUint16(block[countOffset+2:countOffset+4], level)

	for i, child := range children {
		offset := headerSize + i*8
		binary.BigEndian.PutUint32(block[offset:offset+4], 0) // hashval
		binary.BigEndian.PutUint32(block[offset+4:offset+8], child)
	}
	return block
}

// fixtureLeafSpaceFirstBlock is the logical filesystem-block number at which
// the directory leaf space begins: 32 GiB / blocksize.
func (f *fixtureImage) leafSpaceFirstBlock() uint64 {
	return (uint64(1) << 35) / uint64(f.blockSize)
}

// addLeafDirectory writes a directory with both a data region and a hash index
// in the leaf space at 32 GiB, mapped by a second extent.
//
// leafBlocks are placed consecutively from the leaf-space origin. Their logical
// block numbers, which node entries reference, are returned.
func (f *fixtureImage) addLeafDirectory(inodeNumber uint64, dataBlocks [][]byte, leafBlocks [][]byte) []uint32 {
	blocksPerDirBlock := uint64(f.dirBlockSize) / uint64(f.blockSize)

	dataBlockCount := uint64(len(dataBlocks)) * blocksPerDirBlock
	dataStart := f.allocateBlocks(dataBlockCount)
	for i, block := range dataBlocks {
		offset := (dataStart + uint64(i)*blocksPerDirBlock) * uint64(f.blockSize)
		f.writeAt(offset, block)
	}

	leafBlockCount := uint64(len(leafBlocks)) * blocksPerDirBlock
	leafStart := f.allocateBlocks(leafBlockCount)
	f.lastLeafStartBlock = leafStart
	logicalNumbers := make([]uint32, 0, len(leafBlocks))
	for i, block := range leafBlocks {
		offset := (leafStart + uint64(i)*blocksPerDirBlock) * uint64(f.blockSize)
		f.writeAt(offset, block)
		logicalNumbers = append(logicalNumbers,
			uint32(f.leafSpaceFirstBlock()+uint64(i)*blocksPerDirBlock))
	}

	// di_size covers the data space only; the leaf space sits above it.
	size := uint64(len(dataBlocks)) * uint64(f.dirBlockSize)
	forkOffset := f.writeInode(inodeNumber, FileTypeDirectory|0755, ForkTypeExtents, size, 2)

	dataExtent := encodeExtent(0, dataStart, uint32(dataBlockCount), false)
	f.writeAt(forkOffset, dataExtent[:])
	leafExtent := encodeExtent(f.leafSpaceFirstBlock(), leafStart, uint32(leafBlockCount), false)
	f.writeAt(forkOffset+16, leafExtent[:])

	return logicalNumbers
}

// leafSpaceDirBlock is the directory-block index at which the leaf space
// begins, which is where addMappedDirectory places a block given that index.
func (f *fixtureImage) leafSpaceDirBlock() uint64 {
	return (uint64(1) << 35) / uint64(f.dirBlockSize)
}

// leafIndexForBlocks builds the hash index of data blocks holding entries at
// the given directory-block indexes, laid out as buildDirectoryBlock lays them
// out. Every name is indexed, "." and ".." included, as XFS indexes them, and
// the result is in hash order.
func (f *fixtureImage) leafIndexForBlocks(blocks map[uint64][]fixtureEntry) []fixtureLeafEntry {
	headerSize := fixtureDir3DataHeaderSize
	if f.formatVersion == 4 {
		headerSize = fixtureDir2DataHeaderSize
	}

	var index []fixtureLeafEntry
	for blockIndex, entries := range blocks {
		offset := blockIndex*uint64(f.dirBlockSize) + uint64(headerSize)
		for _, entry := range entries {
			index = append(index, fixtureLeafEntry{hash: fixtureHashName(entry.name), address: uint32(offset / 8)})
			offset += uint64(fixtureEntryLength(len(entry.name), f.hasFileType()))
		}
	}
	sort.Slice(index, func(i, j int) bool {
		if index[i].hash != index[j].hash {
			return index[i].hash < index[j].hash
		}
		return index[i].address < index[j].address
	})
	return index
}

// addIndexedDirectory writes a leaf-format directory: data blocks holding
// entries at chosen directory-block indexes, placed as addMappedDirectory
// places them, and a leaf block at the start of the leaf space indexing every
// name. An index left out of blocks is a hole, which the index agrees holds
// nothing, as it does once XFS frees a data block. It returns the first
// physical block of each index, the leaf block's included.
func (f *fixtureImage) addIndexedDirectory(inodeNumber uint64, size uint64, blocks map[uint64][]fixtureEntry) map[uint64]uint64 {
	built := make(map[uint64][]byte, len(blocks)+1)
	for index, entries := range blocks {
		built[index] = f.buildDirectoryBlock(f.directoryDataMagic(), entries)
	}
	built[f.leafSpaceDirBlock()] = f.buildDirectoryLeafBlock(f.leafIndexForBlocks(blocks), false)
	return f.addMappedDirectory(inodeNumber, size, built)
}

// setAttributeExtentCount writes the attribute fork extent count at whichever
// offset the image's feature flags dictate.
func (f *fixtureImage) setAttributeExtentCount(inodeNumber uint64, count uint32) {
	offset := inodeNumber * fixtureInodeSize
	if f.hasLargeExtentCounts() {
		binary.BigEndian.PutUint32(f.data[offset+76:offset+80], count)
		return
	}
	binary.BigEndian.PutUint16(f.data[offset+80:offset+82], uint16(count))
}

// setInodeSize overrides a directory inode's recorded size, for testing how
// the walker reacts to an implausible or unaligned di_size.
func (f *fixtureImage) setInodeSize(inodeNumber uint64, size uint64) {
	offset := inodeNumber * fixtureInodeSize
	binary.BigEndian.PutUint64(f.data[offset+56:offset+64], size)
}

// setUUIDs stamps sb_uuid and sb_meta_uuid. Offsets come from xfs_dsb rather
// than from the parser's own constants.
func (f *fixtureImage) setUUIDs(uuid, metaUUID [16]byte) {
	copy(f.data[32:48], uuid[:])
	copy(f.data[248:264], metaUUID[:])
}

// setInodeGeneration stamps di_gen, which sits between di_flags and
// di_next_unlinked in the 96 byte inode core.
func (f *fixtureImage) setInodeGeneration(inodeNumber uint64, generation uint32) {
	offset := inodeNumber * fixtureInodeSize
	binary.BigEndian.PutUint32(f.data[offset+92:offset+96], generation)
}

// fixtureExtent describes one data fork extent for addExtentFile.
type fixtureExtent struct {
	logicalBlock  uint64
	physicalBlock uint64
	blockCount    uint32
	sparse        bool
}

// addExtentFile writes a regular file inode whose data fork is an extent list.
//
// The blocks themselves are not allocated or filled; the point is the mapping,
// which is what the byte-range API reports on.
func (f *fixtureImage) addExtentFile(inodeNumber uint64, size uint64, extents []fixtureExtent) {
	forkOffset := f.writeInode(inodeNumber, FileTypeRegularFile|0644, ForkTypeExtents, size, uint32(len(extents)))
	for i, extent := range extents {
		record := encodeExtent(extent.logicalBlock, extent.physicalBlock, extent.blockCount, extent.sparse)
		f.writeAt(forkOffset+uint64(i)*16, record[:])
	}
}

func (f *fixtureImage) open(t *testing.T) *Volume {
	t.Helper()
	volume, err := Open(&mockReaderAt{data: f.data})
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	return volume
}

type fixtureEntry struct {
	name        string
	inodeNumber uint64
	fileType    uint8
}

// directoryDataMagic returns the data-block magic for this image.
func (f *fixtureImage) directoryDataMagic() string {
	if f.formatVersion == 5 {
		return dirDataMagicV5
	}
	return dirDataMagicV4
}

// directoryBlockMagic returns the block-format magic for this image.
func (f *fixtureImage) directoryBlockMagic() string {
	if f.formatVersion == 5 {
		return dirBlockMagicV5
	}
	return dirBlockMagicV4
}

// buildDirectoryBlock lays out one directory block containing entries, with
// all remaining space marked as a single free run.
func (f *fixtureImage) buildDirectoryBlock(magic string, entries []fixtureEntry) []byte {
	block := make([]byte, f.dirBlockSize)
	copy(block[0:4], magic)

	headerSize := fixtureDir2DataHeaderSize
	if magic == dirDataMagicV5 || magic == dirBlockMagicV5 {
		headerSize = fixtureDir3DataHeaderSize
	}

	entriesEnd := len(block)
	if magic == dirBlockMagicV4 || magic == dirBlockMagicV5 {
		// Block format keeps a leaf array and an 8 byte tail at the end.
		entriesEnd = len(block) - 8 - len(entries)*8
		binary.BigEndian.PutUint32(block[len(block)-8:len(block)-4], uint32(len(entries)))
		binary.BigEndian.PutUint32(block[len(block)-4:], 0)
	}

	offset := headerSize
	for _, entry := range entries {
		recordLength := fixtureEntryLength(len(entry.name), f.hasFileType())
		if offset+recordLength > entriesEnd {
			panic("fixture directory block overflow")
		}
		binary.BigEndian.PutUint64(block[offset:offset+8], entry.inodeNumber)
		block[offset+8] = byte(len(entry.name))
		copy(block[offset+9:], entry.name)
		if f.hasFileType() {
			block[offset+9+len(entry.name)] = entry.fileType
		}
		binary.BigEndian.PutUint16(block[offset+recordLength-2:offset+recordLength], uint16(offset))
		offset += recordLength
	}

	f.markFreeRun(block, offset, entriesEnd)
	return block
}

// markFreeRun writes an xfs_dir2_data_unused run covering [start, end).
func (f *fixtureImage) markFreeRun(block []byte, start, end int) {
	length := end - start
	if length < 4 {
		return
	}
	binary.BigEndian.PutUint16(block[start:start+2], 0xffff)
	binary.BigEndian.PutUint16(block[start+2:start+4], uint16(length))
	if length >= 6 {
		binary.BigEndian.PutUint16(block[end-2:end], uint16(start))
	}
}

// dotEntries returns the "." and ".." entries that head a real directory's
// first data block.
func dotEntries(self, parent uint64) []fixtureEntry {
	return []fixtureEntry{
		{name: ".", inodeNumber: self, fileType: DirEntryFileTypeDirectory},
		{name: "..", inodeNumber: parent, fileType: DirEntryFileTypeDirectory},
	}
}

// namedEntries generates count entries named prefix0..prefixN.
func namedEntries(prefix string, count int, firstInode uint64) []fixtureEntry {
	entries := make([]fixtureEntry, 0, count)
	for i := 0; i < count; i++ {
		entries = append(entries, fixtureEntry{
			name:        prefix + itoa(i),
			inodeNumber: firstInode + uint64(i),
			fileType:    DirEntryFileTypeRegularFile,
		})
	}
	return entries
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	digits := ""
	for value > 0 {
		digits = string(rune('0'+value%10)) + digits
		value /= 10
	}
	return digits
}

// entryNames extracts names for order-sensitive assertions.
func entryNames(entries []DirectoryEntry) []string {
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name)
	}
	return names
}
