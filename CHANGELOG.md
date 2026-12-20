# Changelog

All notable changes to this project are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and the project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

Nothing yet.

## [0.5.0] - 2026-12-20

A walk no longer loses part of a volume without saying so. The Go API is
additive. A healthy volume walks and lists exactly as it did in 0.4.1: the same
entries, in the same order, with the same anomalies. Its report changes in one
way only: on a v5 volume it no longer calls every checksum corrupt (XFS-7).
Every other change is on damaged images, where damage that used to list as a
complete directory is now an error, and where one flipped bit could make a read
never return.

**The walk contract.** With `WalkOptions.Strict` set, a walk either delivers
every entry reachable from its root or returns an error naming the path it
could not read. The one early stop that still returns nil is `MaxEntries`,
which the caller asked for. With `WalkOptions.OnSkip` set, the walk calls it
once for every omission: an inode that would not open, a directory whose
listing failed, a further name of an inode already reached, and the entry cap.
Each call carries the path, the inode number, a `SkipReason` and, where a read
failed, the error as a value. Returning an error from `OnSkip` stops the walk,
and that error is returned unchanged. Every reason except `SkipRevisit` also
appears once in the anomalies `WalkWithOptions` returns. A revisit is not an
anomaly, because a valid volume produces one for every further name of a
hard-linked file; it is reported so that a caller can account for every name.

### Added

- **`WalkOptions.OnSkip` and `SkipReason`.** The callback and the reason names
  follow libfat and libxfat: `SkipInodeUnreadable`, `SkipReadError`,
  `SkipRevisit` and `SkipEntryLimit`. Each reason's doc comment says what is
  delivered and what is left out. libxfs never delivers part of a directory:
  when a listing fails, none of the directory's children are passed, not even
  those read from intact blocks. It therefore has no counterpart to libxfat's
  `SkipPartialRead`. The callback belongs to one walk and nothing is kept on
  the `Volume`, so concurrent walks never see each other's skips.
- **`WalkAnomalyInodeOpenFailed`, `WalkAnomalyDirectoryListFailed` and
  `WalkAnomalyMaxEntriesReached`** (XFS-2) name the three codes a walk
  records, which were string literals. Their values are unchanged, and so are
  reports.
- **`OpenInode` documents the states its error tells apart:** allocated (nil),
  not allocated (`ErrInodeNotFound`), not an inode this volume can hold
  (`ErrInvalidInodeNumber`), and unreadable (any other error). The behaviour
  is not new; a test now pins it.

### Changed

- **A mapped directory block of zeros is damage, not a hole** (XFS-1). The
  scanner skipped every all-zero directory block as a hole. A real hole is
  unmapped: XFS punches freed data blocks out of a directory, and an unmapped
  block reads as zeros without any I/O. A block that is mapped to written disk
  blocks and still reads as zeros was never a directory block, since every one
  starts with a magic number. Damage puts one there, and so does a region of a
  sparse disk image that was never written. Its entries were dropped and the
  listing returned nil, so a single-block directory in that state listed as
  empty and every file in it read as deleted. The old default was the bug,
  which is why it changes. Now:
  - `ListDirectoryEntries`, and every listing built on it, returns a
    `ParseError` for `directory_block_zeroed` wrapping `ErrInvalidInode`, with
    the entries from the intact blocks alongside it, as for any damaged block.
  - A `BestEffort` scan records a `directory_block_zeroed` anomaly with
    severity `error` instead.
  - A walk records `DIRECTORY_LIST_FAILED` for the directory and reports it to
    `OnSkip` as `SkipReadError`; a `Strict` walk returns the error.
  - A report records `DIRECTORY_LIST_FAILED`, and the orphan pass of the
    completeness report records `ORPHAN_DIRECTORY_UNREADABLE`, where both used
    to record nothing.
  - Path lookup still finds names in the directory's intact blocks. A name in
    the zeroed block returns the error instead of `ErrInodeNotFound`.

  An unmapped hole and an unwritten extent still list quietly.

### Fixed

