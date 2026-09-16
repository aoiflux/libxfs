package libxfs

import (
	"fmt"
	"sort"
	"time"
)

type Superblock struct {
	BlockSize      uint32
	NumberOfBlocks uint64

	// JournalBlockNumber is sb_logstart, the filesystem block the log begins
	// at. It is zero when the log lives on a separate device, in which case
	// nothing in this image describes its contents.
	//
	// It is an XFS filesystem block number like any other, so resolve it with
	// [Volume.FileSystemBlockOffset] rather than by scaling it.
	JournalBlockNumber uint64
	// JournalBlockCount is sb_logblocks, the log's length in filesystem blocks.
	// Together with JournalBlockNumber it bounds the region the log occupies.
	JournalBlockCount uint32
	// JournalSectorSize is sb_logsectsize, the sector size of the log device.
	// It is zero on a filesystem whose log shares the data device's sector
	// size; use [Superblock.LogSectorSize], which resolves that.
	JournalSectorSize uint16
	// JournalStripeUnit is sb_logsunit, the alignment log writes are padded to
	// in bytes. It is zero or one when writes are not aligned.
	JournalStripeUnit uint32

	RootDirectoryInodeNumber uint64
	AllocationGroupSize      uint32
	NumberOfAllocationGroups uint32
	FormatVersion            uint8
	FeatureFlags             uint16
	SectorSize               uint16
	InodeSize                uint16
	DirectoryBlockSize       uint32
	VolumeLabel              [12]byte
	SecondaryFeatureFlags    uint32

	// UUID is sb_uuid, the canonical identifier of this filesystem. It is
	// present on v4 and v5 alike and is what confirms that two captures
	// describe the same volume.
	//
	// MetaUUID is sb_meta_uuid, a v5-only field that is zero unless the
	// meta-uuid feature is set. Prefer [Superblock.MetadataUUID], which
	// returns whichever of the two v5 metadata headers are actually stamped
	// with.
	UUID                    [sbUUIDLength]byte
	MetaUUID                [sbUUIDLength]byte
	RelativeBlockNumberBits uint8
	RelativeInodeNumberBits uint8

	// v5-only feature words. These are zero on v4 filesystems, which do not
	// have the fields at all.
	FeaturesCompat         uint32
	FeaturesReadOnlyCompat uint32
	FeaturesIncompat       uint32
	FeaturesLogIncompat    uint32

	// Icount is sb_icount: the number of inode slots the filesystem has
	// allocated, counted in chunks rather than individually. Ifree is sb_ifree,
	// how many of those slots are unused. The difference is the number of
	// inodes actually in use.
	//
	// Both are lazily maintained when LazySuperblockCounters reports true,
	// which is the default on any filesystem this parser is likely to meet.
	// The kernel then only writes them out on a clean unmount, so on an image
	// captured from a running or crashed system they are a hint, not a fact.
	// [Volume.AllocationGroupInodeInfo] carries the authoritative per-group
	// counters.
	Icount uint64
	Ifree  uint64

	// FeatureFlags2 is sb_features2. FeatureFlags2Backup is sb_bad_features2,
	// the duplicate the kernel keeps to work around a historical alignment bug.
	// They are normally identical; a difference means one of the two writes was
	// lost and is worth reporting.
	FeatureFlags2       uint32
	FeatureFlags2Backup uint32

	// SparseInodeAlignment is sb_spino_align, the sparse-inode allocation
	// granularity in filesystem blocks. It is zero unless the sparse-inodes
	// feature is enabled.
	SparseInodeAlignment uint32

	// Inodes the filesystem allocates for its own use. They are counted in
	// Icount and are perfectly real, but nothing in the directory tree ever
	// refers to them, so anything reconciling a directory walk against the
	// allocated set has to account for them separately or report them as
	// orphans. Each is zero or NULLFSINO when the filesystem has no such inode.
	RealtimeBitmapInodeNumber  uint64
	RealtimeSummaryInodeNumber uint64
	UserQuotaInodeNumber       uint64
	GroupQuotaInodeNumber      uint64
	ProjectQuotaInodeNumber    uint64
}

