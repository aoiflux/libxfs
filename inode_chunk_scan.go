package libxfs

// Linear recovery of inode chunks for an allocation group whose inode b-tree
// cannot be walked.
//
// # What this is for
//
// The inode b-tree is the filesystem's own record of which inodes exist, and
// where it is intact there is no reason to look anywhere else. Where it is not,
// the alternative to a scan is reporting nothing for that allocation group,
// which on a damaged image is exactly the part an examiner most needs.
//
// # Why its output is weaker
//
// A scan infers allocation from the inodes themselves rather than from the
// structure that tracks them, and that inference is not sound in both
// directions:
//
//   - XFS does not erase a freed inode. It clears di_mode and di_nlink and
//     leaves everything else, so a freed inode still carries its magic. Mode is
//     the discriminator used here, and an inode freed by an older kernel, or
//     one whose mode word was damaged, will be misread.
//   - A chunk whose inodes are all unreadable is invisible to a scan, because
//     there is nothing left to find. The b-tree would still have named it.
//   - Blocks that once held inodes and were reallocated to file data can still
//     match, since nothing overwrites the old magic until the block is written.
//
// Results are therefore labelled [InodeSourceChunkScan] and the enumeration is
// marked unbalanced, so no caller can mistake them for the b-tree's answer.

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"sort"
)

// scanAllocationGroupChunks reconstructs one allocation group's inode chunks by
// reading every block in the group and looking for inodes.
//
// It costs a full read of the allocation group, which is the price of having
// lost the structure that would otherwise say where to look.
func (v *Volume) scanAllocationGroupChunks(ctx context.Context, index int, options InodeEnumerationOptions,
	fn func(InodeChunk) error) (AllocationGroupInodeCounts, []InodeChunk, []ReportAnomaly, error) {

	counts := AllocationGroupInodeCounts{
		AllocationGroup: uint32(index),
		Source:          InodeSourceChunkScan,
	}

	inodeSize := uint64(v.ioh.inodeSize)
	blockSize := uint64(v.ioh.blockSize)
	if inodeSize == 0 || blockSize == 0 || inodeSize > blockSize {
		return counts, nil, nil, wrapParseError(0, "inode_geometry", ErrInvalidSuperblock)
	}

	scan := &inodeChunkScanner{
		volume:          v,
		allocationGroup: uint32(index),
		chunks:          make(map[uint32]*InodeChunk),
	}
	if err := scan.run(ctx); err != nil {
		return counts, nil, scan.anomalies, err
	}

	starts := make([]uint32, 0, len(scan.chunks))
	for start := range scan.chunks {
		starts = append(starts, start)
	}
	sort.Slice(starts, func(i, j int) bool { return starts[i] < starts[j] })

	var kept []InodeChunk
	for _, start := range starts {
		if err := ctx.Err(); err != nil {
			return counts, kept, scan.anomalies, err
		}
		chunk := *scan.chunks[start]

		counts.Chunks++
		counts.BackedSlots += uint64(chunk.Count)
		counts.Free += uint64(chunk.FreeCount)
		counts.Allocated += uint64(chunk.AllocatedCount())
		if options.IncludeChunks {
			kept = append(kept, chunk)
		}
		if err := fn(chunk); err != nil {
			return counts, kept, scan.anomalies, err
		}
	}

	scan.anomalies = append(scan.anomalies, ReportAnomaly{
		Code:     "INODE_CHUNK_SCAN_USED",
		Severity: SeverityWarning,
		Message: fmt.Sprintf("allocation group %d: %d inode chunks recovered by scanning, holding %d apparently "+
			"allocated inodes; allocation was inferred from inode contents, not from the inode b-tree",
			index, counts.Chunks, counts.Allocated),
	})

	return counts, kept, scan.anomalies, nil
}

// inodeChunkScanner accumulates scan results for one allocation group.
type inodeChunkScanner struct {
	volume          *Volume
	allocationGroup uint32

	// chunks is keyed by the chunk-aligned relative inode number of slot 0, so
	// that inodes found in different blocks of the same chunk merge.
	chunks    map[uint32]*InodeChunk
	anomalies []ReportAnomaly
	capped    bool

	// consecutiveFailures counts spans that could not be read one after
	// another. A run of them means the scan has left the medium rather than
	// crossed damage, which a crafted or truncated image can claim by
	// overstating how large its allocation groups are.
	consecutiveFailures int
}

