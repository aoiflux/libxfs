package libxfs

import (
	"context"
	"math"
)

// Locating a fork's contents on the medium.
//
// An extent's PhysicalBlockNumber is an XFS filesystem block number, not a
// linear one: the allocation group is packed into its high bits. Scaling it by
// the block size therefore names a place the data is not, for every group above
// the first. This file holds the one conversion that unpacks it, and the fork
// walkers built on that conversion, so that a caller working from
// [Inode.DataExtents] can reach byte offsets without going through a report.

// ByteRange is one extent of an inode fork, located on the medium.
//
// It is the same value a report calls an [InodeFragment]; the two names are one
// type.
//
// # Coordinate system
//
// StartOffset and EndOffset include [Options.BaseOffset]. On a volume opened at
// the default base they are volume-relative, as they have always been; on one
// opened with a base they are offsets into the image the volume was found in.
// FileOffset is unrelated to both: it is a position within the file.
//
// # What a range covers
//
// LengthBytes is NumberOfBlocks times the filesystem block size, so it covers
// the extent's whole allocated span rather than only the file's bytes. The last
// run of a file therefore usually extends past di_size into block slack. Clamp
// against [Inode.Size] when only file content is wanted - and do not clamp when
// the slack is the point, since that is where the tail of a previous file
// survives.
//
// # Ordering, holes and coalescing
//
// Runs are always sorted by FileOffset ascending, and are never coalesced:
// adjacent extents stay separate, because merging them would erase the
// fragmentation [Volume.AnalyzeInodeFragmentation] exists to report.
//
// Whether the slice is gap-free depends on which fork it came from, and this is
// the one place a caller can go wrong:
//
//   - A regular file's data fork is gap-free. Holes are present as explicit
//     sparse runs, so the runs tile the file's whole logical length.
//   - A directory's data fork is not. Directories address their blocks in a
//     partitioned space with large deliberate gaps between the data, leaf and
//     free regions, so filling those gaps would invent runs spanning most of a
//     64-bit address space.
//   - An attribute fork is not. It is a mapping of the blocks that exist, with
//     no logical length to pad out to.
//
// Use FileOffset rather than a running sum of LengthBytes. The two agree for a
// regular file's data fork and disagree for the other two, which is exactly the
// case a caller deriving the offset itself would get wrong.
type ByteRange struct {
	// StartOffset and EndOffset are byte offsets to the range on the medium,
	// already resolved through the allocation group packed into
	// PhysicalBlockNumber, and already carrying [Options.BaseOffset].
	//
	// Both are zero when the range has no location to report: a hole never has
	// one, and a range whose block number does not resolve against this
	// volume's geometry loses its own. Distinguish the two with IsSparse - a
	// hole is IsSparse and not IsUnwritten. A range that is neither sparse nor
	// located failed to convert, and the report that produced it carries an
	// EXTENT_OFFSET_UNRESOLVED anomaly saying so.
	StartOffset uint64 `json:"start_offset"`
	EndOffset   uint64 `json:"end_offset"`
	LengthBytes uint64 `json:"length_bytes"`
	// FileOffset is where this range begins within the file, in bytes. It is
	// LogicalBlockNumber scaled by the filesystem block size, precomputed so
	// that a range can be interpreted without also carrying the volume it came
	// from.
	//
	// It is meaningful only on a range that came from walking a fork -
	// [Volume.DataRuns], [Volume.AttributeRuns], or the fragments of an
	// [InodeForensicReport]. A range describing a span of the volume rather
	// than a piece of a file has no file to be offset within, so FileOffset is
	// zero on the ranges from [Volume.ChangedByteRanges] and on those in a
	// [LogExtentFreeItem], exactly as LogicalBlockNumber already is.
	FileOffset          uint64 `json:"file_offset"`
	LogicalBlockNumber  uint64 `json:"logical_block_number"`
	PhysicalBlockNumber uint64 `json:"physical_block_number"`
	NumberOfBlocks      uint32 `json:"number_of_blocks"`
	// IsSparse marks a fragment that reads back as zeros, whether because it
	// is an unmapped hole or because it was preallocated and never written.
	IsSparse bool `json:"is_sparse"`
	// IsUnwritten distinguishes the second case: blocks were reserved on disk
	// and never written to. Unlike a hole, PhysicalBlockNumber names real
	// blocks whose prior contents may still be recoverable from the medium.
	IsUnwritten bool `json:"is_unwritten"`
}

