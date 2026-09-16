// Package libxfs is a read-only, forensics-oriented parser for the XFS
// filesystem, written in pure Go with no external dependencies.
//
// # Entry points
//
// Open a volume from any io.ReaderAt — a file, a device handle, or a section
// of a larger image — with [Open], or from a path with [OpenVolumeFromPath].
// Use [OpenWithOptions] or [OpenVolumeFromPathWithOptions] when the filesystem
// does not begin at byte 0 of what you are reading; see "Where the offsets
// point" below.
//
//	volume, err := libxfs.OpenVolumeFromPath("disk.img")
//	if err != nil {
//		return err
//	}
//	defer volume.Close()
//
//	entries, err := volume.ListRootDirectoryEntries()
//	if err != nil {
//		return err
//	}
//	for _, entry := range entries {
//		fmt.Println(entry.Name, entry.InodeNumber, libxfs.DirEntryFileTypeName(entry.FileType))
//	}
//
// From a volume, the API divides into eight groups:
//
//   - Geometry and features: [Volume.Superblock], and the feature predicates on
//     [Superblock] such as [Superblock.HasBigTimestamps]. [Superblock.UUID] is
//     the volume's identity, which is what confirms that two captures describe
//     the same filesystem. [Volume.Capabilities] answers the prior question of
//     what this volume's format records at all, so that a field XFS never
//     stores is not mistaken for one this volume happens to lack.
//   - Metadata: [Volume.OpenInode], [Volume.OpenInodeByPath] and the timestamp
//     accessors on [Inode]. [Inode.Generation] is di_gen, which says whether an
//     inode number still names the file it named before.
//   - Content: [Volume.ReadFileData], [Volume.ReadInodeData],
//     [Volume.OpenInodeReader] for an [io.ReaderAt] over one file, and
//     [Volume.ListInodeExtendedAttributes].
//   - Directories: [Volume.ListDirectoryEntries] for the plain view,
//     [Volume.Walk] to recurse with full paths, and
//     [Volume.ScanDirectoryRecordsWithOptions] for the forensic view that also
//     reports free slots and carved candidates.
//   - Location: [Volume.DataRuns] and [Volume.AttributeRuns] give the byte
//     ranges a file occupies on the medium, and [Volume.FileSystemBlockOffset]
//     converts a single block number. See "Locating data" below.
//   - Completeness: [Volume.EnumerateAllocatedInodes] and
//     [Volume.InodeCompletenessReport], described below.
//   - The log: [Volume.LogRecords], [Volume.LogTransactions] and
//     [Volume.ChangedByteRanges], described below.
//   - Reports: [Volume.InodeForensicReport] and
//     [Volume.DirectoryArtifactReport] for one object, [Volume.Report] for the
//     whole volume as a single versioned JSON document, described below.
//
// # Completeness, and the inodes a walk cannot reach
//
// Walking directories answers "what can be reached from the root", which is not
// the same question as "what does this volume hold". An inode that was unlinked
// while a process still had it open, or whose parent directory entry was lost,
// is allocated and fully readable but appears in no directory. A tree walk
// cannot see it, and cannot tell you that it failed to.
//
// [Volume.EnumerateAllocatedInodes] reads the per-allocation-group inode
// b-trees, which is the filesystem's own record of which inodes exist, and so
// returns the complete set regardless of reachability.
// [Volume.InodeCompletenessReport] reconciles that set against a walk of the
// tree and partitions it four ways — reachable, filesystem metadata, unlinked,
// and unreferenced — checking the total against both the allocation group
// headers and the superblock counters:
//
//	report, err := volume.InodeCompletenessReport(ctx, libxfs.InodeCompletenessOptions{})
//	if err != nil {
//		return err
//	}
//	if !report.Balanced {
//		// Anomalies says what did not add up; the listing is not complete.
//	}
//	for _, orphan := range report.Orphans {
//		fmt.Println(orphan.InodeNumber, orphan.Class, orphan.Size)
//	}
//
// Balanced reports that every inode the filesystem says it has was accounted
// for, from three sources maintained independently of each other. That is what
// lets a file listing be presented as complete rather than merely as what was
// found. Orphans holds the unlinked and unreferenced inodes, which are readable
// with the ordinary content API.
//
// The reconciliation is not free — it walks every allocation group's inode
// b-tree — so [Volume.Report] omits it unless ReportOptions.IncludeInodeCompleteness
// asks for it.
//
// # Locating data on the medium
//
// An [Extent] gives a file's layout in filesystem block numbers, which are not
// linear: XFS packs the allocation group into the high bits, and the stride
// between groups on disk is sb_agblocks rather than the power of two those bits
// suggest. Multiplying a block number by the block size therefore names a place
// the data is not, for every group above the first — and agrees with the truth
// on a small single-group image, which is what makes the mistake easy to ship.
//
// [Volume.FileSystemBlockOffset] is the conversion. [Volume.DataRuns] applies
// it across a whole file and is the call to use when walking many inodes: it
// returns the same ranges as [Volume.InodeForensicReport] without that call's
// per-file checksum verification and extended-attribute enumeration.
//
//	runs, err := volume.DataRuns(ctx, inodeNumber)
//	if err != nil {
//		return err
//	}
//	for _, run := range runs {
//		if run.IsSparse && !run.IsUnwritten {
//			continue // a hole occupies nothing
//		}
//		fmt.Println(run.FileOffset, run.StartOffset, run.EndOffset)
//	}
//
// Each run carries both positions: FileOffset is where it sits inside the file
// and StartOffset is where it sits on the medium. Read FileOffset rather than
// accumulating LengthBytes - the two agree for a regular file's data fork and
// disagree for a directory's and for an attribute fork, neither of which is
// gap-free. See [ByteRange] for the full semantics.
//
// # Where the offsets point
//
// Every byte offset this package reports - the ranges from [Volume.DataRuns],
// the fragments in a report, the log's records and the items naming changed
// buffers and inodes - is a position in the reader the volume was opened on,
// shifted by [Options.BaseOffset].
//
// Left at its default of 0, that means offsets are volume-relative, which is
// correct when the reader covers exactly the filesystem. It is silently wrong
// when the reader covers a partition of a larger image and the offsets will be
// compared against anything expressed in whole-image terms: the two are then
// off by the partition start, and the comparison yields a confident wrong
// answer rather than an error. Open with a base offset in that case:
//
//	volume, err := libxfs.OpenWithOptions(image, libxfs.Options{
//		BaseOffset: partitionStart,
//	})
//
// Reading an [io.SectionReader] over the partition with a zero base offset
// reads exactly the same filesystem; the difference is only which coordinate
// system the reported offsets are in. Pick the one matching whatever they will
// be compared against.
//
// [ByteRange.FileOffset] is the exception that proves the rule: it is a
// position inside the file, not on the medium, so it never carries the base.
// The same goes for [DirectoryRecord.LogicalOffset], which is a position within
// a directory's data stream.
//
// # The log
//
// The log is the filesystem's own record of what it changed. [Volume.LogRecords]
// returns its records in sequence, [Volume.LogTransactions] reassembles the
// transactions spread across them, and [Volume.ChangedByteRanges] reduces those
// to the spans of the volume that were rewritten — a changed-block list obtained
// without walking a single directory.
//
// Four things are worth knowing before relying on it. The log is circular, so
// it holds only recent history and records from an earlier pass survive in it;
// they are returned too, ordered by [LSN], because a stale record is still
// something the filesystem wrote. A transaction with no commit region never took
// effect, and is reported as such rather than as a change. An XFS log record
// carries a sequence number and no wall-clock time at all, so its records can be
// ordered exactly but not dated. And most of a log is usually not records at
// all: mkfs.xfs stamps every block of it with an empty header, which is counted
// in [LogScan.ClearedBlocks] rather than returned, so a log holding five records
// and a hundred thousand untouched blocks reports exactly that.
//
// Nothing here replays the log. An unreadable image stays unreadable; this
// reports what the log says, and never applies it.
//
// # Reports
//
// [Volume.Report] produces a single JSON document describing a volume. Such a
// document outlives the program that wrote it and is read back by tools built
// separately, so it states what it is before it states anything else:
// [XFSReport.SchemaVersion] carries [ReportSchemaVersion], and
// [ReportProvenance.LibraryVersion] carries [Version].
//
// The schema version describes the document; the provenance describes how the
// document was produced. A consumer needs the first before it can trust where
// to find the second, which is why the version sits at the report root rather
// than inside provenance. It moves when a field is removed, renamed or changes
// meaning, and not when one is added - so a consumer that ignores unknown keys
// keeps working across additive releases. The library version moves
// independently of it.
//
// # Reading damaged images
//
// The default behaviour is strict: a malformed structure is reported as an
// error rather than guessed at. Forensic callers usually want the opposite, so
// the directory scanners accept [DirectoryScanOptions] with BestEffort set,
// which keeps whatever was recovered from healthy blocks, resynchronises past
// the damage, and records a [ReportAnomaly] for each problem found.
//
// Work is bounded on hostile input. Sizes are validated against the volume's
// own capacity, directory walks allocate a single directory block at a time
// rather than a recorded size, and path resolution is protected against
// directory loops.
//
// # Facts versus candidates
//
// Deleted directory entries are recovered by carving reclaimed space, which is
// inherently probabilistic. Every [DirectoryRecord] therefore says how it was
// obtained: use [DirectoryRecord.IsVerified] for records parsed from intact
// framing and [DirectoryRecord.IsProbabilistic] for carve candidates. Do not
// gate on Confidence alone — an active entry and a strong carve candidate can
// both be [ConfidenceHigh].
//
// # Format coverage
//
// Both v4 and v5 (CRC) filesystems are supported, including short-form, block,
// leaf, node and btree directories, directory blocks larger than the
// filesystem block size, extent-list and b-tree data forks, short-form and
// block-based extended attributes with remote values, 64-bit "bigtime"
// timestamps, 64-bit (nrext64) extent counters, and both the classic and
// sparse-inode layouts of the inode b-tree records. The internal log is read at
// all three of its levels — records, transactions and the items naming changed
// buffers, inodes, inode chunks and freed extents — including the cycle-data
// stuffing and the checksum that protect a record, and log item structures
// written in either byte order. An image carrying an incompatible feature this
// parser does not understand is refused rather than silently misread.
//
// Writing is out of scope; this package never modifies its input.
package libxfs