// run sweeps the allocation group, reading in large spans rather than a block
// at a time so that a scan of a multi-gigabyte group is not dominated by the
// per-read overhead.
func (s *inodeChunkScanner) run(ctx context.Context) error {
	blockSize := uint64(s.volume.ioh.blockSize)
	groupBlocks := s.groupBlockCount()
	if groupBlocks == 0 {
		return nil
	}

	blocksPerRead := uint64(inodeChunkScanReadSize) / blockSize
	if blocksPerRead == 0 {
		blocksPerRead = 1
	}

	for firstBlock := uint64(0); firstBlock < groupBlocks; firstBlock += blocksPerRead {
		if err := ctx.Err(); err != nil {
			return err
		}
		if s.capped {
			return nil
		}

		blocks := blocksPerRead
		if remaining := groupBlocks - firstBlock; remaining < blocks {
			blocks = remaining
		}

		span, err := s.readSpan(firstBlock, blocks)
		if err != nil {
			// A span that cannot be read is the damage this scan exists to work
			// around, so one is skipped rather than fatal. A run of them is a
			// different thing: an allocation group that claims more blocks than
			// the volume has will fail every span from that point on, and
			// reading to the end of a fabricated size would be unbounded work
			// for nothing.
			s.consecutiveFailures++
			if s.consecutiveFailures > maxScanReadFailures {
				s.anomalies = append(s.anomalies, ReportAnomaly{
					Code:     "INODE_CHUNK_SCAN_PAST_END",
					Severity: SeverityHigh,
					Message: fmt.Sprintf("allocation group %d: nothing could be read from block %d onwards, so the "+
						"scan stopped; the group claims %d blocks, which the volume does not appear to have",
						s.allocationGroup, firstBlock, groupBlocks),
				})
				return nil
			}
			s.anomalies = append(s.anomalies, ReportAnomaly{
				Code:     "INODE_CHUNK_SCAN_READ_FAILED",
				Severity: SeverityMedium,
				Message: fmt.Sprintf("allocation group %d: blocks %d..%d could not be read (%v); any inodes there are lost",
					s.allocationGroup, firstBlock, firstBlock+blocks-1, err),
			})
			continue
		}
		s.consecutiveFailures = 0

		for block := uint64(0); block < blocks; block++ {
			s.scanBlock(span[block*blockSize:(block+1)*blockSize], firstBlock+block)
		}
	}
	return nil
}

// groupBlockCount returns how many blocks this allocation group actually has,
// which is smaller than the stride for the last group on the volume.
func (s *inodeChunkScanner) groupBlockCount() uint64 {
	stride := uint64(s.volume.ioh.allocationGroupSize)
	if stride == 0 {
		return 0
	}

	blocks := stride
	if int(s.allocationGroup) < len(s.volume.agInode) {
		if length := uint64(s.volume.agInode[s.allocationGroup].Length); length > 0 && length < blocks {
			blocks = length
		}
	}

	if s.volume.sb != nil && s.volume.sb.NumberOfBlocks > 0 {
		start := uint64(s.allocationGroup) * stride
		if start >= s.volume.sb.NumberOfBlocks {
			return 0
		}
		if remaining := s.volume.sb.NumberOfBlocks - start; remaining < blocks {
			blocks = remaining
		}
	}
	return blocks
}

// readSpan reads a run of consecutive blocks from the allocation group.
func (s *inodeChunkScanner) readSpan(firstBlock, blocks uint64) ([]byte, error) {
	blockSize := uint64(s.volume.ioh.blockSize)
	if blocks == 0 || blocks > math.MaxInt64/blockSize {
		return nil, wrapParseError(int64(blocks), "scan_span", ErrInvalidInode)
	}

	bits := s.volume.ioh.relativeBlockNumberBits
	if bits == 0 || bits >= 64 || firstBlock >= uint64(1)<<bits {
		return nil, wrapParseError(int64(firstBlock), "relative_block_number", ErrInvalidInode)
	}

	offset, err := s.volume.fileSystemBlockOffset(uint64(s.allocationGroup)<<bits | firstBlock)
	if err != nil {
		return nil, err
	}

	span := make([]byte, blocks*blockSize)
	if err := s.volume.readAt(span, offset); err != nil {
		return nil, wrapIOError("read", offset, len(span), err)
	}
	return span, nil
}