// InodeFragment is the name [ByteRange] carries inside a report. The two are
// the same type, so a range obtained from [Volume.DataRuns] and one read out of
// an [InodeForensicReport] are interchangeable.
type InodeFragment = ByteRange

// FileSystemBlockOffset converts an XFS filesystem block number to a byte
// offset within the volume.
//
// An fsblock is not a linear block index. It packs the allocation group number
// into the high bits and the group-relative block number into the low
// sb_agblklog bits. The stride between groups on disk is sb_agblocks, which
// equals 1<<sb_agblklog only when the group size happens to be a power of two,
// so reading an fsblock as though it were linear addresses the wrong data for
// every group above the first, and runs off the end of the volume near the last
// one. Group zero is the only one where the two happen to coincide, which is
// why this is invisible on small single-group images.
//
// This is the conversion to apply to [Extent.PhysicalBlockNumber]. It fails for
// a block that cannot address anything on this volume.
//
// The result includes [Options.BaseOffset], so it is in the same coordinate
// system as every other offset this package reports.
func (v *Volume) FileSystemBlockOffset(fileSystemBlock uint64) (int64, error) {
	if v.IsClosed() {
		return 0, ErrVolumeClosed
	}
	offset, err := v.fileSystemBlockOffset(fileSystemBlock)
	if err != nil {
		return 0, err
	}
	return int64(v.absoluteOffset(uint64(offset))), nil
}

// DataRuns returns where an inode's data fork lives on the medium.
//
// It is the bulk-walk counterpart to [Volume.InodeForensicReport]: the same
// ranges, in the same order, with none of the per-file verification work. No
// checksum is verified, no extended attribute is enumerated and no
// fragmentation analysis is run, so this is usable across millions of inodes.
//
// For a regular file, holes are included as explicit sparse runs, so the
// returned ranges describe the whole logical length rather than only the
// allocated parts. For a directory they are not; see [ByteRange] for why, and
// for how a hole, an unwritten extent and an unresolvable one are told apart.
func (v *Volume) DataRuns(ctx context.Context, inodeNumber uint64) ([]ByteRange, error) {
	inode, err := v.openInodeForRuns(ctx, inodeNumber)
	if err != nil {
		return nil, err
	}
	ranges, _ := v.extentByteRanges(inodeNumber, inode.DataExtents)
	return ranges, nil
}

// DataRunsByPath resolves a path and returns its data fork ranges.
func (v *Volume) DataRunsByPath(ctx context.Context, path string) ([]ByteRange, error) {
	inodeNumber, err := v.ResolveInodeByPath(path)
	if err != nil {
		return nil, err
	}
	return v.DataRuns(ctx, inodeNumber)
}

// AttributeRuns returns where an inode's attribute fork lives on the medium.
//
// It is empty for an inode with no attribute fork and for one whose attributes
// are stored inline, since inline attributes occupy no blocks of their own —
// use [Volume.ReadInodeAttributeForkData] for those.
//
// Unlike a regular file's data fork, an attribute fork is not hole-filled, so
// the returned ranges cover only what is actually mapped and are not gap-free.
// [ByteRange.FileOffset] is therefore the position within the fork; a running
// sum of LengthBytes is not.
func (v *Volume) AttributeRuns(ctx context.Context, inodeNumber uint64) ([]ByteRange, error) {
	inode, err := v.openInodeForRuns(ctx, inodeNumber)
	if err != nil {
		return nil, err
	}
	ranges, _ := v.extentByteRanges(inodeNumber, inode.AttributesExtents)
	return ranges, nil
}