import "io"

// Open parses an XFS volume from a random-access reader.
//
// The reader is not closed by [Volume.Close]; the caller retains ownership.
// Use [OpenVolumeFromPath] when the volume should own its file handle.
//
// Offset 0 in the reader is taken to be the volume's first byte, so to read a
// filesystem embedded in a larger image either pass an [io.SectionReader]
// covering the partition, or use [OpenWithOptions] with [Options.BaseOffset]
// set to where the partition begins. The two read the same filesystem and
// differ only in the coordinate system the reported offsets are in; see
// [Options] for which to pick.
//
// The returned Volume is safe for concurrent use.
func Open(reader io.ReaderAt) (*Volume, error) {
	return OpenWithOptions(reader, Options{})
}

// OpenVolumeFromPath opens an XFS volume from a filesystem path.
//
// This is a convenience wrapper around os.Open and [Open]. The returned volume
// owns the underlying file handle, and [Volume.Close] will close it. Use
// [OpenVolumeFromPathWithOptions] for an image whose filesystem does not start
// at byte 0.
//
// Raw device access generally requires elevated privileges: run as
// Administrator on Windows and use a path such as \\.\PhysicalDrive0, or read
// a block device such as /dev/sda1 on Linux.
func OpenVolumeFromPath(path string) (*Volume, error) {
	return OpenVolumeFromPathWithOptions(path, Options{})
}