// MetadataInodeNumbers returns the inodes the filesystem allocated for itself,
// in ascending order and with absent ones omitted.
//
// These exist and are allocated, but no directory entry names them, which makes
// them the standing exception to "allocated but unreachable means deleted".
func (s Superblock) MetadataInodeNumbers() []uint64 {
	candidates := [...]uint64{
		s.RealtimeBitmapInodeNumber,
		s.RealtimeSummaryInodeNumber,
		s.UserQuotaInodeNumber,
		s.GroupQuotaInodeNumber,
		s.ProjectQuotaInodeNumber,
	}

	seen := make(map[uint64]bool, len(candidates))
	numbers := make([]uint64, 0, len(candidates))
	for _, inodeNumber := range candidates {
		if inodeNumber == 0 || inodeNumber == nullInodeNumber || seen[inodeNumber] {
			continue
		}
		seen[inodeNumber] = true
		numbers = append(numbers, inodeNumber)
	}

	sort.Slice(numbers, func(i, j int) bool { return numbers[i] < numbers[j] })
	return numbers
}

// HasFeatureIncompat reports whether an incompatible feature bit is set.
func (s Superblock) HasFeatureIncompat(feature uint32) bool {
	return s.FeaturesIncompat&feature != 0
}

// HasFeatureReadOnlyCompat reports whether a read-only compatible feature bit
// is set. It is always false on a v4 filesystem, which has no such word.
func (s Superblock) HasFeatureReadOnlyCompat(feature uint32) bool {
	return s.FeaturesReadOnlyCompat&feature != 0
}

// HasReflink reports whether this filesystem may share data extents between
// files.
//
// It matters to anything that maps a block back to the file that owns it: with
// reflink enabled a block can belong to more than one file at once, so "the
// file at this offset" is not necessarily a single answer.
func (s Superblock) HasReflink() bool {
	return s.HasFeatureReadOnlyCompat(FeatureReadOnlyCompatReflink)
}

// HasFreeInodeBtree reports whether the filesystem keeps a free-inode b-tree.
func (s Superblock) HasFreeInodeBtree() bool {
	return s.HasFeatureReadOnlyCompat(FeatureReadOnlyCompatFreeInodeBtree)
}

// HasReverseMapping reports whether the filesystem keeps a reverse-mapping
// b-tree, the structure that maps a block back to its owner.
func (s Superblock) HasReverseMapping() bool {
	return s.HasFeatureReadOnlyCompat(FeatureReadOnlyCompatRmapBtree)
}

// HasBigTimestamps reports whether inode timestamps use the 64-bit "bigtime"
// encoding rather than the legacy 32-bit seconds/nanoseconds pair.
func (s Superblock) HasBigTimestamps() bool {
	return s.HasFeatureIncompat(FeatureIncompatBigTime)
}

// HasLargeExtentCounts reports whether inodes use the 64-bit extent counters
// introduced by the nrext64 feature.
func (s Superblock) HasLargeExtentCounts() bool {
	return s.HasFeatureIncompat(FeatureIncompatLargeExtentCounts)
}

// HasSparseInodes reports whether inode chunks may be sparsely allocated. It
// changes the inode b-tree record layout: see [InodeChunk].
func (s Superblock) HasSparseInodes() bool {
	return s.HasFeatureIncompat(FeatureIncompatSparseInodes)
}

// HasMetaUUID reports whether v5 metadata headers are stamped with sb_meta_uuid
// rather than sb_uuid. It is always false on a v4 filesystem, which has no
// sb_meta_uuid at all.
func (s Superblock) HasMetaUUID() bool {
	return s.HasFeatureIncompat(FeatureIncompatMetaUUID)
}

// MetadataUUID returns the UUID that this filesystem's v5 metadata headers
// carry: sb_meta_uuid when the meta-uuid feature is set, and sb_uuid otherwise.
//
// Use [Superblock.UUID] to identify the volume and this to validate metadata.
// They are the same value on most filesystems and deliberately differ on one
// whose sb_uuid was reassigned after it was made.
func (s Superblock) MetadataUUID() [sbUUIDLength]byte {
	if s.HasMetaUUID() {
		return s.MetaUUID
	}
	return s.UUID
}

// UUIDString formats sb_uuid in the usual 8-4-4-4-12 hexadecimal form.
//
// It returns the empty string for an all-zero UUID, which is what a v4 image
// made by a tool that never set one looks like, so that an absent identifier is
// not reported as the zero identifier.
func (s Superblock) UUIDString() string {
	return formatUUID(s.UUID)
}

// MetadataUUIDString formats [Superblock.MetadataUUID].
func (s Superblock) MetadataUUIDString() string {
	return formatUUID(s.MetadataUUID())
}