// AttributeRunsByPath resolves a path and returns its attribute fork ranges.
func (v *Volume) AttributeRunsByPath(ctx context.Context, path string) ([]ByteRange, error) {
	inodeNumber, err := v.ResolveInodeByPath(path)
	if err != nil {
		return nil, err
	}
	return v.AttributeRuns(ctx, inodeNumber)
}

// openInodeForRuns applies the guards the run walkers share.
func (v *Volume) openInodeForRuns(ctx context.Context, inodeNumber uint64) (*Inode, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if v.IsClosed() {
		return nil, ErrVolumeClosed
	}
	return v.OpenInode(inodeNumber)
}

// extentByteRanges is the single place a fork's extents become byte ranges.
//
// Both [Volume.DataRuns] and the fragment list in an [InodeForensicReport] go
// through it, so the two cannot drift apart. Anomalies are returned rather than
// recorded because only the report has somewhere to put them; a caller that
// just wants the ranges reads the unresolved ones off the ranges themselves.
func (v *Volume) extentByteRanges(inodeNumber uint64, extents []Extent) ([]ByteRange, []ReportAnomaly) {
	if len(extents) == 0 {
		return nil, nil
	}

	ranges := make([]ByteRange, 0, len(extents))
	var anomalies []ReportAnomaly

	for _, extent := range extents {
		isSparse := (extent.RangeFlags & ExtentFlagSparse) != 0
		lengthBytes := uint64(extent.NumberOfBlocks) * uint64(v.ioh.blockSize)
		byteRange := ByteRange{
			LengthBytes:         lengthBytes,
			FileOffset:          fileOffsetOf(extent.LogicalBlockNumber, v.ioh.blockSize),
			LogicalBlockNumber:  extent.LogicalBlockNumber,
			PhysicalBlockNumber: extent.PhysicalBlockNumber,
			NumberOfBlocks:      extent.NumberOfBlocks,
			IsSparse:            isSparse,
			IsUnwritten:         (extent.RangeFlags & ExtentFlagUnwritten) != 0,
		}
		// StartOffset is a byte offset into the volume, so the allocation
		// group packed into the block number has to be resolved first.
		// Scaling the raw block number by the block size names a location
		// that is not where the data lives.
		//
		// An unwritten fragment gets an offset even though it reads as zeros:
		// it occupies real blocks, and where they are is exactly what makes it
		// worth examining. A hole has no location to report.
		if (!isSparse || byteRange.IsUnwritten) && extent.NumberOfBlocks > 0 {
			start, err := v.fileSystemBlockOffset(extent.PhysicalBlockNumber)
			if err != nil {
				// Leaving the offsets at zero without saying so would present a
				// range that names real blocks as though it began at the start
				// of the volume.
				anomalies = append(anomalies, ReportAnomaly{
					Code:     "EXTENT_OFFSET_UNRESOLVED",
					Severity: SeverityMedium,
					Message:  err.Error(),
					Inode:    inodeNumber,
				})
			} else {
				byteRange.StartOffset = v.absoluteOffset(uint64(start))
				byteRange.EndOffset = byteRange.StartOffset + lengthBytes
			}
		}
		ranges = append(ranges, byteRange)
	}
	return ranges, anomalies
}

// fileOffsetOf scales a logical block number to a byte offset within the fork.
//
// A logical block number is 54 bits wide on disk and a block is up to 64KiB, so
// a crafted extent can name a product that does not fit in a uint64. A file
// offset past what the address space can hold describes nothing, so it is
// reported as zero - the same value every other "no position to report" in this
// package uses - rather than wrapped into a plausible small one.
func fileOffsetOf(logicalBlockNumber uint64, blockSize uint32) uint64 {
	if blockSize == 0 {
		return 0
	}
	if logicalBlockNumber > math.MaxUint64/uint64(blockSize) {
		return 0
	}
	return logicalBlockNumber * uint64(blockSize)
}
