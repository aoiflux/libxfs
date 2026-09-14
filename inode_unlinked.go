package libxfs

// Recovery of the AGI unlinked lists.
//
// # What they are
//
// When a file is unlinked while a process still holds it open, the directory
// entry goes away immediately but the inode cannot: the open file descriptor
// still refers to it. XFS puts the inode on one of 64 chains headed by the
// agi_unlinked array, threaded through di_next_unlinked in the inodes
// themselves, and only frees it once the last reference is dropped.
//
// # Why they matter here
//
// This is the one case where the filesystem itself records that a file was
// deleted. Everything else about deletion has to be inferred: a carved
// directory entry might be stale, and an allocated inode that no directory
// points at might equally be a file whose parent directory was damaged. An
// inode on an unlinked chain is different — the filesystem is stating, in a
// structure it maintains transactionally, that this inode was unlinked and is
// still live. For an examiner that is the difference between a candidate and a
// finding.
//
// A cleanly unmounted filesystem has empty chains, because processing them is
// part of unmounting. Finding a populated list therefore also says something
// about the image: it was captured from a running or crashed system, not
// copied from a tidily shut down one.

import (
	"context"
	"fmt"
	"sort"
)

// UnlinkedInode is one inode found on an allocation group's unlinked chain.
type UnlinkedInode struct {
	// InodeNumber is the absolute inode number, usable with
	// [Volume.OpenInode] and the rest of the API.
	InodeNumber uint64 `json:"inode_number"`
	// AllocationGroup is the group whose AGI names this chain, and Bucket is
	// which of its 64 chains the inode is on.
	AllocationGroup uint32 `json:"allocation_group"`
	Bucket          int    `json:"bucket"`
	// Position is how far along the chain the inode sits, counting from zero at
	// the head. The head is the most recently unlinked inode in that bucket.
	Position int `json:"position"`
	// Generation is di_gen, read from the same inode core the chain link comes
	// out of. It is what says whether a deleted-but-open file seen in an
	// earlier capture is still this one, or whether the slot has since been
	// reused for something else.
	Generation uint32 `json:"generation"`
}