// formatUUID renders a raw 16-byte UUID, or "" when it is all zeros.
func formatUUID(uuid [sbUUIDLength]byte) string {
	if uuid == ([sbUUIDLength]byte{}) {
		return ""
	}
	return fmt.Sprintf("%x-%x-%x-%x-%x",
		uuid[0:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:16])
}

// HasLogFeatureIncompat reports whether an incompatible log feature bit is set.
//
// A log carrying one this parser does not know is framed in a way it cannot
// read, so [Volume.LogRecords] refuses it rather than decoding it into
// plausible nonsense.
func (s Superblock) HasLogFeatureIncompat(feature uint32) bool {
	return s.FeaturesLogIncompat&feature != 0
}

// HasInternalLog reports whether the log lives on this volume rather than on a
// separate device. Only an internal log can be read from an image.
func (s Superblock) HasInternalLog() bool {
	return s.JournalBlockNumber != 0 && s.JournalBlockCount != 0
}

// LogSectorSize returns the sector size the log is written in.
//
// sb_logsectsize is zero on a filesystem whose log shares the data device's
// sector size, which is every filesystem with an internal log, so this falls
// back to sb_sectsize rather than returning a zero a caller would have to
// interpret.
func (s Superblock) LogSectorSize() uint16 {
	if s.JournalSectorSize != 0 {
		return s.JournalSectorSize
	}
	return s.SectorSize
}

// LazySuperblockCounters reports whether Icount and Ifree are lazily
// maintained, and therefore only accurate as of the last clean unmount.
func (s Superblock) LazySuperblockCounters() bool {
	return s.FeatureFlags2&sbFeatures2LazySuperblockCounters != 0
}

// AllocatedInodes returns the number of inodes in use: sb_icount minus
// sb_ifree.
//
// "Allocated" here means an inode that exists and is owned by something, which
// is the sense a caller counting recoverable objects wants. It is not
// sb_icount, which counts allocated inode *slots* including the free ones.
//
// The result is zero rather than a wrapped value when Ifree exceeds Icount,
// which can only happen on an image whose counters are damaged or stale. Use
// [Superblock.LazySuperblockCounters] to tell whether these numbers are
// trustworthy at all, and reconcile against the per-allocation-group counters
// before relying on them.
func (s Superblock) AllocatedInodes() uint64 {
	if s.Ifree > s.Icount {
		return 0
	}
	return s.Icount - s.Ifree
}

// NeedsRepair reports whether the filesystem was marked as requiring repair.
// Such an image was left in an inconsistent state and its metadata should be
// treated with suspicion.
func (s Superblock) NeedsRepair() bool {
	return s.HasFeatureIncompat(FeatureIncompatNeedsRepair)
}

// InodeInformation is one allocation group's inode header (xfs_agi).
//
// Unlike the superblock counters, Count and FreeCount are updated
// transactionally with every inode allocation, so they are the authoritative
// answer to how many inodes an allocation group holds.
type InodeInformation struct {
	FormatVersion       uint32
	InodeBtreeRootBlock uint32
	InodeBtreeDepth     uint32
	LastAllocatedChunk  uint32

	// SequenceNumber is agi_seqno, this group's own index. Length is
	// agi_length, its size in filesystem blocks.
	SequenceNumber uint32
	Length         uint32

	// Count is agi_count, the number of inode slots allocated in this group,
	// and FreeCount is agi_freecount, how many of them are unused.
	Count     uint32
	FreeCount uint32

	// LastDirectoryChunk is agi_dirino.
	LastDirectoryChunk uint32

	// UnlinkedBuckets is agi_unlinked: 64 chain heads, each a relative inode
	// number or agiNullInode for an empty bucket. A non-empty bucket names an
	// inode that was unlinked while a process still had it open, which is
	// direct on-disk evidence of a deleted-but-recoverable file. The chains are
	// threaded through di_next_unlinked in the inodes themselves.
	//
	// A cleanly unmounted filesystem has no unlinked inodes left: the kernel
	// processes the chains as part of unmounting. A populated list is therefore
	// a sign the image was captured from a live or crashed system.
	UnlinkedBuckets [agiUnlinkedBuckets]uint32

	// FreeInodeBtreeRootBlock and FreeInodeBtreeDepth locate the free inode
	// b-tree (finobt). Both are zero on v4 filesystems and on v5 filesystems
	// without the finobt feature.
	FreeInodeBtreeRootBlock uint32
	FreeInodeBtreeDepth     uint32

	// InodeBtreeBlocks and FreeInodeBtreeBlocks are agi_iblocks and
	// agi_fblocks, the block counts of the two trees. v5 only.
	InodeBtreeBlocks     uint32
	FreeInodeBtreeBlocks uint32
}