- **A report called every checksum of a healthy v5 volume corrupt** (XFS-7,
  present since 0.2.0). XFS stores its metadata checksums little-endian, the one
  exception to its big-endian layout, and the report read the superblock's and
  every inode's big-endian. It also summed the superblock over 512 bytes, where
  XFS sums the whole sector, which differs on a volume with larger sectors.
  Every report on a v5 volume therefore said `superblock_crc_valid: false`,
  carried `VERIFY_SUPERBLOCK_CRC_MISMATCH` and a `VERIFY_INODE_CRC_MISMATCH` on
  every file, and failed with `ErrVerificationFailed` under
  `VerificationModeStrict`. With every inode flagged, one that had really been
  altered could not be told apart. Both checksums are now read as XFS writes
  them, over what XFS covers: a healthy v5 volume's report carries none of
  those anomalies, and a strict report succeeds. A v4 volume has no checksums,
  so its report is unchanged. The tests that should have caught this built
  their volumes without checksums, so they failed whichever way the field was
  read.
- **Directory data mapped past the end of the volume was never read**
  (XFS-1). The scan stops at the volume's capacity, a bound on a crafted
  `di_size`. On a valid volume that loses nothing, because XFS allocates
  directory data blocks at the lowest free logical block. A damaged extent map
  can still put a data block above it, and the kernel, which follows the map
  rather than the size, would list its entries. They vanished and the listing
  returned nil. The scan still stops at the capacity, but it now refuses
  instead: a `directory_data_beyond_volume` anomaly with severity `error`, and
  outside `BestEffort` a `ParseError` for that field, which a walk handles like
  any other listing failure. A `di_size` past the volume with nothing mapped
  above the capacity is still only the warning it was.
- **A read could spin forever on one flipped bit** (XFS-4, found by fuzzing
  in this release, present since before 0.4.1). A read that starts in a hole
  sized the hole by multiplying its length in blocks by the block size. An
  extent whose start lies 2^52 blocks on (4 KiB blocks), which one bit of an
  extent record's start offset produces, made that product wrap to zero, and
  the read never advanced. Every read of file data or directory blocks goes
  through that loop, so `ReadInodeData`, file readers, listings, walks and
  reports all hung, and a context could not stop them. A gap too long to
  measure in bytes is now taken for what it is: longer than any read.
- **A directory with its first block unmapped listed as empty** (XFS-5).
  Data block 0 holds `.` and `..`, which XFS never removes, so it is never
  freed. When its extent record was zeroed or moved away, the scan took it for
  a freed block: the directory's other blocks listed with no error, and a
  directory of one block listed as empty. It is now a
  `directory_first_block_missing` anomaly with severity `error` and, outside
  `BestEffort`, a `ParseError` for that field.
- **Directory data mapped where no directory block can be was never read**
  (XFS-5). `di_size` is one past the last data block, and a directory uses
  three 32 GiB spaces and nothing past them. A written block past `di_size` in
  the data space, or past the third space, comes from a damaged extent map, and
  its entries vanished. It is now a `directory_data_out_of_range` anomaly with
  severity `error` and, outside `BestEffort`, a `ParseError` for that field.
- **A lost middle data block passed for a freed one** (XFS-6). XFS frees a
  data block once nothing is left in it, so a hole in the middle of a directory
  is normal, and a block whose extent record was zeroed, or moved into the
  index spaces, looks exactly like one. When a leaf- or node-format directory
  has a hole, the scan now reads its hash index, which names the block of
  every live entry. An entry in a block with no data is a
  `directory_indexed_block_missing` anomaly; an index that cannot be read is a
  `directory_hole_unverified` one, carrying the index's own error. Both have
  severity `error` and, outside `BestEffort`, are returned as a `ParseError`
  for that field. A directory with no hole does not read its index, and a
  healthy one with a hole lists exactly as before. The index read is capped by
  the scan's own block cap, so no directory a scan can list is too large to
  check.

All three reach a walk as any other listing failure does: `DIRECTORY_LIST_FAILED`,
`SkipReadError` and a `Strict` error.

### Tests

- Every new regression test was seen failing on 0.4.1's code before its fix,
  the read that hung by running past a deadline. The damage fixtures are
  built in memory, and each damages exactly one structure: a zeroed
  block-format block, a zeroed data block, data mapped past the volume, a
  zeroed first extent record, a middle extent record zeroed or moved, data
  mapped past the directory spaces, an unrecognised block magic, an unreadable
  directory inode. Each must surface in three places at once: as an error under
  `Strict`, as one `OnSkip` call, and as one anomaly.
- `TestListDirectoryEntriesSkipsHoles` used a mapped block of zeros as its
  hole, so it pinned the bug above. It now punches out a real one, with a hash
  index that agrees, and a node-format index is checked the same way.
