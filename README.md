# libxfs

Thread-safe, forensics-friendly XFS parsing in pure Go.

libxfs reads XFS volumes and disk images with strong validation, typed errors,
and an API designed for tooling, incident response, and data recovery workflows.

## Why libxfs

- Pure Go parser with zero external runtime dependencies
- Concurrency-safe volume APIs for parallel reads
- Corruption-aware parsing with strict bounds checks
- Typed errors with context (`errors.Is` / `errors.As` friendly)
- Practical path-based and inode-based APIs for common workflows
- Built-in support for fragmentation analysis and deleted directory artifact
  scanning
- Self-checking completeness: reconciles a directory walk against every inode
  the filesystem has allocated, and surfaces the ones no directory reaches
- Byte-accurate location: resolves a file's extents to volume offsets, unpacking
  the allocation group XFS hides in every block number
- Reads the XFS log, down to the buffers, inodes and extents each transaction
  touched, for a changed-block list that needs no tree walk

## Installation

```bash
go get github.com/aoiflux/libxfs
```

## Go Version

- Requires Go 1.21+
- Tested on Go 1.21 through current stable, on Linux, Windows and macOS

## Quick Start

```go
package main

import (
	"fmt"
	"log"

	"github.com/aoiflux/libxfs"
)

func main() {
	vol, err := libxfs.OpenVolumeFromPath("disk.img")
	if err != nil {
		log.Fatal(err)
	}
	defer vol.Close()

	sb := vol.Superblock()
	fmt.Printf("XFS v%d block=%d inode=%d root=%d\n",
		sb.FormatVersion,
		sb.BlockSize,
		sb.InodeSize,
		sb.RootDirectoryInodeNumber,
	)

	entries, err := vol.ListRootDirectoryEntries()
	if err != nil {
		log.Fatal(err)
	}
	for _, e := range entries {
		fmt.Printf("%s -> inode %d\n", e.Name, e.InodeNumber)
	}
}
```

## Feature Support

Implemented:

- Superblock parsing and validation, including the v5 feature words
- 64-bit "bigtime" inode timestamps and 64-bit (`nrext64`) extent counters
- AGI and inode-btree driven inode lookup
- Inode parsing (v1/v2/v3 layouts)
- Data reads from inline, extent-list, and extent-btree-backed forks
- Attribute fork parsing and xattr listing
- Short-form and block-based xattrs (including remote values)
- Directory listing for every XFS directory layout:
  - short-form inline directories
  - block-format directories (`XD2B` / `XDB3`)
  - leaf, node and btree directories, walked across all data blocks
  - directory blocks larger than the filesystem block size (`sb_dirblklog > 0`)
- Directory entry file types (ftype) and parent-inode recovery
- Path resolution and file reads by absolute path
- File extraction support via example tooling
- Fragmentation analysis APIs
- Directory forensics APIs (active entries, deleted slots, carved deleted
  candidates)
- Configurable base offset, for a reader that covers more than the filesystem
- Capability introspection read from this volume's own superblock, so v4 and v5
  images never report the same answers
- Versioned JSON reports carrying a schema version and producing-library
  provenance

Current limitations:

- Directory lookups walk data blocks linearly; the leaf/node hash index is not
  used to accelerate path resolution on very large directories
- Deleted entry recovery uses heuristic carving and is explicitly labelled
  probabilistic output (see Directory Forensics below)
- Write support is intentionally out of scope (read-only parsing library)

## API Highlights

Volume-level:

- `Open(reader io.ReaderAt) (*Volume, error)`
- `OpenWithOptions(reader io.ReaderAt, options Options) (*Volume, error)`
- `OpenVolumeFromPath(path string) (*Volume, error)`
- `OpenVolumeFromPathWithOptions(path string, options Options) (*Volume, error)`
- `(*Volume).BaseOffset() int64`
- `(*Volume).Close() error`
- `(*Volume).Superblock() Superblock`
- `(*Volume).Capabilities() Capabilities`
- `(*Volume).GetRootInode() (*Inode, error)`

Inode/path access:

- `(*Volume).OpenInode(inodeNumber uint64) (*Inode, error)`
- `(*Volume).OpenInodeByPath(path string) (*Inode, error)`
- `(*Volume).ResolveInodeByPath(path string) (uint64, error)`

Directory and file reads:

