package libxfs

// Corpus-backed checks on inode enumeration and completeness.
//
// Nothing here derives a fact with libxfs. Every expectation comes from xfs_db
// reading the image directly, or from the kernel through a read-only mount.
// These tests need LIBXFS_CORPUS and skip without it; the same properties are
// checked against committed fixtures in inode_fixture_test.go, which run
// everywhere.

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// TestParseOracleAllocationGroupsReadsWrappedUnlinkedArrays checks the reader
// for the per-allocation-group dumps mkoracle.sh writes.
//
// It runs without a corpus because it is the one piece of oracle parsing whose
// input shape is not fixed: xfs_db prints agi_unlinked as a 64 entry array and
// does not promise to keep it on one line. A continuation line dropped here
// would lose unlinked chains silently, and the tests that consume this would
// then agree with libxfs about there being none.
func TestParseOracleAllocationGroupsReadsWrappedUnlinkedArrays(t *testing.T) {
	dump := "## ag 0\n" +
		"seqno = 0\n" +
		"length = 81920\n" +
		"count = 64\n" +
		"root = 3\n" +
		"level = 1\n" +
		"freecount = 61\n" +
		"newino = 128\n" +
		"unlinked[0-63] = 0:null 1:null 2:132\n" +
		"3:null 4:133 5:null\n" +
		"6:null 7:null\n" +
		"uuid = 0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0\n" +
		"## ag 1\n" +
		"seqno = 1\n" +
		"length = 81920\n" +
		"count = 128\n" +
		"root = 3\n" +
		"level = 1\n" +
		"freecount = 0\n" +
		"unlinked[0-63] = 0:null 1:null\n"

	path := filepath.Join(t.TempDir(), "agi.txt")
	if err := os.WriteFile(path, []byte(dump), 0o644); err != nil {
		t.Fatalf("writing the dump: %v", err)
	}

	groups, err := parseOracleAllocationGroups(path)
	if err != nil {
		t.Fatalf("parseOracleAllocationGroups failed: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("parsed %d allocation groups, want 2", len(groups))
	}

	first := groups[0]
	if first.Count != 64 || first.FreeCount != 61 {
		t.Errorf("group 0: count/freecount = %d/%d, want 64/61", first.Count, first.FreeCount)
	}
	if first.Root != 3 || first.Level != 1 || first.Length != 81920 {
		t.Errorf("group 0: root/level/length = %d/%d/%d, want 3/1/81920",
			first.Root, first.Level, first.Length)
	}
	if got, want := first.allocatedInodes(), uint64(3); got != want {
		t.Errorf("group 0: allocated = %d, want %d", got, want)
	}

	// The bucket on the first line and both on the continuation lines.
	expected := map[int]uint64{2: 132, 4: 133}
	if len(first.UnlinkedHeads) != len(expected) {
		t.Fatalf("group 0: recovered %v, want %v", first.UnlinkedHeads, expected)
	}
	for bucket, inodeNumber := range expected {
		if first.UnlinkedHeads[bucket] != inodeNumber {
			t.Errorf("group 0: bucket %d holds %d, want %d",
				bucket, first.UnlinkedHeads[bucket], inodeNumber)
		}
	}

	// The uuid line ends the array; nothing from it may be read as a bucket.
	if len(groups[1].UnlinkedHeads) != 0 {
		t.Errorf("group 1: recovered %v from an empty array", groups[1].UnlinkedHeads)
	}
	if groups[1].Count != 128 {
		t.Errorf("group 1: count = %d, want 128", groups[1].Count)
	}
}

// requireAllocationGroupOracle skips a case whose corpus predates the inode
// accounting oracle, rather than passing it silently.
func requireAllocationGroupOracle(t *testing.T, testCase corpusCase) {
	t.Helper()
	if len(testCase.AllocationGroups) == 0 {
		t.Skipf("case %s has no agi.txt; re-run tools/corpus/mkoracle.sh %s", testCase.Name, testCase.Name)
	}
}

// TestSuperblockInodeCountersAgreeWithXfsDb checks the two superblock fields
// this library newly parses against the same fields read by another program.
//
// It is the cheapest possible guard on a wrong offset, and a wrong offset here
// would quietly corrupt every completeness verdict built on it.
func TestSuperblockInodeCountersAgreeWithXfsDb(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			volume := openCorpusVolume(t, testCase)

			superblock := volume.Superblock()
			if superblock.Icount != testCase.Icount {
				t.Errorf("sb_icount: libxfs reports %d, xfs_db reports %d",
					superblock.Icount, testCase.Icount)
			}
			if superblock.Ifree != testCase.Ifree {
				t.Errorf("sb_ifree: libxfs reports %d, xfs_db reports %d",
					superblock.Ifree, testCase.Ifree)
			}
			if superblock.LazySuperblockCounters() != testCase.LazyCounters {
				t.Errorf("lazy counters: libxfs reports %t, xfs_db's features2 says %t",
					superblock.LazySuperblockCounters(), testCase.LazyCounters)
			}

			expected := append([]uint64(nil), testCase.MetadataInodes...)
			sort.Slice(expected, func(i, j int) bool { return expected[i] < expected[j] })
			got := superblock.MetadataInodeNumbers()
			if len(got) != len(expected) {
				t.Fatalf("filesystem metadata inodes: libxfs reports %v, xfs_db reports %v", got, expected)
			}
			for index := range expected {
				if got[index] != expected[index] {
					t.Errorf("filesystem metadata inodes: libxfs reports %v, xfs_db reports %v", got, expected)
					break
				}
			}
		})
	}
}

