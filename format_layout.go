package libxfs

// On-disk structure layout.
//
// Every field offset and structure size this package reads is named here, in
// one place, grouped by the structure it belongs to. Nothing outside this file
// should contain a bare numeric offset.
//
// This is not cosmetic. Every high-severity bug found in this parser so far was
// a wrong offset or size hiding as a literal in the middle of a function: the
// v5 directory header read eight bytes early, timestamps decoded with the wrong
// layout, and extent counters read from their pre-nrext64 positions. Naming the
// offsets next to the struct they describe makes the next one reviewable.
//
// Field names follow the kernel's (fs/xfs/libxfs/xfs_format.h,
// xfs_da_format.h) so a reader can check them against the specification.

// Superblock (xfs_dsb) field offsets.
const (
	sbOffsetMagic                 = 0
	sbOffsetBlockSize             = 4
	sbOffsetDataBlocks            = 8
	sbOffsetUUID                  = 32
	sbOffsetLogStart              = 48
	sbOffsetLogBlocks             = 96
	sbOffsetLogSectorSizeLog      = 193
	sbOffsetLogSectorSize         = 194
	sbOffsetLogStripeUnit         = 196
	sbOffsetRootInode             = 56
	sbOffsetRealtimeBitmapInode   = 64
	sbOffsetRealtimeSummaryInode  = 72
	sbOffsetAGBlocks              = 84
	sbOffsetAGCount               = 88
	sbOffsetVersionNumber         = 100
	sbOffsetSectorSize            = 102
	sbOffsetInodeSize             = 104
	sbOffsetInodesPerBlock        = 106
	sbOffsetFilesystemName        = 108
	sbOffsetInodesPerBlockLog     = 123
	sbOffsetAGBlocksLog           = 124
	sbOffsetInodeCount            = 128
	sbOffsetInodeFree             = 136
	sbOffsetUserQuotaInode        = 160
	sbOffsetGroupQuotaInode       = 168
	sbOffsetDirectoryBlockLog     = 192
	sbOffsetFeatureFlags2         = 200
	sbOffsetSecondaryFeatureFlags = 204
	sbOffsetSparseInodeAlignment  = 228
	sbOffsetProjectQuotaInode     = 232
	// sbOffsetMetaUUID is sb_meta_uuid, a v5-only field. When the meta-uuid
	// incompatible feature is set, this rather than sb_uuid is the value
	// stamped into every v5 metadata header, which lets a filesystem be
	// reassigned a new sb_uuid without rewriting all of its metadata.
	sbOffsetMetaUUID = 248

	sbFilesystemNameLength = 12

	// sbUUIDLength is the width of sb_uuid and sb_meta_uuid.
	sbUUIDLength = 16
)

// nullInodeNumber is NULLFSINO, which the superblock stores in an inode field
// that names nothing. Zero appears there too, on older filesystems.
const nullInodeNumber = ^uint64(0)

// Superblock sb_features2 bits.
//
// Only the lazy superblock counter bit is interpreted here, because it decides
// whether sb_icount and sb_ifree can be trusted: with lazy counting the kernel
// only pushes them to disk on a clean unmount, so on an image captured from a
// running or crashed system they are a stale hint rather than a fact. The
// authoritative per-allocation-group counters are agi_count and agi_freecount.
const sbFeatures2LazySuperblockCounters uint32 = 0x00000008

// Superblock version word (sb_versionnum) layout.
const (
	sbVersionMask      = 0x000f
	sbFeatureFlagsMask = 0xfff0

	sbFormatVersion4 = 4
	sbFormatVersion5 = 5
)

// Feature bits accepted in the superblock version word. Anything outside this
// set changes the layout in a way this parser does not model.
const sbSupportedFeatureFlags = uint16(0x0010 | 0x0020 | 0x0080 | 0x0400 |
	0x0800 | 0x1000 | 0x2000 | 0x4000 | 0x8000)

// Geometry limits enforced when validating a superblock.
const (
	minSectorSize = 512
	maxSectorSize = 16384

	maxDirectoryBlockLog     = 32
	minAllocationGroupBlocks = 5
	maxAllocationGroupLog    = 31
	maxRelativeInodeBits     = 32
	inodeAddressBits         = 32
)