// HasFreeInodeBtree reports whether this allocation group carries a finobt that
// can be walked as an independent check on the inode b-tree.
func (i InodeInformation) HasFreeInodeBtree() bool {
	return i.FreeInodeBtreeRootBlock != 0 && i.FreeInodeBtreeDepth != 0
}

// HasUnlinkedInodes reports whether any unlinked chain in this allocation group
// is non-empty.
func (i InodeInformation) HasUnlinkedInodes() bool {
	for _, head := range i.UnlinkedBuckets {
		if head != agiNullInode {
			return true
		}
	}
	return false
}

// AllocatedInodes returns the number of inodes in use in this allocation group.
func (i InodeInformation) AllocatedInodes() uint32 {
	if i.FreeCount > i.Count {
		return 0
	}
	return i.Count - i.FreeCount
}

type Inode struct {
	FormatVersion uint8
	FileMode      uint16
	ForkType      uint8

	OwnerID       uint32
	GroupID       uint32
	NumberOfLinks uint32

	AccessTimeNS       int64
	ModificationTimeNS int64
	InodeChangeTimeNS  int64
	CreationTimeNS     int64

	Size uint64
	// NumberOfDataExtents is the data fork extent count, saturated to 32 bits.
	// On filesystems with the nrext64 feature the on-disk counter is 64 bits
	// wide; prefer DataExtentCount, which cannot overflow.
	NumberOfDataExtents uint32
	// NumberOfAttributesExtent is the attribute fork extent count, saturated
	// to 16 bits. Prefer AttributeExtentCount.
	NumberOfAttributesExtent uint16
	// DataExtentCount is the full-width data fork extent count.
	DataExtentCount uint64
	// AttributeExtentCount is the full-width attribute fork extent count.
	AttributeExtentCount uint32
	// HasBigTimestamps records whether this inode's timestamps were decoded
	// using the 64-bit bigtime encoding.
	HasBigTimestamps   bool
	AttributesForkType uint8
	DeviceIdentifier   uint32

	// Generation is di_gen, which XFS increments every time this inode slot is
	// reused for a different file. Two captures showing the same inode number
	// with different generations are looking at two different files, not at one
	// file that changed, which is the distinction an inode number alone cannot
	// make.
	Generation uint32

	DataForkOffset       uint16
	DataForkSize         uint16
	AttributesForkOffset uint16
	AttributesForkSize   uint16

	InlineData  []byte
	DataExtents []Extent

	InlineAttributesData []byte
	AttributesExtents    []Extent
	Raw                  []byte
}

type Extent struct {
	LogicalBlockNumber  uint64
	PhysicalBlockNumber uint64
	NumberOfBlocks      uint32
	RangeFlags          uint32
}

type ExtendedAttribute struct {
	Name      string
	Namespace string
	Value     []byte
	Flags     uint8
}

type DirectoryEntry struct {
	Name        string
	InodeNumber uint64
	// FileType is the XFS directory entry file type (DirEntryFileType*).
	// It is DirEntryFileTypeUnknown on filesystems without the ftype feature.
	FileType uint8
	// Generation is the target inode's di_gen, and is zero unless whoever
	// produced this entry opened that inode. [Volume.Walk] fills it, because it
	// opens every inode it visits anyway; [Volume.ListDirectoryEntries] and the
	// other listing calls leave it zero, because an XFS directory entry records
	// only a name, an inode number and a file type, so resolving the generation
	// would turn a single-block read into one inode read per entry.
	//
	// Zero is also a legal generation, so do not read it as "unresolved"
	// without knowing which call produced the entry.
	Generation uint32
}

// RecoveryConfidence labels how much trust a recovered directory record
// deserves. It is a string alias so that existing comparisons against plain
// string literals keep compiling.
type RecoveryConfidence = string

// Confidence levels applied to DirectoryRecord.Confidence.
const (
	ConfidenceLow    RecoveryConfidence = "low"
	ConfidenceMedium RecoveryConfidence = "medium"
	ConfidenceHigh   RecoveryConfidence = "high"
)

