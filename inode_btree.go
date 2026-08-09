package libxfs

// Enumeration of every inode the filesystem has allocated, taken from the
// per-allocation-group inode b-tree rather than from the directory tree.
//
// # Why this exists
//
// Walking directories answers "what can be reached from the root", which is
// not the same question as "what exists". An inode that was unlinked while a
// process still had it open, or whose parent directory entry was lost to
// damage, is fully allocated and fully readable but appears in no directory.
// Those are precisely the inodes a forensic examiner is looking for, and a
// tree walk cannot see them.
//
// The inode b-tree (inobt) is the filesystem's own record of which inodes
// exist. One record describes a chunk of 64 consecutive inode slots and says
// which are free, so walking every record in every allocation group yields the
// complete allocated set, independent of reachability.
//
// # Sparse inodes
//
// With the sparse-inodes feature a chunk need not have all 64 slots backed by
// disk, and the record layout changes to carry a hole mask. Decoding a sparse
// record as a classic one loses the mask entirely and would emit inode numbers
// for slots that have no backing storage at all. Both layouts are handled here,
// selected by the superblock feature bit, and [Volume.OpenInode] shares the
// same decoder so that lookup and enumeration cannot disagree.

import (
	"context"
	"fmt"
	"math/bits"
)

// AllocatedInodeSource labels how a set of allocated inodes was determined.
type AllocatedInodeSource = string

const (
	// InodeSourceInodeBtree is the allocation group's inode b-tree: the
	// filesystem's own authoritative record of which inodes exist. Treat its
	// output as fact.
	InodeSourceInodeBtree AllocatedInodeSource = "inode_btree"
	// InodeSourceChunkScan is a linear sweep of the allocation group looking
	// for inode chunk magics, used only where the b-tree could not be walked.
	// It is best effort: it can miss chunks whose first inode is damaged, and
	// it can report stale inodes left in reclaimed space.
	InodeSourceChunkScan AllocatedInodeSource = "chunk_scan"
	// InodeSourceMixed means some allocation groups were read from the b-tree
	// and others from a fallback scan. Per-group sources are in
	// InodeEnumeration.PerAllocationGroup.
	InodeSourceMixed AllocatedInodeSource = "mixed"
)

// InodeChunk is one inode b-tree record: a run of 64 consecutive inode slots
// and their allocation state.
//
// Slots are addressed 0..63 relative to StartInode. A slot is one of three
// things, and the distinction matters: allocated (an inode exists and is in
// use), free (backed by disk, currently unused, and its previous contents may
// still be readable), or a hole (no disk behind it at all, possible only with
// the sparse-inodes feature).
type InodeChunk struct {
	// AllocationGroup is the group this record was read from.
	AllocationGroup uint32
	// StartInode is the absolute inode number of slot 0. RelativeStartInode is
	// ir_startino, the same value relative to the allocation group.
	StartInode         uint64
	RelativeStartInode uint32

	// HoleMask is ir_holemask. Each of its 16 bits covers four consecutive
	// slots, and a set bit means those four are not backed by disk. It is zero
	// on filesystems without the sparse-inodes feature.
	HoleMask uint16
	// Count is ir_count, the number of slots that are backed by disk. It is 64
	// unless the chunk is sparse.
	Count uint8
	// FreeCount is ir_freecount, how many backed slots are unused.
	FreeCount uint32
	// FreeMask is ir_free. A set bit means that slot is free; note the
	// inversion, which is the opposite of what "free mask" suggests to most
	// readers.
	FreeMask uint64
}

// IsHole reports whether a slot has no backing disk.
func (c InodeChunk) IsHole(slot int) bool {
	if slot < 0 || slot >= inobtInodesPerChunk {
		return true
	}
	return c.HoleMask&(1<<uint(slot/inobtInodesPerHoleBit)) != 0
}

// IsFree reports whether a slot is backed by disk but holds no live inode.
//
// A free slot is not empty space: unless the chunk was only just allocated, it
// holds the remains of whatever inode used to live there.
func (c InodeChunk) IsFree(slot int) bool {
	if slot < 0 || slot >= inobtInodesPerChunk {
		return false
	}
	if c.IsHole(slot) {
		return false
	}
	return c.FreeMask&(uint64(1)<<uint(slot)) != 0
}