// Allocation group inode header (xfs_agi) field offsets.
const (
	agiOffsetMagic              = 0
	agiOffsetVersion            = 4
	agiOffsetSequenceNumber     = 8
	agiOffsetLength             = 12
	agiOffsetCount              = 16
	agiOffsetInodeBtreeRoot     = 20
	agiOffsetInodeBtreeDepth    = 24
	agiOffsetFreeCount          = 28
	agiOffsetLastAllocatedChunk = 32
	agiOffsetLastDirectoryChunk = 36
	agiOffsetUnlinked           = 40

	// The free inode b-tree fields exist only on v5, past the end of the v4
	// structure: uuid(16) crc(4) pad32(4) lsn(8) then these.
	agiOffsetFreeBtreeRoot  = 328
	agiOffsetFreeBtreeDepth = 332
	agiOffsetInodeBtreeSize = 336
	agiOffsetFreeBtreeSize  = 340

	agiSizeV4 = 296
	agiSizeV5 = 512

	// agiUnlinkedBuckets is the width of the agi_unlinked hash table. Each
	// bucket heads a chain of inodes that were unlinked while still open,
	// threaded through di_next_unlinked in the inodes themselves.
	agiUnlinkedBuckets = 64

	// agiNullInode is the agi_unlinked / di_next_unlinked terminator. XFS uses
	// an all-ones relative inode number rather than zero, because zero is a
	// valid relative inode number.
	agiNullInode uint32 = 0xffffffff

	// agiSectorIndex is the sector within an allocation group that holds the
	// AGI: superblock, AGF, then AGI.
	agiSectorIndex = 2
)

// Inode (xfs_dinode) field offsets.
const (
	inodeOffsetMagic = 0
	inodeOffsetMode  = 2
	// inodeOffsetVersion holds di_version: 1 and 2 are the v4 layouts, 3 is v5.
	inodeOffsetVersion = 4
	inodeOffsetFormat  = 5
	// inodeOffsetLinkCountV1 is di_onlink, used only by version 1 inodes.
	inodeOffsetLinkCountV1 = 6
	inodeOffsetUserID      = 8
	inodeOffsetGroupID     = 12
	inodeOffsetLinkCount   = 16
	// inodeOffsetBigExtentCount is di_big_nextents, present only with the
	// nrext64 feature, which repurposes the v3 padding here.
	inodeOffsetBigExtentCount     = 24
	inodeOffsetAccessTime         = 32
	inodeOffsetModificationTime   = 40
	inodeOffsetChangeTime         = 48
	inodeOffsetSize               = 56
	inodeOffsetBlockCount         = 64
	inodeOffsetExtentSize         = 72
	inodeOffsetExtentCount        = 76
	inodeOffsetAttributeExtents   = 80
	inodeOffsetAttributeForkShift = 82
	inodeOffsetAttributeFormat    = 83
	// inodeOffsetGeneration is di_gen, the inode generation number. It is
	// incremented every time the inode slot is reused for a different file,
	// which is what makes reuse detectable: an inode number alone cannot
	// distinguish a modified file from a wholly different one that inherited
	// the slot. NFS filehandles rely on it for exactly this reason.
	//
	// It lives in the 96-byte core shared by every inode version, so unlike
	// di_crc or di_ino it needs no version gate.
	inodeOffsetGeneration = 92
	// inodeOffsetNextUnlinked is di_next_unlinked, which sits immediately after
	// the 96-byte inode core in every inode version. It holds the relative
	// inode number of the next entry on an AGI unlinked chain, or agiNullInode
	// at the end of one.
	inodeOffsetNextUnlinked = 96
	// inodeOffsetChecksum is di_crc, present only on v3 inodes. It covers the
	// whole inode, the literal area included.
	inodeOffsetChecksum     = 100
	inodeOffsetCreationTime = 144
	// inodeOffsetSelfInodeNumber is di_ino, present only on v3 inodes. An
	// inode recording its own number lets a block found by scanning prove it
	// is the inode it appears to be, rather than a stale copy elsewhere.
	inodeOffsetSelfInodeNumber = 152
)