// TestAllocationGroupHeadersAgreeWithXfsDb checks the per-group inode
// accounting, which is what every reconciliation is measured against.
func TestAllocationGroupHeadersAgreeWithXfsDb(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			requireAllocationGroupOracle(t, testCase)

			volume := openCorpusVolume(t, testCase)

			if got, want := volume.AllocationGroupCount(), len(testCase.AllocationGroups); got != want {
				t.Fatalf("libxfs parsed %d allocation groups, xfs_db reports %d", got, want)
			}

			for index, expected := range testCase.AllocationGroups {
				info, err := volume.AllocationGroupInodeInfo(index)
				if err != nil {
					t.Fatalf("allocation group %d: %v", index, err)
				}
				if uint64(info.Count) != expected.Count {
					t.Errorf("allocation group %d: agi_count is %d in libxfs, %d in xfs_db",
						index, info.Count, expected.Count)
				}
				if uint64(info.FreeCount) != expected.FreeCount {
					t.Errorf("allocation group %d: agi_freecount is %d in libxfs, %d in xfs_db",
						index, info.FreeCount, expected.FreeCount)
				}
				if uint64(info.InodeBtreeRootBlock) != expected.Root {
					t.Errorf("allocation group %d: agi_root is %d in libxfs, %d in xfs_db",
						index, info.InodeBtreeRootBlock, expected.Root)
				}
				if uint64(info.InodeBtreeDepth) != expected.Level {
					t.Errorf("allocation group %d: agi_level is %d in libxfs, %d in xfs_db",
						index, info.InodeBtreeDepth, expected.Level)
				}
			}
		})
	}
}