// DirectoryRecordKind distinguishes how a record was obtained. Confidence
// alone is not a safe gate: an active entry and a carved candidate can both be
// ConfidenceHigh. Switch on Kind, or use IsVerified/IsProbabilistic.
type DirectoryRecordKind = string

const (
	// RecordKindActive is an entry parsed from intact directory framing.
	RecordKindActive DirectoryRecordKind = "active"
	// RecordKindFreeSlot is an unused-space run. It marks reclaimed space and
	// carries no recovered name or inode number.
	RecordKindFreeSlot DirectoryRecordKind = "free_slot"
	// RecordKindCarved is a probabilistic candidate recovered from free space
	// by pattern matching. It may be stale, partial, or entirely spurious.
	RecordKindCarved DirectoryRecordKind = "carved"
)

// Evidence codes reported in DirectoryRecord.ConfidenceReasons.
const (
	ReasonIntactFraming    = "intact_framing"
	ReasonTagMatchesOffset = "tag_matches_offset"
	ReasonNamePrintable    = "name_printable"
	ReasonAlignedOffset    = "aligned_offset"
	ReasonFileTypeValid    = "ftype_valid"
	ReasonInodeAllocated   = "inode_allocated"
	ReasonInodeUnallocated = "inode_unallocated"
	// ReasonInodeUnaddressable marks a recovered inode number that cannot
	// address anything on this volume — strong evidence of a false match.
	ReasonInodeUnaddressable = "inode_unaddressable"
	ReasonInFreeSlot         = "in_free_slot"
)

// DirectoryRecord represents an active or deleted slot recovered from
// directory data structures.
type DirectoryRecord struct {
	Name         string
	InodeNumber  uint64
	IsDeleted    bool
	Offset       uint16
	RecordLength uint16
	IsCarved     bool
	Confidence   RecoveryConfidence

	// Kind describes how this record was obtained. Prefer it over the
	// IsDeleted/IsCarved pair when gating downstream decisions.
	Kind DirectoryRecordKind
	// FileType is the XFS directory entry file type (DirEntryFileType*).
	FileType uint8
	// BlockIndex is the directory-block index this record was found in.
	BlockIndex uint64
	// LogicalOffset is the absolute byte offset of the record within the
	// directory data stream. Offset is only meaningful within its block.
	//
	// Neither is a position on the medium, so neither carries
	// [Options.BaseOffset]. To locate a record on disk, take the directory
	// inode's runs from [Volume.DataRuns] and find the one whose
	// [ByteRange.FileOffset] covers LogicalOffset.
	LogicalOffset uint64
	// ConfidenceReasons lists the evidence codes behind Confidence.
	ConfidenceReasons []string
}

// IsVerified reports whether the record was parsed from intact directory
// framing and can be treated as fact.
func (r DirectoryRecord) IsVerified() bool {
	return r.Kind == RecordKindActive || (r.Kind == "" && !r.IsCarved && !r.IsDeleted)
}

// IsProbabilistic reports whether the record was carved heuristically and must
// be presented as a candidate rather than as fact.
func (r DirectoryRecord) IsProbabilistic() bool {
	return r.IsCarved
}

// FragmentationReport summarizes how a file's data is laid out across extents.
type FragmentationReport struct {
	InodeNumber                uint64
	Size                       uint64
	DataExtentCount            int
	AllocatedExtentCount       int
	SparseExtentCount          int
	PhysicalFragmentRuns       int
	HasLogicalHoles            bool
	HasPhysicalFragmentation   bool
	HasAnyFragmentationOrHoles bool
}

func (i *Inode) IsDirectory() bool {
	return (i.FileMode & 0xf000) == FileTypeDirectory
}

func (i *Inode) AccessTime() time.Time {
	return time.Unix(0, i.AccessTimeNS).UTC()
}

func (i *Inode) ModificationTime() time.Time {
	return time.Unix(0, i.ModificationTimeNS).UTC()
}

func (i *Inode) InodeChangeTime() time.Time {
	return time.Unix(0, i.InodeChangeTimeNS).UTC()
}

func (i *Inode) CreationTime() time.Time {
	if i.CreationTimeNS == 0 {
		return time.Time{}
	}
	return time.Unix(0, i.CreationTimeNS).UTC()
}