// IsAllocated reports whether a slot holds a live inode.
func (c InodeChunk) IsAllocated(slot int) bool {
	if slot < 0 || slot >= inobtInodesPerChunk {
		return false
	}
	return !c.IsHole(slot) && !c.IsFree(slot)
}

// InodeNumber returns the absolute inode number of a slot, without regard to
// whether it is allocated.
func (c InodeChunk) InodeNumber(slot int) uint64 {
	return c.StartInode + uint64(slot)
}

// AllocatedInodes appends the absolute inode number of every allocated slot to
// dst, in ascending order, and returns the extended slice.
//
// Appending to a caller-owned slice keeps enumeration of a large filesystem
// from allocating once per chunk.
func (c InodeChunk) AllocatedInodes(dst []uint64) []uint64 {
	for slot := 0; slot < inobtInodesPerChunk; slot++ {
		if c.IsAllocated(slot) {
			dst = append(dst, c.InodeNumber(slot))
		}
	}
	return dst
}

// AllocatedCount returns how many slots in this chunk hold a live inode.
func (c InodeChunk) AllocatedCount() int {
	return bits.OnesCount64(c.allocationMask() &^ c.FreeMask)
}

// allocationMask returns a bit per slot that is backed by disk, which is the
// complement of the hole mask expanded to slot granularity.
func (c InodeChunk) allocationMask() uint64 {
	if c.HoleMask == 0 {
		return ^uint64(0)
	}
	var mask uint64
	for bit := 0; bit < inobtHoleMaskBits; bit++ {
		if c.HoleMask&(1<<uint(bit)) != 0 {
			continue
		}
		for slot := 0; slot < inobtInodesPerHoleBit; slot++ {
			mask |= uint64(1) << uint(bit*inobtInodesPerHoleBit+slot)
		}
	}
	return mask
}

// parseInodeChunkRecord decodes one inode b-tree record.
//
// sparse selects between the two layouts of the four bytes after ir_startino.
// It comes from the superblock feature bit rather than from anything in the
// record, because there is nothing in the record that distinguishes them.
func parseInodeChunkRecord(data []byte, offset int, sparse bool) (InodeChunk, bool) {
	startInode, ok := readUint32BE(data, offset+inobtRecordOffsetStartInode)
	if !ok {
		return InodeChunk{}, false
	}
	freeMask, ok := readUint64BE(data, offset+inobtRecordOffsetFreeMask)
	if !ok {
		return InodeChunk{}, false
	}

	chunk := InodeChunk{
		RelativeStartInode: startInode,
		FreeMask:           freeMask,
		Count:              inobtSparseRecordCount,
	}

	if !sparse {
		freeCount, ok := readUint32BE(data, offset+inobtRecordOffsetFreeCount)
		if !ok {
			return InodeChunk{}, false
		}
		chunk.FreeCount = freeCount
		return chunk, true
	}

	holeMask, ok := readUint16BE(data, offset+inobtRecordOffsetHoleMask)
	if !ok {
		return InodeChunk{}, false
	}
	countByte, ok := readBytes(data, offset+inobtRecordOffsetSparseCount, 1)
	if !ok {
		return InodeChunk{}, false
	}
	freeCountByte, ok := readBytes(data, offset+inobtRecordOffsetSparseFreeCount, 1)
	if !ok {
		return InodeChunk{}, false
	}

	chunk.HoleMask = holeMask
	chunk.Count = countByte[0]
	chunk.FreeCount = uint32(freeCountByte[0])
	return chunk, true
}

// checkInodeChunkRecord applies the consistency rules the kernel's own inobt
// verifier applies, and returns a description of the first violation.
//
// The strongest of these is the last: the number of free bits that fall on
// slots backed by disk must equal ir_freecount. Two independently maintained
// fields agreeing is good evidence the record is intact; their disagreement is
// good evidence it is not.
func checkInodeChunkRecord(chunk InodeChunk) string {
	if chunk.Count < inobtInodesPerHoleBit || chunk.Count > inobtInodesPerChunk {
		return fmt.Sprintf("ir_count %d out of range", chunk.Count)
	}
	if chunk.FreeCount > inobtInodesPerChunk {
		return fmt.Sprintf("ir_freecount %d out of range", chunk.FreeCount)
	}
	if chunk.RelativeStartInode%inobtInodesPerHoleBit != 0 {
		return fmt.Sprintf("ir_startino %d is not chunk aligned", chunk.RelativeStartInode)
	}

	allocationMask := chunk.allocationMask()
	if backed := bits.OnesCount64(allocationMask); backed != int(chunk.Count) {
		return fmt.Sprintf("ir_count %d disagrees with ir_holemask 0x%04x, which backs %d slots",
			chunk.Count, chunk.HoleMask, backed)
	}
	if realFree := bits.OnesCount64(chunk.FreeMask & allocationMask); realFree != int(chunk.FreeCount) {
		return fmt.Sprintf("ir_freecount %d disagrees with ir_free 0x%016x, which marks %d backed slots free",
			chunk.FreeCount, chunk.FreeMask, realFree)
	}
	return ""
}