// TestAllocatedInodeCountAgreesWithAllocationGroups is the load-bearing test
// for enumeration.
//
// Walking the inode b-trees has to produce exactly the number of inodes the
// allocation group headers say exist. The two are maintained by different code
// paths — the headers are summaries the kernel updates transactionally, the
// b-trees are the structure they summarise — so their agreement is what turns
// the enumeration from an assertion into a measurement.
func TestAllocatedInodeCountAgreesWithAllocationGroups(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			requireAllocationGroupOracle(t, testCase)

			volume := openCorpusVolume(t, testCase)

			result, err := volume.EnumerateAllocatedInodes(context.Background(), InodeEnumerationOptions{
				VerifyFreeInodeBtree: true,
			})
			if err != nil {
				t.Fatalf("EnumerateAllocatedInodes failed: %v", err)
			}

			if result.Source != InodeSourceInodeBtree {
				t.Errorf("enumeration fell back to %q on an intact image", result.Source)
			}
			if got, want := result.AllocatedCount, testCase.totalAllocatedInodes(); got != want {
				t.Errorf("libxfs enumerated %d allocated inodes, the allocation group headers total %d",
					got, want)
			}
			if got, want := uint64(len(result.Inodes)), result.AllocatedCount; got != want {
				t.Errorf("enumerated %d inode numbers but counted %d", got, want)
			}
			if !result.Balanced {
				t.Errorf("enumeration reported unbalanced on an intact image: %+v", result.Anomalies)
			}
			for _, anomaly := range result.Anomalies {
				t.Errorf("unexpected anomaly on an intact image: [%s] %s", anomaly.Code, anomaly.Message)
			}

			// Per group as well as in total, so a mismatch localises.
			for index, expected := range testCase.AllocationGroups {
				if index >= len(result.PerAllocationGroup) {
					t.Fatalf("libxfs reported %d allocation groups, xfs_db reports %d",
						len(result.PerAllocationGroup), len(testCase.AllocationGroups))
				}
				counts := result.PerAllocationGroup[index]
				if counts.Allocated != expected.allocatedInodes() {
					t.Errorf("allocation group %d: libxfs walked %d allocated inodes, xfs_db's header says %d",
						index, counts.Allocated, expected.allocatedInodes())
				}
			}
		})
	}
}

// TestAllocatedInodeSetContainsEveryNamedInode checks the superset property:
// every inode xfs_db can name from the directory tree must appear in the
// enumeration.
//
// A failure means the enumeration is missing inodes that demonstrably exist,
// which would make every orphan count wrong in the direction that matters
// least visibly.
func TestAllocatedInodeSetContainsEveryNamedInode(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			volume := openCorpusVolume(t, testCase)

			result, err := volume.EnumerateAllocatedInodes(context.Background(), InodeEnumerationOptions{})
			if err != nil {
				t.Fatalf("EnumerateAllocatedInodes failed: %v", err)
			}

			allocated := make(map[uint64]bool, len(result.Inodes))
			for _, inodeNumber := range result.Inodes {
				allocated[inodeNumber] = true
			}

			missing := 0
			for path, inodeNumber := range testCase.NcheckPaths {
				if allocated[inodeNumber] {
					continue
				}
				missing++
				if missing <= 10 {
					t.Errorf("inode %d (%s) is named by xfs_db but absent from the enumerated set",
						inodeNumber, path)
				}
			}
			if missing > 10 {
				t.Errorf("... and %d further named inodes were absent from the enumerated set", missing-10)
			}
		})
	}
}

// TestAllocatedInodeSetAgreesWithBulkstat compares against the kernel's own
// enumeration of in-use inodes.
//
// bulkstat iterates the inode b-trees inside the kernel and is blind to the
// directory tree, which makes it the only external oracle that answers the same
// question this library's enumeration does. It is optional: the command is not
// present in every xfsprogs release, and an image that will not mount has no
// kernel view at all.
func TestAllocatedInodeSetAgreesWithBulkstat(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			if testCase.BulkstatInodes == nil {
				t.Skipf("case %s has no usable bulkstat output", testCase.Name)
			}

			volume := openCorpusVolume(t, testCase)

			result, err := volume.EnumerateAllocatedInodes(context.Background(), InodeEnumerationOptions{})
			if err != nil {
				t.Fatalf("EnumerateAllocatedInodes failed: %v", err)
			}

			allocated := make(map[uint64]bool, len(result.Inodes))
			for _, inodeNumber := range result.Inodes {
				allocated[inodeNumber] = true
			}

			reported := 0
			for inodeNumber := range testCase.BulkstatInodes {
				if allocated[inodeNumber] {
					continue
				}
				if reported++; reported <= 10 {
					t.Errorf("the kernel reports inode %d in use but libxfs did not enumerate it", inodeNumber)
				}
			}

			// The reverse direction is a warning rather than a failure: bulkstat
			// runs against a mounted filesystem and does not report the inodes
			// the filesystem reserves for itself, so a small excess here is
			// expected rather than wrong.
			extra := 0
			for _, inodeNumber := range result.Inodes {
				if !testCase.BulkstatInodes[inodeNumber] {
					extra++
				}
			}
			if extra > len(testCase.MetadataInodes) {
				t.Logf("libxfs enumerated %d inodes the kernel did not list, against %d filesystem metadata "+
					"inodes that explain some of them", extra, len(testCase.MetadataInodes))
			}
		})
	}
}