// diskBlockSize is the XFS basic block: the unit the on-disk self-describing
// metadata headers count their own addresses in, independent of the filesystem
// block size.
const diskBlockSize = 512

// Inode header sizes. The fork area begins immediately after the header.
const (
	inodeHeaderSizeV2 = 100
	inodeHeaderSizeV3 = 176

	inodeVersion1 = 1
	inodeVersion2 = 2
	inodeVersion3 = 3

	// inodeAttributeForkShiftUnit is the multiplier applied to di_forkoff,
	// which records the attribute fork offset in eight-byte units.
	inodeAttributeForkShiftUnit = 8

	deviceIdentifierSize = 4
)

// Inode b-tree (xfs_inobt) record layout.
//
// The four bytes after ir_startino are a union whose shape depends on the
// sparse-inodes feature:
//
//	classic: ir_freecount(4)
//	sparse:  ir_holemask(2) ir_count(1) ir_freecount(1)
//
// Reading the sparse layout as a classic one yields a freecount in the
// millions, and loses the hole mask entirely — which matters because a sparse
// chunk describes fewer than 64 real inodes and the missing slots have no
// backing disk at all.
const (
	inobtRecordSize             = 16
	inobtRecordOffsetStartInode = 0
	inobtRecordOffsetFreeCount  = 4
	inobtRecordOffsetFreeMask   = 8

	// Sparse-inode variant of the bytes at inobtRecordOffsetFreeCount.
	inobtRecordOffsetHoleMask        = 4
	inobtRecordOffsetSparseCount     = 6
	inobtRecordOffsetSparseFreeCount = 7

	// inobtInodesPerChunk is the number of inodes described by one record.
	inobtInodesPerChunk = 64

	// inobtHoleMaskBits is the width of ir_holemask. Each bit covers
	// inobtInodesPerChunk/inobtHoleMaskBits consecutive inode slots, so a hole
	// is only ever recorded in units of four inodes.
	inobtHoleMaskBits      = 16
	inobtInodesPerHoleBit  = inobtInodesPerChunk / inobtHoleMaskBits
	inobtSparseRecordCount = uint8(inobtInodesPerChunk)

	inobtKeySize     = 4
	inobtPointerSize = 4
)

// Short-form b-tree block headers (xfs_btree_sblock / xfs_btree_lblock).
//
// The v5 variants add a CRC, block number, LSN, UUID and owner. Sizes differ
// by whether sibling pointers are 32 or 64 bits wide.
const (
	btreeHeaderSizeShortV4 = 16
	btreeHeaderSizeShortV5 = 56
	btreeHeaderSizeLongV4  = 24
	btreeHeaderSizeLongV5  = 72

	btreeOffsetMagic       = 0
	btreeOffsetLevel       = 4
	btreeOffsetRecordCount = 6

	// Sibling pointers. Short-form blocks hold 32-bit relative block numbers
	// here; the long form holds 64-bit ones and is not walked sideways.
	btreeOffsetShortLeftSibling  = 8
	btreeOffsetShortRightSibling = 12

	// v5-only self-describing fields in a short-form block. They let a block
	// prove it is the one that was asked for, rather than whatever happens to
	// live at that offset.
	btreeOffsetShortV5BlockNumber = 16
	btreeOffsetShortV5Owner       = 48

	btreePointerSizeShort = 4
	btreePointerSizeLong  = 8

	// btreeNullBlock terminates a short-form sibling chain.
	btreeNullBlock uint32 = 0xffffffff
)

// B-tree block magics.
const (
	btreeMagicLength   = 4
	inodeBtreeMagicV4  = "IABT"
	inodeBtreeMagicV5  = "IAB3"
	freeInodeMagicV4   = "FIBT"
	freeInodeMagicV5   = "FIB3"
	extentBtreeMagicV4 = "BMAP"
	extentBtreeMagicV5 = "BMA3"
)