// InodeEnumerationOptions controls how the allocated inode set is gathered.
type InodeEnumerationOptions struct {
	// BestEffort keeps going when an allocation group's inode b-tree cannot be
	// walked: the group falls back to a linear chunk scan and an anomaly is
	// recorded. The zero value fails the whole enumeration instead, which is
	// the right default for a caller that intends to reconcile counts.
	BestEffort bool
	// IncludeChunks retains every decoded chunk record in the result. Off by
	// default because a large filesystem has a great many of them.
	IncludeChunks bool
	// MaxInodes caps how many inode numbers are collected, setting Truncated
	// when it bites. Zero is unlimited. It bounds memory, not work: the walk
	// still visits every group so that the counts stay meaningful.
	MaxInodes int
	// VerifyFreeInodeBtree additionally walks the free inode b-tree and checks
	// that it agrees with the inode b-tree about which inodes are free. The two
	// trees are maintained separately, so a disagreement is a strong signal of
	// damage or tampering. v5 filesystems with the finobt feature only.
	VerifyFreeInodeBtree bool
}

// AllocationGroupInodeCounts is what one allocation group was found to hold,
// beside what its AGI header claims it holds.
type AllocationGroupInodeCounts struct {
	AllocationGroup uint32               `json:"allocation_group"`
	Source          AllocatedInodeSource `json:"source"`

	// Chunks, BackedSlots, Allocated and Free are derived by walking.
	Chunks      int    `json:"chunks"`
	BackedSlots uint64 `json:"backed_slots"`
	Allocated   uint64 `json:"allocated"`
	Free        uint64 `json:"free"`

	// AGICount and AGIFreeCount are what agi_count and agi_freecount say. They
	// are maintained transactionally by the kernel and are the standard this
	// walk is measured against.
	AGICount     uint32 `json:"agi_count"`
	AGIFreeCount uint32 `json:"agi_free_count"`

	// Balanced records whether the walk and the AGI agree on both numbers.
	Balanced bool `json:"balanced"`
}

// InodeEnumeration is the result of enumerating allocated inodes.
type InodeEnumeration struct {
	// Source is InodeSourceInodeBtree when every allocation group was read
	// from its b-tree. Anything else means part of the answer is best effort
	// and must be presented as such.
	Source AllocatedInodeSource `json:"source"`

	// Inodes holds every allocated inode number in ascending order. It is
	// populated by EnumerateAllocatedInodes and left empty by WalkInodeChunks,
	// which streams instead.
	Inodes []uint64 `json:"inodes,omitempty"`
	// Chunks holds the decoded records, when IncludeChunks asked for them.
	Chunks []InodeChunk `json:"chunks,omitempty"`

	PerAllocationGroup []AllocationGroupInodeCounts `json:"per_allocation_group"`

	// AllocatedCount, FreeCount and BackedSlotCount total the per-group
	// figures. AllocatedCount is the number to compare against the superblock's
	// AllocatedInodes.
	AllocatedCount  uint64 `json:"allocated_count"`
	FreeCount       uint64 `json:"free_count"`
	BackedSlotCount uint64 `json:"backed_slot_count"`

	// Truncated reports that MaxInodes cut the collected set short. Counts
	// remain complete; Inodes does not.
	Truncated bool `json:"truncated"`

	// Balanced reports that every allocation group's walk agreed with its AGI
	// header, and that no group needed a fallback scan. When it is false, the
	// enumeration is evidence rather than proof, and Anomalies says why.
	Balanced bool `json:"balanced"`

	Anomalies []ReportAnomaly `json:"anomalies,omitempty"`
}