// TestInodeCompletenessBalancesOnCorpus is the whole point of the exercise: on
// an intact filesystem built by mkfs.xfs, the directory walk plus everything it
// could not reach must account for every inode that exists.
func TestInodeCompletenessBalancesOnCorpus(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			requireAllocationGroupOracle(t, testCase)

			volume := openCorpusVolume(t, testCase)

			report, err := volume.InodeCompletenessReport(context.Background(), InodeCompletenessOptions{})
			if err != nil {
				t.Fatalf("InodeCompletenessReport failed: %v", err)
			}

			if !report.Balanced {
				for _, anomaly := range report.Anomalies {
					t.Errorf("[%s] %s", anomaly.Code, anomaly.Message)
				}
				t.Fatalf("the walk of %s could not be reconciled against the inodes the filesystem holds\n%s",
					testCase.Name, report.Summary())
			}

			if got, want := report.EnumeratedAllocated, testCase.totalAllocatedInodes(); got != want {
				t.Errorf("reconciled against %d allocated inodes, xfs_db's headers total %d", got, want)
			}
			if got, want := report.MetadataInodes, uint64(len(testCase.MetadataInodes)); got != want {
				t.Errorf("classified %d inodes as filesystem metadata, xfs_db names %d", got, want)
			}

			// Every path the oracle names must be reachable, and reachable
			// inodes are counted once each however many names they have.
			named := make(map[uint64]bool, len(testCase.NcheckPaths))
			for _, inodeNumber := range testCase.NcheckPaths {
				named[inodeNumber] = true
			}
			if uint64(len(named)) > report.ReachableInodes {
				t.Errorf("xfs_db names %d distinct inodes but only %d were reachable",
					len(named), report.ReachableInodes)
			}

			t.Logf("%s: %d allocated = %d reachable + %d metadata + %d unlinked + %d unreferenced",
				testCase.Name, report.EnumeratedAllocated, report.ReachableInodes,
				report.MetadataInodes, report.UnlinkedInodes, report.UnreferencedInodes)
		})
	}
}

// TestUnlinkedInodesAgreeWithAllocationGroupHeaders checks the recovery of
// files deleted while still open against what xfs_db reads from agi_unlinked.
func TestUnlinkedInodesAgreeWithAllocationGroupHeaders(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			requireAllocationGroupOracle(t, testCase)

			volume := openCorpusVolume(t, testCase)

			unlinked, anomalies, err := volume.UnlinkedInodes(context.Background())
			if err != nil {
				t.Fatalf("UnlinkedInodes failed: %v", err)
			}
			for _, anomaly := range anomalies {
				t.Errorf("[%s] %s", anomaly.Code, anomaly.Message)
			}

			if !testCase.hasUnlinkedInodes() {
				if len(unlinked) != 0 {
					t.Errorf("libxfs reported %d unlinked inodes but every agi_unlinked bucket is empty",
						len(unlinked))
				}
				return
			}

			// Every chain head xfs_db saw must appear, on the bucket it named.
			// The rest of each chain lives in the inodes and is libxfs's to
			// follow, so only the heads can be checked externally.
			found := make(map[uint64]UnlinkedInode, len(unlinked))
			for _, entry := range unlinked {
				found[entry.InodeNumber] = entry
			}

			for index, group := range testCase.AllocationGroups {
				for bucket, relativeInode := range group.UnlinkedHeads {
					absolute, ok := volume.absoluteInodeNumber(uint32(index), relativeInode)
					if !ok {
						t.Fatalf("allocation group %d bucket %d: relative inode %d is unaddressable",
							index, bucket, relativeInode)
					}
					entry, present := found[absolute]
					if !present {
						t.Errorf("xfs_db reports inode %d at the head of allocation group %d bucket %d, "+
							"but libxfs did not report it as unlinked", absolute, index, bucket)
						continue
					}
					if entry.Bucket != bucket {
						t.Errorf("inode %d: libxfs puts it on bucket %d, xfs_db on bucket %d",
							absolute, entry.Bucket, bucket)
					}
				}
			}
		})
	}
}