// Extent record (xfs_bmbt_rec) bit layout.
//
// A record is two big-endian 64-bit words:
//
//	upper: flag(1) | logical block(54) | high bits of start block(9)
//	lower: low bits of start block(43) | block count(21)
const (
	extentRecordSize = 16

	extentBlockCountBits  = 21
	extentBlockCountMask  = (1 << extentBlockCountBits) - 1
	extentStartLowBits    = 43
	extentStartLowMask    = (uint64(1) << extentStartLowBits) - 1
	extentStartHighBits   = 9
	extentStartHighMask   = (uint64(1) << extentStartHighBits) - 1
	extentLogicalBlockPos = 9
	extentLogicalBits     = 54
	extentLogicalMask     = (uint64(1) << extentLogicalBits) - 1
	extentUnwrittenShift  = 63
)

// Extended attribute structures.
const (
	// Short-form attribute header: count(1) + padding(3).
	xattrShortFormHeaderSize  = 3
	xattrShortFormEntryHeader = 3

	// Attribute block headers. The v5 variants carry the CRC block info.
	xattrBlockHeaderSizeV4 = 32
	xattrBlockHeaderSizeV5 = 48

	xattrLeafEntrySize = 8
	xattrBranchKeySize = 8
)

// Attribute entry flags (XFS_ATTR_*).
const (
	xattrFlagLocal      uint8 = 0x01
	xattrFlagRoot       uint8 = 0x02
	xattrFlagSecure     uint8 = 0x04
	xattrFlagIncomplete uint8 = 0x80

	// xattrNamespaceMask isolates the namespace bits, discarding the local and
	// incomplete flags which describe storage rather than namespace.
	xattrNamespaceMask uint8 = 0x7e
)

// Extended attribute namespace names, as Linux presents them. Downstream tools
// match on these strings, so they are part of the library's contract.
const (
	XattrNamespaceUser     = "user"
	XattrNamespaceTrusted  = "trusted"
	XattrNamespaceSecurity = "security"
)

// File mode type bits (S_IFMT).
const fileModeTypeMask = 0xf000

// Attribute leaf/branch block magics and sizes not covered above.
const (
	xattrLeafMagicV4 uint16 = 0xfbee
	xattrLeafMagicV5 uint16 = 0x3bee

	// xattr leaf header follows the block info header.
	xattrLeafHeaderSizeV4 = 20
	xattrLeafHeaderSizeV5 = 24

	// xattrRemoteValueMagic heads a v5 remote attribute value block.
	xattrRemoteValueMagic = "XARM"
)

// namespaceSeparator joins an attribute namespace to its name, as Linux
// presents fully-qualified attribute names.
const namespaceSeparator = "."

// Severity levels reported in ReportAnomaly.Severity.
const (
	SeverityInfo    = "info"
	SeverityLow     = "low"
	SeverityMedium  = "medium"
	SeverityWarning = "warning"
	SeverityHigh    = "high"
	SeverityError   = "error"
)

// Inode type labels reported in InodeForensicReport.Type.
const (
	InodeTypeFile      = "file"
	InodeTypeDirectory = "directory"
)

// FilesystemTypeName is the filesystem label reported by VolumeIntegrityReport.
const FilesystemTypeName = "xfs"

// Short-form directory header (xfs_dir2_sf_hdr) layout.
//
// count(1) + i8count(1) + parent inode (4 or 8 bytes, chosen by i8count).
const (
	shortFormOffsetCount   = 0
	shortFormOffsetI8Count = 1
	shortFormOffsetParent  = 2

	shortFormInodeSize32 = 4
	shortFormInodeSize64 = 8

	shortFormHeaderSize32 = shortFormOffsetParent + shortFormInodeSize32
	shortFormHeaderSize64 = shortFormOffsetParent + shortFormInodeSize64
)

// Extent b-tree key/pointer pair size in an interior node.
const extentBtreeKeyPointerPairSize = 16

// Printable ASCII bounds used when judging whether carved bytes look like a
// filename.
const (
	printableASCIIMin = 0x20
	printableASCIIMax = 0x7e
)

// Superblock checksum (v5 only).
const (
	sbOffsetChecksum = 224
	checksumSize     = 4
)

// reportInitialCapacity presizes report slices and maps for a typical volume.
const reportInitialCapacity = 64