// EnumerateAllocatedInodes returns every inode the filesystem has allocated,
// whether or not any directory refers to it.
//
// This is the authoritative answer to what a volume contains. Comparing it
// against a directory walk is what turns "here is what we found" into "here is
// what we found, and here is the evidence that nothing else exists" — see
// [Volume.InodeCompletenessReport], which does exactly that.
//
// The returned inode numbers are ascending and unique. On a filesystem with
// many millions of inodes, prefer [Volume.WalkInodeChunks], which streams.
func (v *Volume) EnumerateAllocatedInodes(ctx context.Context, options InodeEnumerationOptions) (InodeEnumeration, error) {
	collected := make([]uint64, 0, reportInitialCapacity)
	capped := false

	result, err := v.WalkInodeChunks(ctx, options, func(chunk InodeChunk) error {
		if capped {
			return nil
		}
		collected = chunk.AllocatedInodes(collected)
		if options.MaxInodes > 0 && len(collected) >= options.MaxInodes {
			collected = collected[:options.MaxInodes]
			capped = true
		}
		return nil
	})
	if err != nil {
		return result, err
	}

	result.Inodes = collected
	if capped {
		result.Truncated = true
		result.Anomalies = append(result.Anomalies, ReportAnomaly{
			Code:     "INODE_ENUMERATION_TRUNCATED",
			Severity: SeverityLow,
			Message: fmt.Sprintf("collected inode numbers capped at %d; counts are complete but the set is not",
				options.MaxInodes),
		})
	}
	return result, nil
}

// WalkInodeChunks calls fn for every inode b-tree record on the volume, in
// allocation group then inode number order.
//
// It is the streaming form of [Volume.EnumerateAllocatedInodes]: nothing is
// retained between calls, so a filesystem with hundreds of millions of inodes
// costs a bounded amount of memory. Returning an error from fn stops the walk
// and returns that error, with the partially populated result.
//
// The returned InodeEnumeration carries the counts and anomalies but an empty
// Inodes, since the caller has already seen every record.
func (v *Volume) WalkInodeChunks(ctx context.Context, options InodeEnumerationOptions,
	fn func(InodeChunk) error) (InodeEnumeration, error) {

	if v.IsClosed() {
		return InodeEnumeration{}, ErrVolumeClosed
	}
	if v.sb == nil {
		return InodeEnumeration{}, ErrInvalidSuperblock
	}
	if fn == nil {
		return InodeEnumeration{}, wrapVolumeError("walk_inode_chunks", fmt.Errorf("callback is nil"))
	}
	if err := ctx.Err(); err != nil {
		return InodeEnumeration{}, err
	}

	result := InodeEnumeration{
		Source:             InodeSourceInodeBtree,
		Balanced:           true,
		PerAllocationGroup: make([]AllocationGroupInodeCounts, 0, len(v.agInode)),
	}

	sawBtree := false
	sawScan := false

	for index := range v.agInode {
		if err := ctx.Err(); err != nil {
			return result, err
		}

		counts, chunks, anomalies, err := v.enumerateAllocationGroup(ctx, index, options, fn)
		result.Anomalies = append(result.Anomalies, anomalies...)
		if err != nil {
			return result, err
		}

		switch counts.Source {
		case InodeSourceChunkScan:
			sawScan = true
		default:
			sawBtree = true
		}

		if !counts.Balanced {
			result.Balanced = false
		}
		result.AllocatedCount += counts.Allocated
		result.FreeCount += counts.Free
		result.BackedSlotCount += counts.BackedSlots
		result.PerAllocationGroup = append(result.PerAllocationGroup, counts)
		if options.IncludeChunks {
			result.Chunks = append(result.Chunks, chunks...)
		}
	}

	switch {
	case sawBtree && sawScan:
		result.Source = InodeSourceMixed
	case sawScan:
		result.Source = InodeSourceChunkScan
	}
	if result.Source != InodeSourceInodeBtree {
		result.Balanced = false
	}

	return result, nil
}