// UnlinkedInodes returns every inode on an AGI unlinked chain, in allocation
// group, bucket and chain order.
//
// These are files that were deleted while still open. They are allocated,
// intact and fully readable, and no directory refers to them, so a walk of the
// directory tree cannot find them. The returned anomalies describe any chain
// that could not be followed to its end.
func (v *Volume) UnlinkedInodes(ctx context.Context) ([]UnlinkedInode, []ReportAnomaly, error) {
	if v.IsClosed() {
		return nil, nil, ErrVolumeClosed
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	var found []UnlinkedInode
	var anomalies []ReportAnomaly

	for index := range v.agInode {
		if err := ctx.Err(); err != nil {
			return found, anomalies, err
		}
		agi := v.agInode[index]
		if !agi.HasUnlinkedInodes() {
			continue
		}

		// An empty bucket holds the all-ones terminator, never zero. An array
		// of zeros is an AGI that was never written or has been wiped, not 64
		// chains that all begin at the same inode, and saying so once is more
		// use than failing to follow 64 imaginary chains.
		if unlinkedArrayIsZeroed(agi) {
			anomalies = append(anomalies, ReportAnomaly{
				Code:     "AGI_UNLINKED_UNINITIALISED",
				Severity: SeverityMedium,
				Message: fmt.Sprintf("allocation group %d: every unlinked bucket is zero rather than the expected "+
					"terminator, so the unlinked list carries no information", index),
			})
			continue
		}

		for bucket := 0; bucket < agiUnlinkedBuckets; bucket++ {
			head := agi.UnlinkedBuckets[bucket]
			if head == agiNullInode {
				continue
			}
			chain, chainAnomalies := v.followUnlinkedChain(ctx, uint32(index), bucket, head)
			found = append(found, chain...)
			anomalies = append(anomalies, chainAnomalies...)
		}
	}

	sort.Slice(found, func(i, j int) bool { return found[i].InodeNumber < found[j].InodeNumber })
	return found, anomalies, nil
}

// unlinkedArrayIsZeroed reports whether every bucket holds zero, which no
// filesystem written by XFS ever does.
func unlinkedArrayIsZeroed(agi InodeInformation) bool {
	for _, head := range agi.UnlinkedBuckets {
		if head != 0 {
			return false
		}
	}
	return true
}

// followUnlinkedChain walks one bucket from its head to the terminator.
//
// The chain lives in the inodes themselves, so a single unreadable inode ends
// it: everything past that point is unreachable and is reported as lost rather
// than silently omitted. That is the honest outcome — the entries still exist
// on disk, but nothing left in the filesystem says where.
func (v *Volume) followUnlinkedChain(ctx context.Context, allocationGroup uint32, bucket int,
	head uint32) ([]UnlinkedInode, []ReportAnomaly) {

	var chain []UnlinkedInode
	var anomalies []ReportAnomaly

	visited := make(map[uint32]bool)
	current := head

	for position := 0; current != agiNullInode; position++ {
		if err := ctx.Err(); err != nil {
			return chain, anomalies
		}
		if visited[current] {
			anomalies = append(anomalies, ReportAnomaly{
				Code:     "UNLINKED_CHAIN_LOOPS",
				Severity: SeverityHigh,
				Message: fmt.Sprintf("allocation group %d bucket %d: the unlinked chain returns to relative inode %d, "+
					"so it cannot be followed further", allocationGroup, bucket, current),
			})
			return chain, anomalies
		}
		visited[current] = true

		if position >= maxUnlinkedChainLength {
			anomalies = append(anomalies, ReportAnomaly{
				Code:     "UNLINKED_CHAIN_TOO_LONG",
				Severity: SeverityHigh,
				Message: fmt.Sprintf("allocation group %d bucket %d: stopped after %d entries",
					allocationGroup, bucket, maxUnlinkedChainLength),
			})
			return chain, anomalies
		}

		absolute, ok := v.absoluteInodeNumber(allocationGroup, uint64(current))
		if !ok {
			anomalies = append(anomalies, ReportAnomaly{
				Code:     "UNLINKED_CHAIN_BAD_INODE",
				Severity: SeverityHigh,
				Message: fmt.Sprintf("allocation group %d bucket %d: relative inode %d cannot be addressed",
					allocationGroup, bucket, current),
			})
			return chain, anomalies
		}

		next, generation, err := v.nextUnlinkedInode(allocationGroup, uint64(current))
		if err != nil {
			anomalies = append(anomalies, ReportAnomaly{
				Code:     "UNLINKED_CHAIN_BROKEN",
				Severity: SeverityHigh,
				Message: fmt.Sprintf("allocation group %d bucket %d: inode %d could not be read (%v), so the rest of "+
					"the chain is unreachable", allocationGroup, bucket, absolute, err),
				Inode: absolute,
			})
			return chain, anomalies
		}

		chain = append(chain, UnlinkedInode{
			InodeNumber:     absolute,
			AllocationGroup: allocationGroup,
			Bucket:          bucket,
			Position:        position,
			Generation:      generation,
		})
		current = next
	}
	return chain, anomalies
}

// nextUnlinkedInode reads di_next_unlinked and di_gen out of one inode.
//
// The inode is read directly rather than through OpenInode, because both fields
// sit in the inode core and need none of the fork parsing OpenInode does, and
// because a chain must remain followable through an inode whose forks are too
// damaged to parse. The generation costs nothing extra: di_gen is the field
// immediately before the chain link, inside the bytes already read.
func (v *Volume) nextUnlinkedInode(allocationGroup uint32, relativeInode uint64) (uint32, uint32, error) {
	offset, err := v.inodeByteOffset(allocationGroup, relativeInode)
	if err != nil {
		return 0, 0, err
	}

	header := make([]byte, inodeOffsetNextUnlinked+4)
	if err := v.readAt(header, offset); err != nil {
		return 0, 0, wrapIOError("read", offset, len(header), err)
	}
	if !hasInodeMagic(header) {
		return 0, 0, wrapParseError(offset, "inode_signature", ErrInvalidInode)
	}

	next, ok := readUint32BE(header, inodeOffsetNextUnlinked)
	if !ok {
		return 0, 0, wrapParseError(offset+inodeOffsetNextUnlinked, "di_next_unlinked", ErrInvalidInode)
	}
	generation, _ := readUint32BE(header, inodeOffsetGeneration)
	return next, generation, nil
}