- The corpus fixture images are walked under `Strict`, and each walk must
  account for every path its committed manifest records, hard links included
  through `SkipRevisit`. The images are built by `tools/corpus` and are not in
  the repository, so this runs only where they have been built.
- None of those images held a leaf- or node-format directory with a freed
  data block. The `holes` case was meant to, but its deletions never emptied a
  whole block. `tools/corpus/mkcorpus.sh` gains a `freedblocks` case with one
  directory of each form, and `holes` now deletes a run that covers a whole
  block; its directory then shrinks from node form back to leaf form with the
  hole in place, a path to that shape the other case does not take. The build
  stops unless each of the three directories really has a freed block, in the
  form expected. Their manifests are committed with the others, both oracles
  agree with them, and the XFS-6 check now runs on blocks the kernel freed.
- The `sparse` case never held a sparse inode chunk, so the corpus tests
  passed over hole masks without reading one: its files were created empty,
  and its deletions named files that did not exist. It now cuts free space
  into holes too short for a whole chunk and long enough for half of one, so
  the kernel can only allocate half chunks, and the build stops unless the
  inode b-tree records some. The fixture has 30, and libxfs's reading of them
  agrees with bulkstat, with xfs_db's AGI counts, and with the free inode
  b-tree's copy of the one that still has free inodes.
  `TestSparseFixtureHoldsKernelSparseChunks` fails if a rebuild comes out
  without one.
- The corpus check on inode generations compared none in 0.4.0 or 0.4.1. Its
  reader looked for `core.gen=N` where xfs_db prints `core.gen = N`, and an
  image with no generations was skipped, so every image was. The reader now
  refuses a dump that leaves any inode without a generation, the test fails
  rather than skips, and the generations of all 114 directory inodes in the 22
  corpus images agree with xfs_db. A test against xfs_db's own output pins the
  reader where no corpus is built.
- The `logbuf256k` case did not build the same image twice. XFS frees a
  deleted inode in the background, after the unlink has returned, and the case
  creates thousands of files straight after its workload deletes one, so which
  of them took the freed inode number was a matter of timing: ten builds of the
  same script gave three different inode maps. The build now freezes and thaws
  the filesystem in between, which waits for the free to finish, and ten
  builds came out identical. Its log still holds nine records over 32 KiB, the
  size that needs extension headers. Its manifest is regenerated; a full
  rebuild left the other twenty unchanged.
- `tools/corpus/mkfixtures.sh` failed whenever it was given case names. It
  rebuilt only those fixtures, but its manifest writer then rewrote the
  manifest of every case with a fixture image, from the current corpus,
  whichever image the fixture held, and the script stopped on its own count of
  one built against twenty-one written. Each case is now a subtest of the
  writer, and the script names the ones it built. A named case with no image,
  or a name `go test -run` could misread, stops the run before anything is
  built.
- Checksum verification is held against checksums XFS computed: the
  superblock and every inode a walk reaches in each corpus image, about 78,000
  inodes across the 19 v5 images, and, in memory, a volume with 1 KiB sectors,
  which no corpus image has.
- Concurrent walks with their own `OnSkip` callbacks are checked under
  `-race`.
- Two fuzz targets join the CI smoke run. `FuzzWalkStrictNeverLosesEntries`
  zeroes blocks, sectors and directory extent records, and fails if a strict
  walk returns nil without accounting for every name of the undamaged tree.
  `FuzzWalkSkipsAgreeWithStrict` patches arbitrary bytes, and checks that
  `Strict`, `OnSkip` and the anomalies agree; the input that found XFS-4 is
  committed as its corpus file.

### Not changed

- **Two suspected losses were not reproduced** (XFS-1). A directory size past
  the 32 GiB data space is clamped there, but the clamp still covers every
  block where directory data can live: what lies above it is the leaf and
  free index. No entry is lost, and a test now pins that. A read returning
  zero bytes cannot happen at that point in the scan. The offset is always
  below the size, inline directories never get there, and an extent read
  returns either data or an error the scan already records. Neither path was
  changed.
- **`ReportAnomaly` gains no error field** (XFS-2). It is part of the report's
  JSON schema, and an error value does not survive a round trip through JSON.
  `OnSkip` carries the error value instead.

## Before 0.5.0

Releases up to v0.4.1 predate this file. Their tags and commit messages are
the record of what changed.