// enumerateAllocationGroup gathers one allocation group, falling back to a
// linear scan when its b-tree cannot be walked and BestEffort allows it.
func (v *Volume) enumerateAllocationGroup(ctx context.Context, index int, options InodeEnumerationOptions,
	fn func(InodeChunk) error) (AllocationGroupInodeCounts, []InodeChunk, []ReportAnomaly, error) {

	agi := v.agInode[index]
	counts := AllocationGroupInodeCounts{
		AllocationGroup: uint32(index),
		Source:          InodeSourceInodeBtree,
		AGICount:        agi.Count,
		AGIFreeCount:    agi.FreeCount,
	}

	walker := &inodeBtreeWalker{
		volume:          v,
		allocationGroup: uint32(index),
		sparse:          v.sb.HasSparseInodes(),
		keepChunks:      options.IncludeChunks,
		emit:            fn,
	}

	err := walker.walk(ctx, agi.InodeBtreeRootBlock, agi.InodeBtreeDepth, inodeBtreeMagicV4, inodeBtreeMagicV5)
	if err != nil {
		if !options.BestEffort {
			return counts, nil, walker.anomalies, fmt.Errorf(
				"allocation-group=%d inode btree: %w", index, err)
		}

		anomalies := append(walker.anomalies, ReportAnomaly{
			Code:     "INODE_BTREE_WALK_FAILED",
			Severity: SeverityHigh,
			Message: fmt.Sprintf("allocation group %d: inode b-tree could not be walked (%v); "+
				"falling back to a linear chunk scan, whose output is best effort", index, err),
		})

		scanned, scanChunks, scanAnomalies, scanErr := v.scanAllocationGroupChunks(ctx, index, options, fn)
		anomalies = append(anomalies, scanAnomalies...)
		if scanErr != nil {
			return counts, nil, anomalies, fmt.Errorf(
				"allocation-group=%d chunk scan after b-tree failure: %w", index, scanErr)
		}

		scanned.AGICount = agi.Count
		scanned.AGIFreeCount = agi.FreeCount
		scanned.Balanced = false
		return scanned, scanChunks, anomalies, nil
	}

	counts.Chunks = walker.chunkCount
	counts.BackedSlots = walker.backedSlots
	counts.Allocated = walker.allocated
	counts.Free = walker.free
	counts.Balanced = counts.Allocated == uint64(agi.AllocatedInodes()) &&
		counts.BackedSlots == uint64(agi.Count) &&
		counts.Free == uint64(agi.FreeCount)

	anomalies := walker.anomalies
	if !counts.Balanced {
		anomalies = append(anomalies, ReportAnomaly{
			Code:     "AGI_COUNT_MISMATCH",
			Severity: SeverityHigh,
			Message: fmt.Sprintf("allocation group %d: the inode b-tree describes %d allocated and %d free inodes "+
				"across %d slots, but its AGI header records %d allocated and %d free across %d",
				index, counts.Allocated, counts.Free, counts.BackedSlots,
				agi.AllocatedInodes(), agi.FreeCount, agi.Count),
		})
	}

	if options.VerifyFreeInodeBtree && agi.HasFreeInodeBtree() {
		anomalies = append(anomalies, v.verifyFreeInodeBtree(ctx, index, agi, walker.freeMasks)...)
	}

	return counts, walker.chunks, anomalies, nil
}

// inodeBtreeWalker walks one allocation group's inode b-tree.
//
// It descends the whole tree rather than finding the leftmost leaf and
// following sibling pointers. Both reach every leaf on an intact tree; full
// descent is preferred because a single broken sibling pointer would silently
// end a sideways walk early, and silently returning half a filesystem is the
// one failure this package cannot afford.
type inodeBtreeWalker struct {
	volume          *Volume
	allocationGroup uint32
	sparse          bool
	keepChunks      bool
	emit            func(InodeChunk) error

	visited map[uint32]bool

	chunkCount  int
	backedSlots uint64
	allocated   uint64
	free        uint64

	chunks    []InodeChunk
	freeMasks map[uint32]uint64
	anomalies []ReportAnomaly
}

func (w *inodeBtreeWalker) walk(ctx context.Context, root uint32, depth uint32, magicV4, magicV5 string) error {
	if depth == 0 {
		return wrapParseError(0, "agi_level", ErrInvalidInodeInfo)
	}
	if depth > maxBtreeRecursionDepth {
		return wrapParseError(int64(depth), "agi_level", ErrInvalidInodeInfo)
	}
	if root == 0 || root == btreeNullBlock {
		return wrapParseError(int64(root), "agi_root", ErrInvalidInodeInfo)
	}

	w.visited = make(map[uint32]bool, depth)
	w.freeMasks = make(map[uint32]uint64, reportInitialCapacity)
	return w.walkBlock(ctx, root, uint16(depth-1), magicV4, magicV5)
}