// scanBlock examines every inode-sized slot in one block.
func (s *inodeChunkScanner) scanBlock(block []byte, relativeBlock uint64) {
	inodeSize := uint64(s.volume.ioh.inodeSize)
	perBlock := uint64(len(block)) / inodeSize
	if perBlock == 0 {
		return
	}

	// An XFS inode block holds only inodes, so a block whose first slot is not
	// an inode is not an inode block and needs no further examination.
	if !hasInodeMagic(block) {
		return
	}

	firstRelativeInode := relativeBlock * perBlock
	for slot := uint64(0); slot < perBlock; slot++ {
		start := slot * inodeSize
		candidate := block[start : start+inodeSize]
		if !hasInodeMagic(candidate) {
			continue
		}

		relativeInode := firstRelativeInode + slot
		if relativeInode > math.MaxUint32 {
			return
		}
		s.record(uint32(relativeInode), candidate)
	}
}

// record folds one recovered inode into the chunk that contains it.
func (s *inodeChunkScanner) record(relativeInode uint32, inodeData []byte) {
	chunkStart := relativeInode &^ uint32(inobtInodesPerChunk-1)
	slot := relativeInode - chunkStart

	chunk, present := s.chunks[chunkStart]
	if !present {
		if len(s.chunks) >= maxScannedInodeChunks {
			if !s.capped {
				s.capped = true
				s.anomalies = append(s.anomalies, ReportAnomaly{
					Code:     "INODE_CHUNK_SCAN_TRUNCATED",
					Severity: SeverityHigh,
					Message: fmt.Sprintf("allocation group %d: stopped after %d recovered chunks",
						s.allocationGroup, maxScannedInodeChunks),
				})
			}
			return
		}

		absolute, ok := s.volume.absoluteInodeNumber(s.allocationGroup, uint64(chunkStart))
		if !ok {
			return
		}
		// A scan cannot tell a hole from a slot whose inode was destroyed, so
		// every chunk it recovers is described as fully backed and every slot
		// starts out free. Slots then move to allocated as inodes are found.
		chunk = &InodeChunk{
			AllocationGroup:    s.allocationGroup,
			StartInode:         absolute,
			RelativeStartInode: chunkStart,
			Count:              inobtSparseRecordCount,
			FreeCount:          inobtInodesPerChunk,
			FreeMask:           ^uint64(0),
		}
		s.chunks[chunkStart] = chunk
	}

	if !inodeLooksAllocated(inodeData, s.volume, s.allocationGroup, relativeInode) {
		return
	}
	if chunk.FreeMask&(uint64(1)<<uint(slot)) == 0 {
		return
	}
	chunk.FreeMask &^= uint64(1) << uint(slot)
	chunk.FreeCount--
}

// hasInodeMagic reports whether a buffer starts with the inode signature.
func hasInodeMagic(data []byte) bool {
	if len(data) < len(xfsInodeMagic) {
		return false
	}
	return bytes.Equal(data[inodeOffsetMagic:inodeOffsetMagic+len(xfsInodeMagic)], []byte(xfsInodeMagic))
}

// inodeLooksAllocated judges whether a recovered inode is in use.
//
// XFS clears di_mode when it frees an inode and leaves the rest of the inode
// alone, so a non-zero mode is the only evidence a scan has. On v5 the inode
// also records its own number, which is checked here because a slot holding a
// stale copy of some other inode would otherwise be counted as allocated.
func inodeLooksAllocated(inodeData []byte, volume *Volume, allocationGroup uint32, relativeInode uint32) bool {
	mode, ok := readUint16BE(inodeData, inodeOffsetMode)
	if !ok || mode == 0 {
		return false
	}
	if fileTypeName(mode) == "" {
		return false
	}

	version, ok := readBytes(inodeData, inodeOffsetVersion, 1)
	if !ok {
		return false
	}
	if version[0] != inodeVersion3 {
		return true
	}

	selfNumber, ok := readUint64BE(inodeData, inodeOffsetSelfInodeNumber)
	if !ok {
		return false
	}
	expected, ok := volume.absoluteInodeNumber(allocationGroup, uint64(relativeInode))
	if !ok {
		return false
	}
	return selfNumber == expected
}

// fileTypeName maps the type bits of a mode word to a label, and returns the
// empty string for a value that names no file type at all.
func fileTypeName(mode uint16) string {
	switch mode & fileModeTypeMask {
	case FileTypeFIFO:
		return "fifo"
	case FileTypeCharacterDevice:
		return "character_device"
	case FileTypeDirectory:
		return InodeTypeDirectory
	case FileTypeBlockDevice:
		return "block_device"
	case FileTypeRegularFile:
		return InodeTypeFile
	case FileTypeSymbolicLink:
		return "symbolic_link"
	case FileTypeSocket:
		return "socket"
	default:
		return ""
	}
}