// TestDeletedWhileOpenFilesAreRecovered is the end-to-end case for the whole
// feature.
//
// The corpus builder created three files, recorded their inode numbers, opened
// them, and deleted them while they were still open. No directory names them
// any more, so no walk of the tree can produce them. Each one must come back
// from the completeness report as an unlinked inode, with its size intact and
// its data still readable.
func TestDeletedWhileOpenFilesAreRecovered(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			if len(testCase.DeletedWhileOpen) == 0 {
				t.Skipf("case %s holds no files deleted while open", testCase.Name)
			}

			volume := openCorpusVolume(t, testCase)

			report, err := volume.InodeCompletenessReport(context.Background(), InodeCompletenessOptions{})
			if err != nil {
				t.Fatalf("InodeCompletenessReport failed: %v", err)
			}

			recovered := make(map[uint64]RecoverableInode, len(report.Orphans))
			for _, orphan := range report.Orphans {
				recovered[orphan.InodeNumber] = orphan
			}

			if got, want := report.UnlinkedInodes, uint64(len(testCase.DeletedWhileOpen)); got != want {
				t.Errorf("reported %d unlinked inodes, %d files were deleted while open", got, want)
			}

			for inodeNumber, originalName := range testCase.DeletedWhileOpen {
				orphan, present := recovered[inodeNumber]
				if !present {
					t.Errorf("%s (inode %d) was deleted while open but is not in the report",
						originalName, inodeNumber)
					continue
				}
				if orphan.Class != InodeClassUnlinked {
					t.Errorf("%s (inode %d): class is %q, want %q",
						originalName, inodeNumber, orphan.Class, InodeClassUnlinked)
				}
				if orphan.UnlinkedBucket < 0 {
					t.Errorf("%s (inode %d): no unlinked bucket recorded", originalName, inodeNumber)
				}
				if orphan.Size == 0 {
					t.Errorf("%s (inode %d): size is zero, so the inode was not read",
						originalName, inodeNumber)
				}

				// The file is still entirely readable: an unlinked inode keeps
				// its extents until the last reference goes away.
				data, err := volume.ReadFileData(inodeNumber)
				if err != nil {
					t.Errorf("%s (inode %d): contents unreadable: %v", originalName, inodeNumber, err)
					continue
				}
				if uint64(len(data)) != orphan.Size {
					t.Errorf("%s (inode %d): read %d bytes against a recorded size of %d",
						originalName, inodeNumber, len(data), orphan.Size)
				}
			}

			// None of them may appear in the directory tree, which is what makes
			// them invisible to every walk-based tool.
			for inodeNumber, originalName := range testCase.DeletedWhileOpen {
				for path, named := range testCase.NcheckPaths {
					if named == inodeNumber {
						t.Errorf("%s (inode %d) was deleted but xfs_db still names it %s",
							originalName, inodeNumber, path)
					}
				}
			}
		})
	}
}

// TestUnlinkedInodesAreNotReachable checks the defining property of an unlinked
// inode: no directory names it.
//
// If one turned up in the oracle's path table, either the recovery is wrong or
// the image is not what it claims to be.
func TestUnlinkedInodesAreNotReachable(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			if !testCase.hasUnlinkedInodes() {
				t.Skipf("case %s holds no files deleted while open", testCase.Name)
			}

			volume := openCorpusVolume(t, testCase)

			unlinked, _, err := volume.UnlinkedInodes(context.Background())
			if err != nil {
				t.Fatalf("UnlinkedInodes failed: %v", err)
			}

			named := make(map[uint64]string, len(testCase.NcheckPaths))
			for path, inodeNumber := range testCase.NcheckPaths {
				named[inodeNumber] = path
			}
			for _, entry := range unlinked {
				if path, present := named[entry.InodeNumber]; present {
					t.Errorf("inode %d is on an unlinked chain but xfs_db names it %s",
						entry.InodeNumber, path)
				}
			}
		})
	}
}