// walkBlock reads one b-tree block and either emits its records or descends
// into its children.
//
// expectedLevel is checked rather than trusted: a block that claims a level it
// was not reached at means the tree is inconsistent, and continuing would risk
// interpreting a branch block's pointers as inode records.
func (w *inodeBtreeWalker) walkBlock(ctx context.Context, relativeBlock uint32, expectedLevel uint16,
	magicV4, magicV5 string) error {

	if err := ctx.Err(); err != nil {
		return err
	}
	if w.visited[relativeBlock] {
		return fmt.Errorf("%w: b-tree block %d visited twice", ErrInvalidInode, relativeBlock)
	}
	if len(w.visited) > maxInodeBtreeBlocks {
		return fmt.Errorf("%w: inode b-tree exceeds %d blocks", ErrInvalidInode, maxInodeBtreeBlocks)
	}
	w.visited[relativeBlock] = true

	blockData, offset, err := w.volume.readAllocationGroupBlock(w.allocationGroup, relativeBlock)
	if err != nil {
		return err
	}

	header, headerSize, err := parseBtreeBlockHeader(blockData, w.volume.ioh.formatVersion, btreePointerSizeShort)
	if err != nil {
		return err
	}

	expectedMagic := magicV4
	if w.volume.ioh.formatVersion == sbFormatVersion5 {
		expectedMagic = magicV5
	}
	if header.Signature != expectedMagic {
		return fmt.Errorf("%w: b-tree block %d has magic %q, expected %q",
			ErrInvalidInode, relativeBlock, header.Signature, expectedMagic)
	}
	if header.Level != expectedLevel {
		return fmt.Errorf("%w: b-tree block %d reports level %d, reached at level %d",
			ErrInvalidInode, relativeBlock, header.Level, expectedLevel)
	}
	w.checkSelfDescribingFields(blockData, relativeBlock, offset)

	recordsData := blockData[headerSize:]
	if header.Level == 0 {
		return w.emitLeafRecords(recordsData, header.NumberOfRecords, offset)
	}

	// Keys and pointers each fill the block to its capacity, so the pointer
	// array starts at the maximum record count rather than the actual one.
	maximumRecords := len(recordsData) / (inobtKeySize + inobtPointerSize)
	if int(header.NumberOfRecords) > maximumRecords {
		return wrapParseError(offset, "btree_number_of_records", ErrInvalidInode)
	}

	for record := 0; record < int(header.NumberOfRecords); record++ {
		childBlock, ok := readUint32BE(recordsData, maximumRecords*inobtKeySize+record*inobtPointerSize)
		if !ok {
			return wrapParseError(offset, "btree_pointer", ErrInvalidInode)
		}
		if childBlock == btreeNullBlock {
			continue
		}
		if err := w.walkBlock(ctx, childBlock, expectedLevel-1, magicV4, magicV5); err != nil {
			return err
		}
	}
	return nil
}

// checkSelfDescribingFields verifies the v5 fields that let a block prove it is
// the one that was asked for.
//
// A mismatch is recorded rather than fatal. It means the block is not where the
// tree says it is, which is worth reporting, but the records inside it may
// still be intact and are more use to an examiner than an error.
func (w *inodeBtreeWalker) checkSelfDescribingFields(blockData []byte, relativeBlock uint32, offset int64) {
	if w.volume.ioh.formatVersion != sbFormatVersion5 {
		return
	}

	if owner, ok := readUint32BE(blockData, btreeOffsetShortV5Owner); ok && owner != w.allocationGroup {
		w.anomalies = append(w.anomalies, ReportAnomaly{
			Code:     "INODE_BTREE_BLOCK_OWNER_MISMATCH",
			Severity: SeverityMedium,
			Message: fmt.Sprintf("inode b-tree block %d of allocation group %d records owner %d",
				relativeBlock, w.allocationGroup, owner),
		})
	}

	// bb_blkno is a 512-byte disk address, not a filesystem block number.
	if blockNumber, ok := readUint64BE(blockData, btreeOffsetShortV5BlockNumber); ok {
		if expected := uint64(offset) / diskBlockSize; blockNumber != expected {
			w.anomalies = append(w.anomalies, ReportAnomaly{
				Code:     "INODE_BTREE_BLOCK_ADDRESS_MISMATCH",
				Severity: SeverityMedium,
				Message: fmt.Sprintf("inode b-tree block %d of allocation group %d was read at disk address %d but records %d",
					relativeBlock, w.allocationGroup, expected, blockNumber),
			})
		}
	}
}