- `(*Volume).Walk(ctx context.Context, rootInode uint64, fn WalkFunc) error`
- `(*Volume).WalkRoot(ctx context.Context, fn WalkFunc) error`
- `(*Volume).WalkWithOptions(ctx context.Context, rootInode uint64, options WalkOptions, fn WalkFunc) ([]ReportAnomaly, error)`
- `WalkOptions.Strict`, `WalkOptions.OnSkip func(path string, entry DirectoryEntry, reason SkipReason, err error) error`,
  the `Skip*` reasons and the `WalkAnomaly*` codes (see [Walk guarantees](#walk-guarantees))
- `(*Volume).OpenInodeReader(inodeNumber uint64) (io.ReaderAt, error)`
- `(*Volume).OpenInodeReaderByPath(path string) (io.ReaderAt, error)`
- `(*Volume).ListDirectoryEntries(inodeNumber uint64) ([]DirectoryEntry, error)`
- `(*Volume).ListDirectoryEntriesByPath(path string) ([]DirectoryEntry, error)`
- `(*Volume).ListRootDirectoryEntries() ([]DirectoryEntry, error)`
- `(*Volume).ListDirectoryEntriesWithOptions(inodeNumber uint64, options DirectoryScanOptions) (DirectoryListing, error)`
- `(*Volume).DirectoryParentInode(inodeNumber uint64) (uint64, error)`
- `(*Volume).DirectoryParentInodeByPath(path string) (uint64, error)`
- `(*Volume).ReadInodeData(inodeNumber uint64, p []byte, off int64) (int, error)`
- `(*Volume).ReadFileData(inodeNumber uint64) ([]byte, error)`
- `(*Volume).ReadFileDataByPath(path string) ([]byte, error)`

xattrs:

- `(*Volume).ListInodeExtendedAttributes(inodeNumber uint64) ([]ExtendedAttribute, error)`

Locating data on the medium:

- `(*Volume).FileSystemBlockOffset(fileSystemBlock uint64) (int64, error)`
- `(*Volume).DataRuns(ctx context.Context, inodeNumber uint64) ([]ByteRange, error)`
- `(*Volume).DataRunsByPath(ctx context.Context, path string) ([]ByteRange, error)`
- `(*Volume).AttributeRuns(ctx context.Context, inodeNumber uint64) ([]ByteRange, error)`
- `(*Volume).AttributeRunsByPath(ctx context.Context, path string) ([]ByteRange, error)`

The log:

- `(*Volume).LogRecords(ctx context.Context) ([]LogRecord, error)`
- `(*Volume).LogRecordsWithOptions(ctx context.Context, options LogOptions) (LogScan, error)`
- `(*Volume).LogTransactions(ctx context.Context) ([]LogTransaction, error)`
- `(*Volume).LogTransactionsWithOptions(ctx context.Context, options LogOptions) (LogTransactionScan, error)`
- `(*Volume).ChangedByteRanges(ctx context.Context) ([]ByteRange, error)`
- `(*Volume).ChangedInodes(ctx context.Context) ([]uint64, error)`

Forensics:

- `(*Volume).AnalyzeInodeFragmentation(inodeNumber uint64) (FragmentationReport, error)`
- `(*Volume).AnalyzeInodeFragmentationByPath(path string) (FragmentationReport, error)`
- `(*Volume).ScanDirectoryRecords(inodeNumber uint64) ([]DirectoryRecord, error)`
- `(*Volume).ScanDirectoryRecordsByPath(path string) ([]DirectoryRecord, error)`
- `(*Volume).ScanDirectoryRecordsWithOptions(inodeNumber uint64, options DirectoryScanOptions) (DirectoryListing, error)`
- `(*Volume).ScanDirectoryRecordsByPathWithOptions(path string, options DirectoryScanOptions) (DirectoryListing, error)`
- `(*Volume).VerifyDirectoryIndex(inodeNumber uint64) (DirectoryIndexReport, error)`
- `(*Volume).VerifyDirectoryIndexByPath(path string) (DirectoryIndexReport, error)`
- `(*Volume).VolumeIntegrityReport() (VolumeIntegrityReport, error)`
- `(*Volume).InodeForensicReport(inodeNumber uint64) (InodeForensicReport, error)`
- `(*Volume).InodeForensicReportByPath(path string) (InodeForensicReport, error)`
- `(*Volume).DirectoryArtifactReport(inodeNumber uint64) (DirectoryArtifactReport, error)`
- `(*Volume).DirectoryArtifactReportByPath(path string) (DirectoryArtifactReport, error)`
- `(*Volume).Report() (*XFSReport, error)`
- `(*Volume).ReportWithOptions(options ReportOptions) (*XFSReport, error)`

Completeness and unreachable inodes:

- `(*Volume).EnumerateAllocatedInodes(ctx context.Context, options InodeEnumerationOptions) (InodeEnumeration, error)`
- `(*Volume).WalkInodeChunks(ctx context.Context, options InodeEnumerationOptions, fn func(InodeChunk) error) (InodeEnumeration, error)`
- `(*Volume).InodeCompletenessReport(ctx context.Context, options InodeCompletenessOptions) (InodeCompletenessReport, error)`
- `(*Volume).UnlinkedInodes(ctx context.Context) ([]UnlinkedInode, []ReportAnomaly, error)`
- `(*Volume).AllocationGroupCount() int`
- `(*Volume).AllocationGroupInodeInfo(index int) (InodeInformation, error)`
- `Superblock.AllocatedInodes() uint64`, `Superblock.MetadataInodeNumbers() []uint64`

## Locating data on the medium

An `Extent` describes a file's layout in XFS filesystem block numbers, and those
are not linear addresses. The allocation group is packed into the high bits, and
the stride between groups on disk is `sb_agblocks`, not the power of two those
bits imply. Multiplying a block number by the block size therefore names a place
the data is not — for every allocation group above the first. Group zero is the
one case where the naive answer is right, which is exactly why the mistake
survives testing on small images.

`DataRuns` does the conversion across a whole file:

```go
runs, err := volume.DataRuns(ctx, inodeNumber)
if err != nil {
	return err
}
for _, run := range runs {
	if run.IsSparse && !run.IsUnwritten {
		continue // a hole occupies nothing
	}
	fmt.Printf("%d: %d..%d\n", run.FileOffset, run.StartOffset, run.EndOffset)
}
```

It returns the same ranges as `InodeForensicReport`, without that call's
per-file checksum verification, extended-attribute enumeration and fragmentation
analysis, which makes it usable across millions of inodes. `AttributeRuns` does
the same for the attribute fork, and `FileSystemBlockOffset` converts a single
block number.

Each run carries two positions. `StartOffset` and `EndOffset` say where it lives
on the medium; `FileOffset` says where it sits inside the file. Read `FileOffset`
rather than accumulating `LengthBytes` across the slice: the two agree for a
regular file's data fork, which is hole-filled and gap-free, and disagree for a
directory's data fork and for an attribute fork, which are sorted but not
gap-free. `LengthBytes` covers whole filesystem blocks, so the last run of a file
extends past `di_size` into block slack.

### Where the offsets point

Every byte offset the library reports is a position in the reader the volume was
opened on, shifted by `Options.BaseOffset`. Left at its default of `0`, offsets
are volume-relative - correct when the reader covers exactly the filesystem.

That is silently wrong when the reader covers a partition of a larger image and
the offsets will be compared against anything expressed in whole-image terms:
the two are then off by the partition start, and the comparison produces a
confident wrong answer rather than an error. Open with a base offset instead:

```go
volume, err := libxfs.OpenWithOptions(image, libxfs.Options{
	BaseOffset: partitionStart,
})
```

Reading an `io.SectionReader` over the partition with a zero base offset reads
exactly the same filesystem; the only difference is which coordinate system the
reported offsets are in. Pick the one matching whatever they will be compared
against. `FileOffset` is unaffected either way, being a position inside the file
rather than on the medium.

### What the volume can record

`Capabilities()` reports what this volume's format records, as opposed to what it
happens to contain - so that a field XFS never stores is not mistaken for one
this volume merely lacks:

```go
capabilities := volume.Capabilities()
if !capabilities.CreationTimes {
	// This is a v4 filesystem. No file on it has a birth time, so a missing
	// one is not evidence of anything.
}
```

Most of it is volume state rather than a format constant: v4 and v5 differ on
birth times and metadata checksums, and within v5 the superblock feature words
decide sparse inodes, reflink, the separate metadata UUID and the rest. Each
field's doc comment says which it is and where it was read from.

An unwritten extent keeps its offset even though it reads as zeros: it occupies
real blocks whose previous contents may still be on the medium. A hole has no
location, and is reported with no offset at all.

## The log

The log is what the filesystem wrote down before it wrote anything else, so it
is the one place that records what changed rather than only what is:

```go
ranges, err := volume.ChangedByteRanges(ctx)   // spans of the volume rewritten
inodes, err := volume.ChangedInodes(ctx)       // inodes modified
```

`LogRecords` returns the raw record sequence, and `LogTransactions` reassembles
the transactions spread across it, down to the items naming changed buffers,
inodes, newly created inode chunks and freed extents.

Four properties matter before relying on it:

- **The log is circular.** It holds recent history only, and records from an
  earlier pass around it survive in the gaps. Those are returned too, ordered by
  `LSN`, because a stale record is still something the filesystem wrote.
- **An uncommitted transaction is not a change.** A transaction with no commit
  region was in flight when the image was captured and never took effect. It is
  reported and marked, and excluded from `ChangedByteRanges`.
- **There are no timestamps.** An XFS log record carries a log sequence number —
  a cycle and a block — and no wall-clock time. Records can be ordered exactly
  against each other and cannot be dated. A journal such as ext4's jbd2 supports
  questions this one does not.
- **Most of a log is not records.** `mkfs.xfs` stamps an empty header into every
  block of a fresh log, so that the kernel's head-and-tail search reads something
  well-formed wherever it looks. Those blocks carry cycle zero, which no written
  record ever does, and are counted in `LogScan.ClearedBlocks` rather than
  returned — the difference between a log that was quiet and one whose records
  were overwritten.

The log is read, never replayed. An unmount record in the log is also direct
evidence that the image was captured after a clean unmount rather than from a
running or crashed system.

## Walk guarantees

A walk that steps over part of a volume and still returns nil is worse than one
that fails: compared with another capture, the missing part reads as deleted.
`WalkWithOptions` offers two guarantees against that. (`Walk` and `WalkRoot`
discard the anomalies, so use `WalkWithOptions` whenever completeness matters.)

**Strict.** With `WalkOptions.Strict` set, a walk either delivers every entry
reachable from its root or returns an error naming the path it could not read.
The one early stop that still returns nil is `MaxEntries`, which the caller
asked for.

**OnSkip.** Without `Strict`, a walk carries on past what it cannot read.
`WalkOptions.OnSkip` is then called once for every omission, with the path, the
entry (`InodeNumber` is always set, the root's included), a `SkipReason` and,
where a read failed, the error itself:

| Reason | Entry delivered? | Children delivered? | `err` | Anomaly code | Refused by `Strict`? |
| --- | --- | --- | --- | --- | --- |
| `SkipInodeUnreadable` | no | no: never discovered | the `OpenInode` error | `INODE_OPEN_FAILED` | yes |
| `SkipReadError` | yes (the walk root never is) | none, not even those from intact blocks | the listing error | `DIRECTORY_LIST_FAILED` | yes |
| `SkipRevisit` | as under its first path | as under its first path | nil | none | no |
| `SkipEntryLimit` | no, nor anything after it | no | nil | `MAX_ENTRIES_REACHED` | no |

```go
root := vol.Superblock().RootDirectoryInodeNumber
anomalies, err := vol.WalkWithOptions(ctx, root, libxfs.WalkOptions{
    OnSkip: func(path string, entry libxfs.DirectoryEntry, reason libxfs.SkipReason, err error) error {
        if reason == libxfs.SkipRevisit {
            return nil // a further name of a hard-linked file
        }
        log.Printf("left out %s (inode %d): %s: %v", path, entry.InodeNumber, reason, err)
        return nil // carry on; any error stops the walk and is returned unchanged
    },
}, func(path string, parentInode uint64, entry libxfs.DirectoryEntry) error {
    return nil
})
// err is nil unless a callback or ctx stopped the walk; anomalies is empty
// only if nothing but revisits was left out.
```

- **A revisit is not an anomaly.** A valid volume produces one for every
  further name of a hard-linked file. It is reported so that a caller can
  account for every name. Every other reason also appears once in the returned
  anomalies, whose codes are exported as `WalkAnomalyInodeOpenFailed`,
  `WalkAnomalyDirectoryListFailed` and `WalkAnomalyMaxEntriesReached`.
- **A directory is never delivered in part.** Delivering the children read from
  intact blocks would make the rest look deleted, so a failed listing delivers
  none of them and says so once.
- **A listing fails whenever it cannot be shown whole**: a block that will not
  read or parse, and also an extent map that has lost or misplaced a block,
  which reads like a freed one. [Damaged directories](#damaged-directories)
  lists the cases.
- **The callback belongs to its walk.** Nothing is kept on the `Volume`, so
  concurrent walks never see each other's skips.
- **To learn afterwards what became of an inode left out**, `OpenInode` returns
  nil when it is allocated, `ErrInodeNotFound` when it is not,
  `ErrInvalidInodeNumber` when the number names no inode the volume can hold,
  and any other error when it cannot be read.

## Completeness

A directory walk answers "what can be reached from the root", which is not the
same question as "what does this volume hold". An inode unlinked while a process
still held it open, or one whose parent directory entry was lost, is allocated
and fully readable but appears in no directory. A tree walk cannot see it, and
cannot tell you that it failed to.

`EnumerateAllocatedInodes` reads the per-allocation-group inode B+trees — the
filesystem's own record of which inodes exist — so it returns the complete set
regardless of reachability. `InodeCompletenessReport` reconciles that set
against a walk of the tree:

```go
report, err := volume.InodeCompletenessReport(ctx, libxfs.InodeCompletenessOptions{})
if err != nil {
    return err
}

fmt.Print(report.Summary())
for _, orphan := range report.Orphans {
    fmt.Println(orphan.InodeNumber, orphan.Class, orphan.Size)
    data, _ := volume.ReadFileData(orphan.InodeNumber) // still entirely readable
    _ = data
}
```

Every allocated inode is placed in exactly one of four classes:

| Class            | Meaning                                                                     |
| ---------------- | --------------------------------------------------------------------------- |
| `reachable`      | Some path from the root leads to it.                                          |
| `metadata`       | The filesystem allocated it for itself (realtime bitmap/summary, quota files). Unreachable by design. |
| `unlinked`       | On an AGI unlinked chain: deleted while a process still had it open. The filesystem itself records the deletion. |
| `unreferenced`   | Allocated, not metadata, on no chain, and named by no reachable directory. Something was lost. |

`report.Balanced` is the verdict. It is true only when those four add up to what
the allocation group headers say the volume holds, which is what lets a file
listing be presented as complete rather than merely as what was found. When it
is false, `report.Anomalies` says what did not reconcile, and no completeness
claim should be made.

Three points worth knowing:

- **`metadata` is not a finding.** Treating unreachable as synonymous with
  deleted would report the quota and realtime inodes as recoverable deleted
  files on every volume that has them.
- **`unlinked` outranks inference.** An inode on an AGI chain was deleted, and
  the filesystem says so. An `unreferenced` inode might have been deleted, or
  might have lost the directory that named it; the two are not conflated.
- **The superblock is not the standard.** `sb_icount` and `sb_ifree` are lazily
  maintained on most filesystems and are only written on a clean unmount, so on
  an image captured from a running system they are stale. They are compared and
  reported, but disagreement is judged against `agi_count`/`agi_freecount`,
  which are updated transactionally. See `Superblock.LazySuperblockCounters()`.

Reconciliation walks every allocation group's inode B+tree, so `Report()` omits
it unless `ReportOptions.IncludeInodeCompleteness` asks for it. On a volume with
very many inodes, `WalkInodeChunks` streams instead of materialising the set.

Where an allocation group's inode B+tree cannot be walked at all,
`InodeEnumerationOptions.BestEffort` falls back to a linear scan for inode
chunks. That result is labelled `chunk_scan`, and any report built on it is
marked unbalanced: it is evidence, not proof.

## Directory Forensics

`ScanDirectoryRecords` returns active entries, free-space runs and carved
candidates together. **Confidence alone is not a safe gate**: an intact active
entry and a strong carve candidate can both be `high`. Switch on `Kind`, or use
the helpers.

| Kind | Meaning | Safe to present as fact |
| --- | --- | --- |
| `RecordKindActive` | Parsed from intact directory framing | Yes |
| `RecordKindFreeSlot` | Reclaimed space; carries no name or inode number | Not an entry at all |
| `RecordKindCarved` | Pattern-matched inside reclaimed space | No — candidate only |

```go
listing, err := vol.ScanDirectoryRecordsWithOptions(ino, libxfs.DirectoryScanOptions{
    BestEffort: true, // keep what parsed, report anomalies, instead of failing
})

for _, r := range listing.Records {
    switch {
    case r.IsVerified():
        // Fact: an active entry.
    case r.IsProbabilistic():
        // Candidate: may be stale, partial, or a coincidental byte pattern.
        // r.Confidence and r.ConfidenceReasons explain how strong the match is.
    }
}
```

`ConfidenceReasons` carries machine-readable evidence codes (for example
`tag_matches_offset`, `name_printable`, `aligned_offset`, `ftype_valid`) so
forensic output can show its reasoning rather than assert a verdict.

Every record is addressable within the directory stream via `BlockIndex` and
`LogicalOffset`; `Offset` is only meaningful within its own directory block.

### Directory index verification

Leaf and node format directories carry a hash index alongside their entries.
The kernel maintains both together, so disagreement between them means
something modified the directory without maintaining both.

```go
report, err := vol.VerifyDirectoryIndex(ino)
if err == nil && report.HasIndex && !report.Consistent() {
    // report.MissingFromIndex, report.HashMismatches, report.DanglingIndexEntries
}
```

Directories with no index — short-form and single-block — report `HasIndex`
false and are consistent by definition. Path resolution uses the index when it
is present and falls back to a linear walk whenever it is absent, unreadable,
or inconsistent; an index never reduces what can be recovered.

### Damaged directories

A directory is a sequence of independently framed blocks, so damage to one says
nothing about the others. An unreadable or unrecognisable block costs only
itself: the scan records an anomaly, continues through the remaining blocks, and
returns everything it recovered **alongside** the error. Discarding the rest
would silently remove the whole subtree beneath that directory from a recursive
walk.

`BestEffort` additionally resynchronises *within* a damaged block, recovering
entries either side of the damage instead of stopping at the first bad framing.

A hole is not damage. XFS punches freed data blocks out of a directory, and an
unmapped block reads as zeros, so the scan passes over it quietly, once the
directory's hash index agrees that no entry lives there. A block whose extent
record was lost looks exactly like a hole, and the index, which names the
block of every live entry, is what tells them apart. A hole where the index
names entries is `directory_indexed_block_missing`; a hole in a directory whose
index cannot be read is `directory_hole_unverified`. A directory with no hole
never reads its index.

Every other kind of damage to the extent map fails the listing the same way:

| Code | What it means |
|---|---|
| `directory_block_zeroed` | A block mapped to disk holds only zeros. Every directory block starts with a magic number, so it was never one that was written, and whatever entries it held are gone. |
| `directory_first_block_missing` | Nothing maps block 0, which holds `.` and `..` and is never freed. |
| `directory_data_out_of_range` | Data is mapped past `di_size` in the data space, or past the three 32 GiB spaces a directory uses. |
| `directory_data_beyond_volume` | Data is mapped past the end of the volume. |

Because entries are returned with the error, check both:

```go
listing, err := vol.ListDirectoryEntriesReport(ino)
// listing.Entries is usable even when err != nil.
if errors.Is(err, libxfs.ErrDirectoryTruncated) {
    // A safety cap was reached; the listing is a prefix, not the directory.
}
for _, a := range listing.Anomalies { /* what was skipped, and why */ }
```

`ListDirectoryEntries` returns only the entries, so it cannot distinguish a
complete listing from a partial one — use `ListDirectoryEntriesReport` when
completeness matters. `MaxBlocks` and `MaxEntries` bound the work and set
`Truncated`; when the *default* caps are what stopped the scan the error is
`ErrDirectoryTruncated`, since a caller who did not ask for a cap has no other
way to know one exists.

### Deleted entry recovery

Carved candidates come from entry bytes that survive inside reclaimed space.
What survives is decided by XFS, not by this library: freeing an entry writes a
free-run header over the first four bytes of the record, destroying that entry's
inode number, while entries behind it in a coalesced run keep their bytes
intact.

So recall is a property of the image, not a guarantee. On the regression corpus,
deleting two contiguous runs of 40 entries recovers 78 of the 80 names — each
run loses exactly the record whose header was overwritten. Isolated single
deletions typically recover nothing, and this is expected rather than a defect.

Soundness is the part that is guaranteed and tested: a deleted name is never
reported as a live entry, a live entry is never missing, and a carved record is
never presented as fact.

## Filesystem Features

v5 filesystems record feature flags that change the on-disk layout. libxfs reads
them and adapts; an image carrying an incompatible feature it does not understand
is refused rather than silently misparsed.

```go
sb := vol.Superblock()
sb.HasBigTimestamps()     // 64-bit nanosecond timestamps (mkfs default since 2021)
sb.HasLargeExtentCounts() // nrext64: 64-bit extent counters
sb.NeedsRepair()          // filesystem was left needing repair; treat metadata with suspicion
```

Timestamps matter most here. A bigtime timestamp decoded as the legacy format
yields a date roughly 27 years early, which is plausible enough to pass
unnoticed, so `Inode.HasBigTimestamps` records which encoding was used.

## Reports

`Report()` produces a single JSON document describing a volume. Because such a
document outlives the program that wrote it and is read back by tools built
separately, it says what it is before it says anything else:

```go
report, err := volume.Report()
if err != nil {
	return err
}
fmt.Println(report.SchemaVersion)                // 1
fmt.Println(report.Provenance.LibraryVersion)    // the libxfs release that wrote it
fmt.Println(report.GeneratedAt)                  // when
```

`schema_version` describes the *document*; `provenance` describes how the
document was produced. A consumer needs the first before it can trust where to
find the second, which is why the version sits at the report root rather than
inside provenance. Check it before interpreting any nested shape.

It is incremented when a field is removed, renamed, or changes meaning - anything
that could make a consumer written against an earlier version read a document
wrongly. Adding a field does not increment it, so a consumer that ignores unknown
keys is unaffected by one. `ReportSchemaVersion` is the value this build writes;
`Version` is the library release, and the two move independently.

Keys are `snake_case` throughout, with two documented exceptions: each file's
`fragmentation` object and each directory artifact's `records` array encode in Go
field names, because those two structs have never carried tags. Correcting them
would change the shape of every report libxfs has produced, so it is held for a
release that says so and moves `ReportSchemaVersion` with it.

## Error Handling

libxfs uses wrapped typed errors so callers can reliably inspect failures.

```go
if _, err := vol.ResolveInodeByPath("/nope"); err != nil {
	if errors.Is(err, libxfs.ErrInodeNotFound) {
		// path component not found
	}

	var pErr *libxfs.ParseError
	if errors.As(err, &pErr) {
		fmt.Printf("parse field=%s offset=%d\n", pErr.Field, pErr.Offset)
	}
}
```

## Examples

See [examples/README.md](examples/README.md) for full details.

Available examples:

- `examples/basic`: open volume, show metadata, list root directory
- `examples/traverse`: recursive traversal with depth control
- `examples/xattrs`: list inode extended attributes
- `examples/inode_read`: read bytes from inode data stream
- `examples/extract`: extract a file by absolute XFS path
- `examples/fragmentation`: report file fragmentation and logical holes
- `examples/forensics`: inspect active/deleted directory records and carved
  candidates
- `examples/report`: build structured forensic report output (JSON + summary)
- `examples/dirscan`: scan a large or damaged directory with best-effort
  recovery, separating verified entries from carved candidates
- `examples/completeness`: reconcile the walk against every allocated inode and
  list — and optionally extract — the ones no directory reaches

Run one example:

```bash
cd examples/basic
go run . <xfs_volume_or_image>
```

## Platform Notes

Raw volume access usually requires elevated privileges.

Windows:

- Run terminal as Administrator
- Use paths like `\\.\\C:` or `\\.\\PhysicalDrive0`

Linux:

- Use block-device paths like `/dev/sda1`
- Prefer read-only / forensic-safe acquisition workflows

Disk image files are supported on all platforms.

## Development

Run checks:

```bash
go test ./...
go vet ./...
```

Conformance tests can be run against a real XFS image. They are skipped unless
an image is supplied:

```bash
LIBXFS_TEST_IMAGE=/path/to/xfs.dd go test ./...
```

Among them, `TestImageWalkIsComplete` reconciles that image's directory walk
against its own inode accounting and reports whether the file listing is the
whole filesystem — and if not, how many inodes are missing from it and why. It
needs no mount, no root and no `xfsprogs`, so it is the quickest way to put a
number on an acquired image:

```bash
LIBXFS_TEST_IMAGE=/path/to/image.dd go test -run TestImageWalkIsComplete -v .
```

Synthetic fixtures only prove the parser agrees with its author's reading of the
format. Testing against an image from `mkfs.xfs` is what catches a
misunderstanding shared by both the parser and its fixtures.

### Walk completeness

A directory walk that returns plausible results is not the same as one that
returns every entry. Establishing completeness needs an oracle that shares no
code with this library, so `tools/corpus/` builds one.

`tools/corpus/mkcorpus.sh` creates a corpus of real images spanning every
directory format — short-form, block, leaf and node, each with both
extent-mapped and b+tree-mapped data forks — plus leaf- and node-format
directories with data blocks freed from their middle, punched holes, sparse and
preallocated files, hardlinks, device nodes, 255-byte and non-ASCII names,
1 KiB/4 KiB/16 KiB geometries, v4 and v4-without-ftype images, eight-allocation-
group and sparse/dense inode-chunk images, one image with a directory block
deliberately destroyed, one with a recorded set of entries deleted from a live
directory, one snapshotted while three files were deleted but still open, and
one snapshotted with its log still holding the records of recent work.

That last case is the only way to get a populated AGI unlinked list: processing
those chains is part of unmounting, so the image is frozen and copied with the
file descriptors still held. It is the one image in the corpus containing inodes
that hold data and that no directory names at all.

The log case exists because neither `mkfs.xfs` nor a clean unmount leaves
anything in the log worth reading. It uses the same freeze-and-snapshot trick as
the orphan case: quiescing pushes the transactions out to disk, and the image is
copied while still mounted, so what reaches the snapshot is the log as a running
system had it.

`tools/corpus/mkoracle.sh` describes each image twice: once through a read-only
kernel mount, and once through `xfs_db`, which needs neither a mount nor kernel
XFS support. The two are checked against each other before either is used to
judge libxfs. The second oracle is what covers v4 images, which kernels built
without `CONFIG_XFS_SUPPORT_V4` refuse to mount at all. The log gets a third:
`xfs_logprint`, which is an independent implementation of the same record
framing, including the cycle-data unstuffing and the record checksum.

The reverse gap exists too, on exactly one case. `xfs_db`'s `blockget` stops part
way through a filesystem it considers damaged, and an inode that no directory
references counts as damage, so on the orphan image it names a handful of inodes
and gives up. Its name table is recorded as truncated and only the kernel's walk
is used for that case; the superblock fields and allocation group headers
`xfs_db` produces come from different code paths and are unaffected, so it still
corroborates the inode accounting there.

Both describe what a walk should find. The inode accounting — `sb_icount`,
`sb_ifree`, and every allocation group's `agi_count`, `agi_freecount` and
`agi_unlinked` — answers the different question of how many inodes exist at all,
and is what the completeness reconciliation is measured against. Where the
kernel offers `xfs_io -c bulkstat`, that enumeration is captured too: it
iterates the inode B+trees inside the kernel and is blind to the directory tree,
which makes it the only external oracle answering the same question
`EnumerateAllocatedInodes` does.

Building the corpus needs Linux, root and `xfsprogs`:

```bash
sudo apt install xfsprogs attr
sudo bash tools/corpus/mkcorpus.sh
sudo bash tools/corpus/mkoracle.sh
bash tools/corpus/runtests.sh
sudo bash tools/corpus/mkfixtures.sh
```

`mkfixtures.sh` runs last and only once the oracle tests have passed, because
what it commits is their verdict. On Windows the whole sequence runs under
WSL2, whose kernel has XFS built in. `sudo` there wants a password no scripted
run can answer, so reach for root directly instead:

```powershell
wsl -d ubuntu -u root -- bash /mnt/c/path/to/libxfs/tools/corpus/mkcorpus.sh
```

The tests compare the walk against the oracle path by path and directory by
directory, attribute any shortfall to the on-disk format of the directory that
should have produced it, verify each directory's hash index against its own data
blocks, and check every file's contents against the kernel's digest.

### Committed fixtures

The corpus itself is not committed, but its conclusions are. `testdata/corpus/`
holds a manifest per case recording what the oracle determined that image
contains: total paths, per-directory entry counts, on-disk formats, digests over
the exact set of paths, inode numbers, kinds and sizes, and the inode accounting
— `sb_icount`, `sb_ifree`, the per-allocation-group counts, the filesystem's own
reserved inodes, any unlinked chain heads, and how many inodes fall into each of
the four completeness classes. They are small, reviewable text, so a change to
one is a visible change in what the library is expected to find.

The per-class counts are checked separately from the total on purpose. A
regression that moved inodes between classes while leaving the sum correct would
reconcile perfectly and still be presenting live files as deleted.

The accounting is what makes the completeness claim portable: the corpus tests
establish it on Linux with root and `xfsprogs`, and these numbers carry the same
conclusion to a plain `go test` anywhere.

The images those manifests describe are **not** committed — each is a megabyte
or more of binary. Rebuild them from the corpus with:

```bash
sudo bash tools/corpus/mkfixtures.sh
```

This writes a metadata-only copy of each image, produced with `xfs_metadump`,
next to its manifest. Name cases (`mkfixtures.sh sf node`) to rebuild only
those; every other image and manifest is left as it was. Once built, `go test ./...` checks them on any platform
with no corpus, no root and no `xfsprogs`. Cases whose image has not been built
are skipped, so the suite passes on a fresh checkout.

The fixtures assert structure — paths, inode numbers, kinds, sizes,
per-directory counts and on-disk formats — and never file contents, because
`xfs_metadump` zeroes file data by design. Contents are checked against the
kernel by the corpus tests.

## Project Status

Core parsing features and forensic helper APIs are implemented and tested,
including validation against real `mkfs.xfs` images, with ongoing hardening
around malformed metadata and edge-case directory layouts.