// emitLeafRecords decodes and hands on one leaf block's records.
func (w *inodeBtreeWalker) emitLeafRecords(recordsData []byte, numberOfRecords uint16, offset int64) error {
	if int(numberOfRecords) > len(recordsData)/inobtRecordSize {
		return wrapParseError(offset, "leaf_number_of_records", ErrInvalidInode)
	}

	previousStart := uint32(0)
	for record := 0; record < int(numberOfRecords); record++ {
		recordOffset := record * inobtRecordSize
		chunk, ok := parseInodeChunkRecord(recordsData, recordOffset, w.sparse)
		if !ok {
			return wrapParseError(offset+int64(recordOffset), "inode_btree_record", ErrInvalidInode)
		}

		if record > 0 && chunk.RelativeStartInode <= previousStart {
			w.anomalies = append(w.anomalies, ReportAnomaly{
				Code:     "INODE_BTREE_RECORDS_UNORDERED",
				Severity: SeverityMedium,
				Message: fmt.Sprintf("allocation group %d: record %d starts at inode %d, not after %d",
					w.allocationGroup, record, chunk.RelativeStartInode, previousStart),
			})
		}
		previousStart = chunk.RelativeStartInode

		if problem := checkInodeChunkRecord(chunk); problem != "" {
			w.anomalies = append(w.anomalies, ReportAnomaly{
				Code:     "INODE_CHUNK_RECORD_INCONSISTENT",
				Severity: SeverityHigh,
				Message: fmt.Sprintf("allocation group %d, chunk at inode %d: %s",
					w.allocationGroup, chunk.RelativeStartInode, problem),
			})
		}

		absolute, ok := w.volume.absoluteInodeNumber(w.allocationGroup, uint64(chunk.RelativeStartInode))
		if !ok {
			return wrapParseError(offset+int64(recordOffset), "inode_btree_record_inode_number", ErrInvalidInode)
		}
		chunk.StartInode = absolute
		chunk.AllocationGroup = w.allocationGroup

		w.chunkCount++
		w.backedSlots += uint64(chunk.Count)
		w.free += uint64(chunk.FreeCount)
		w.allocated += uint64(chunk.AllocatedCount())
		w.freeMasks[chunk.RelativeStartInode] = chunk.FreeMask
		if w.keepChunks {
			w.chunks = append(w.chunks, chunk)
		}

		if err := w.emit(chunk); err != nil {
			return err
		}
	}
	return nil
}

// verifyFreeInodeBtree walks the free inode b-tree and checks it against what
// the inode b-tree said.
//
// The two trees are maintained by separate code paths over the same facts, so
// their agreement is independent corroboration. Every finobt record must name a
// chunk the inobt also named, with the same free mask.
func (v *Volume) verifyFreeInodeBtree(ctx context.Context, index int, agi InodeInformation,
	inodeBtreeFreeMasks map[uint32]uint64) []ReportAnomaly {

	seen := make(map[uint32]uint64, len(inodeBtreeFreeMasks))
	walker := &inodeBtreeWalker{
		volume:          v,
		allocationGroup: uint32(index),
		sparse:          v.sb.HasSparseInodes(),
		emit: func(chunk InodeChunk) error {
			seen[chunk.RelativeStartInode] = chunk.FreeMask
			return nil
		},
	}

	err := walker.walk(ctx, agi.FreeInodeBtreeRootBlock, agi.FreeInodeBtreeDepth,
		freeInodeMagicV4, freeInodeMagicV5)
	if err != nil {
		return append(walker.anomalies, ReportAnomaly{
			Code:     "FREE_INODE_BTREE_WALK_FAILED",
			Severity: SeverityMedium,
			Message: fmt.Sprintf("allocation group %d: the free inode b-tree could not be walked (%v), "+
				"so the inode b-tree stands uncorroborated", index, err),
		})
	}

	anomalies := walker.anomalies
	for start, freeMask := range seen {
		inodeBtreeMask, present := inodeBtreeFreeMasks[start]
		if !present {
			anomalies = append(anomalies, ReportAnomaly{
				Code:     "FREE_INODE_BTREE_DISAGREES",
				Severity: SeverityHigh,
				Message: fmt.Sprintf("allocation group %d: the free inode b-tree describes a chunk at inode %d "+
					"that the inode b-tree does not", index, start),
			})
			continue
		}
		if inodeBtreeMask != freeMask {
			anomalies = append(anomalies, ReportAnomaly{
				Code:     "FREE_INODE_BTREE_DISAGREES",
				Severity: SeverityHigh,
				Message: fmt.Sprintf("allocation group %d: chunk at inode %d has free mask 0x%016x in the inode "+
					"b-tree and 0x%016x in the free inode b-tree", index, start, inodeBtreeMask, freeMask),
			})
		}
	}
	return anomalies
}

// readAllocationGroupBlock reads one filesystem block by its position within an
// allocation group, and returns it with the byte offset it came from.
func (v *Volume) readAllocationGroupBlock(allocationGroup uint32, relativeBlock uint32) ([]byte, int64, error) {
	bits := v.ioh.relativeBlockNumberBits
	if bits == 0 || bits >= 64 {
		return nil, 0, wrapParseError(int64(bits), "relative_block_number_bits", ErrInvalidSuperblock)
	}
	if uint64(relativeBlock) >= uint64(1)<<bits {
		return nil, 0, wrapParseError(int64(relativeBlock), "relative_block_number", ErrInvalidInode)
	}

	offset, err := v.fileSystemBlockOffset(uint64(allocationGroup)<<bits | uint64(relativeBlock))
	if err != nil {
		return nil, 0, err
	}

	blockData := make([]byte, v.ioh.blockSize)
	if err := v.readAt(blockData, offset); err != nil {
		return nil, 0, wrapIOError("read", offset, len(blockData), err)
	}
	return blockData, offset, nil
}

// inodeByteOffset returns where one inode begins on the volume.
//
// The relative inode number encodes a block and a slot within it, so the
// address is resolved through fileSystemBlockOffset rather than by multiplying
// out: that keeps the bounds check against the volume's own size, and the
// overflow guards, in one place.
func (v *Volume) inodeByteOffset(allocationGroup uint32, relativeInode uint64) (int64, error) {
	blockBits := v.ioh.relativeBlockNumberBits
	inodeBits := v.ioh.relativeInodeNumberBits
	if blockBits == 0 || inodeBits <= blockBits || inodeBits >= maxRelativeInodeBits {
		return 0, wrapParseError(0, "inode_number_geometry", ErrInvalidSuperblock)
	}
	if relativeInode >= uint64(1)<<inodeBits {
		return 0, wrapParseError(int64(relativeInode), "relative_inode_number", ErrInvalidInodeNumber)
	}

	inodesPerBlockBits := inodeBits - blockBits
	relativeBlock := relativeInode >> inodesPerBlockBits
	slot := relativeInode & ((uint64(1) << inodesPerBlockBits) - 1)

	blockOffset, err := v.fileSystemBlockOffset(uint64(allocationGroup)<<blockBits | relativeBlock)
	if err != nil {
		return 0, err
	}
	return blockOffset + int64(slot)*int64(v.ioh.inodeSize), nil
}

// absoluteInodeNumber composes an allocation group index and a relative inode
// number into the inode number the rest of the API uses.
func (v *Volume) absoluteInodeNumber(allocationGroup uint32, relativeInode uint64) (uint64, bool) {
	bits := v.ioh.relativeInodeNumberBits
	if bits == 0 || bits >= maxRelativeInodeBits {
		return 0, false
	}
	if relativeInode >= uint64(1)<<bits {
		return 0, false
	}
	if uint64(allocationGroup) > (1<<(64-bits))-1 {
		return 0, false
	}
	return uint64(allocationGroup)<<bits | relativeInode, true
}

// splitInodeNumber decomposes an inode number into its allocation group and the
// inode's position within it.
func (v *Volume) splitInodeNumber(inodeNumber uint64) (uint32, uint64, bool) {
	bits := v.ioh.relativeInodeNumberBits
	if bits == 0 || bits >= maxRelativeInodeBits {
		return 0, 0, false
	}
	allocationGroup := inodeNumber >> bits
	if allocationGroup > uint64(^uint32(0)) {
		return 0, 0, false
	}
	return uint32(allocationGroup), inodeNumber & ((uint64(1) << bits) - 1), true
}
