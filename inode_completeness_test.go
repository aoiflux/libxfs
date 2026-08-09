package libxfs

// Tests for the reconciliation of the directory walk against the allocated
// inode set.
//
// The property under test is not "the report produces numbers". It is that the
// report refuses to call a listing complete whenever it is not, and that it
// finds the inodes a directory walk cannot.

import (
	"context"
	"encoding/binary"
	"strings"
	"testing"
)

// completenessFixture builds an image whose inode b-tree describes exactly the
// inodes the caller names, so a test can state what should be reachable and
// what should not.
//
// The b-tree record covers relative inodes 0..63, which is the chunk the
// fixture's root and its files live in, so the free mask is what decides which
// of them exist.
func completenessFixture(t *testing.T, allocated []uint64) *fixtureImage {
	t.Helper()

	freeMask := ^uint64(0)
	for _, inodeNumber := range allocated {
		if inodeNumber >= fixtureInodesPerChunk {
			t.Fatalf("fixture inode %d is outside the single chunk this fixture describes", inodeNumber)
		}
		freeMask &^= uint64(1) << uint(inodeNumber)
	}
	freeCount := uint32(fixtureInodesPerChunk - len(allocated))

	image := newFixtureImage(5, 0)
	image.setInodeBtreeRecords([][fixtureInobtRecordSize]byte{
		classicInobtRecord(0, freeCount, freeMask),
	})
	image.setAGIInodeCounts(fixtureInodesPerChunk, freeCount)
	image.setSuperblockInodeCounts(fixtureInodesPerChunk, uint64(freeCount))
	return image
}

func completenessReport(t *testing.T, volume *Volume,
	options InodeCompletenessOptions) InodeCompletenessReport {

	t.Helper()
	report, err := volume.InodeCompletenessReport(context.Background(), options)
	if err != nil {
		t.Fatalf("InodeCompletenessReport failed: %v", err)
	}
	return report
}

func orphanByInode(report InodeCompletenessReport, inodeNumber uint64) (RecoverableInode, bool) {
	for _, orphan := range report.Orphans {
		if orphan.InodeNumber == inodeNumber {
			return orphan, true
		}
	}
	return RecoverableInode{}, false
}

// TestCompletenessBalancesWhenEverythingIsReachable is the baseline: a
// filesystem whose every allocated inode is in the tree reconciles, and claims
// no orphans.
func TestCompletenessBalancesWhenEverythingIsReachable(t *testing.T) {
	const fileInode = fixtureFirstInode

	image := completenessFixture(t, []uint64{fixtureRootInode, fileInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "only", inodeNumber: fileInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.writeInode(fileInode, FileTypeRegularFile|0644, ForkTypeExtents, 11, 0)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{})

	if !report.Balanced {
		t.Fatalf("report not balanced: %+v", report.Anomalies)
	}
	if got, want := report.ReachableInodes, uint64(2); got != want {
		t.Errorf("reachable = %d, want %d", got, want)
	}
	if got, want := report.UnreferencedInodes, uint64(0); got != want {
		t.Errorf("unreferenced = %d, want %d", got, want)
	}
	if len(report.Orphans) != 0 {
		t.Errorf("orphans reported on a fully reachable filesystem: %+v", report.Orphans)
	}
	if report.ClassifiedInodes != report.EnumeratedAllocated {
		t.Errorf("classified %d of %d enumerated inodes",
			report.ClassifiedInodes, report.EnumeratedAllocated)
	}
	if report.EnumeratedAllocated != report.AllocationGroupAllocated {
		t.Errorf("enumerated %d but allocation groups total %d",
			report.EnumeratedAllocated, report.AllocationGroupAllocated)
	}
	if report.EnumeratedAllocated != report.SuperblockAllocated {
		t.Errorf("enumerated %d but the superblock records %d",
			report.EnumeratedAllocated, report.SuperblockAllocated)
	}
}

// TestCompletenessFindsUnreferencedInode is the central case: an allocated
// inode that no directory names is reported, with enough about it to act on.
//
// A directory walk returns one file here. The reconciliation returns one file
// and the evidence that a second exists.
func TestCompletenessFindsUnreferencedInode(t *testing.T) {
	const (
		namedInode  = fixtureFirstInode
		hiddenInode = fixtureFirstInode + 1
	)

	image := completenessFixture(t, []uint64{fixtureRootInode, namedInode, hiddenInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "named", inodeNumber: namedInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.writeInode(namedInode, FileTypeRegularFile|0644, ForkTypeExtents, 10, 0)
	image.writeInode(hiddenInode, FileTypeRegularFile|0600, ForkTypeExtents, 4096, 1)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{})

	if !report.Balanced {
		t.Fatalf("report not balanced: %+v", report.Anomalies)
	}
	if got, want := report.UnreferencedInodes, uint64(1); got != want {
		t.Fatalf("unreferenced = %d, want %d", got, want)
	}

	orphan, found := orphanByInode(report, hiddenInode)
	if !found {
		t.Fatalf("inode %d was not reported as unreachable; got %+v", hiddenInode, report.Orphans)
	}
	if orphan.Class != InodeClassUnreferenced {
		t.Errorf("class = %q, want %q", orphan.Class, InodeClassUnreferenced)
	}
	if orphan.Type != InodeTypeFile {
		t.Errorf("type = %q, want %q", orphan.Type, InodeTypeFile)
	}
	if orphan.Size != 4096 {
		t.Errorf("size = %d, want 4096", orphan.Size)
	}
	if orphan.UnlinkedBucket != -1 {
		t.Errorf("unlinked bucket = %d, want -1 for an inode on no chain", orphan.UnlinkedBucket)
	}
}

// TestEnumeratedSetIsSupersetOfReachable pins the containment the whole
// reconciliation rests on: everything a walk can reach must be something the
// inode b-tree names.
//
// If it were not, the difference between the two sets would no longer be
// "inodes the walk missed" — it could equally be inodes the walk invented, and
// the orphan list would mean nothing.
func TestEnumeratedSetIsSupersetOfReachable(t *testing.T) {
	const (
		fileInode      = fixtureFirstInode
		directoryInode = fixtureFirstInode + 1
		nestedInode    = fixtureFirstInode + 2
		hiddenInode    = fixtureFirstInode + 3
	)

	image := completenessFixture(t, []uint64{
		fixtureRootInode, fileInode, directoryInode, nestedInode, hiddenInode,
	})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "file", inodeNumber: fileInode, fileType: DirEntryFileTypeRegularFile},
		{name: "dir", inodeNumber: directoryInode, fileType: DirEntryFileTypeDirectory},
	})
	image.addShortFormDirectory(directoryInode, fixtureRootInode, []fixtureEntry{
		{name: "nested", inodeNumber: nestedInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.writeInode(fileInode, FileTypeRegularFile|0644, ForkTypeExtents, 5, 0)
	image.writeInode(nestedInode, FileTypeRegularFile|0644, ForkTypeExtents, 6, 0)
	image.writeInode(hiddenInode, FileTypeRegularFile|0644, ForkTypeExtents, 7, 0)

	volume := image.open(t)
	defer volume.Close()

	result := enumerateFixture(t, volume, InodeEnumerationOptions{})
	allocated := make(map[uint64]bool, len(result.Inodes))
	for _, inodeNumber := range result.Inodes {
		allocated[inodeNumber] = true
	}

	// Walk the tree independently of the report and check every inode it
	// produces, including the ones only named by a directory entry.
	reached := []uint64{fixtureRootInode}
	for _, directoryNumber := range []uint64{fixtureRootInode, directoryInode} {
		entries, err := volume.ListDirectoryEntries(directoryNumber)
		if err != nil {
			t.Fatalf("listing inode %d: %v", directoryNumber, err)
		}
		for _, entry := range entries {
			if entry.Name != "." && entry.Name != ".." {
				reached = append(reached, entry.InodeNumber)
			}
		}
	}

	for _, inodeNumber := range reached {
		if !allocated[inodeNumber] {
			t.Errorf("inode %d is reachable from the root but was not enumerated as allocated", inodeNumber)
		}
	}
	if len(result.Inodes) <= len(reached) {
		t.Errorf("enumerated %d inodes against %d reachable; the fixture's unreachable inode is missing",
			len(result.Inodes), len(reached))
	}

	report := completenessReport(t, volume, InodeCompletenessOptions{})
	if !report.Balanced {
		t.Fatalf("report not balanced: %+v", report.Anomalies)
	}
	if got, want := report.ReachableInodes, uint64(4); got != want {
		t.Errorf("reachable = %d, want %d", got, want)
	}
	if got, want := report.UnreferencedInodes, uint64(1); got != want {
		t.Errorf("unreferenced = %d, want %d", got, want)
	}
}

// TestCompletenessDoesNotReportMetadataInodesAsOrphans guards the false
// positive that would otherwise appear on every quota-enabled or realtime
// filesystem: inodes the filesystem allocates for itself are unreachable by
// design.
func TestCompletenessDoesNotReportMetadataInodesAsOrphans(t *testing.T) {
	const (
		realtimeBitmapInode  = 40
		realtimeSummaryInode = 41
		userQuotaInode       = 42
	)

	image := completenessFixture(t, []uint64{
		fixtureRootInode, realtimeBitmapInode, realtimeSummaryInode, userQuotaInode,
	})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)
	for _, inodeNumber := range []uint64{realtimeBitmapInode, realtimeSummaryInode, userQuotaInode} {
		image.writeInode(inodeNumber, FileTypeRegularFile|0600, ForkTypeExtents, 0, 0)
	}

	// sb_rbmino, sb_rsumino and sb_uquotino.
	binary.BigEndian.PutUint64(image.data[64:72], realtimeBitmapInode)
	binary.BigEndian.PutUint64(image.data[72:80], realtimeSummaryInode)
	binary.BigEndian.PutUint64(image.data[160:168], userQuotaInode)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{})

	if !report.Balanced {
		t.Fatalf("report not balanced: %+v", report.Anomalies)
	}
	if got, want := report.MetadataInodes, uint64(3); got != want {
		t.Errorf("metadata inodes = %d, want %d", got, want)
	}
	if got, want := report.UnreferencedInodes, uint64(0); got != want {
		t.Errorf("unreferenced = %d, want %d; filesystem metadata was misread as deleted files", got, want)
	}
	for _, inodeNumber := range []uint64{realtimeBitmapInode, realtimeSummaryInode, userQuotaInode} {
		if _, found := orphanByInode(report, inodeNumber); found {
			t.Errorf("inode %d is filesystem metadata but was reported as recoverable", inodeNumber)
		}
	}
}

// TestCompletenessDistinguishesUnlinkedFromUnreferenced checks that the two
// kinds of unreachable inode are not conflated.
//
// An inode on an unlinked chain was deleted, and the filesystem says so. An
// inode that is merely unreferenced might have been deleted, or might have lost
// the directory that named it. Reporting both as "deleted" would overstate what
// is known about the second.
func TestCompletenessDistinguishesUnlinkedFromUnreferenced(t *testing.T) {
	const (
		unlinkedInode     = 40
		unreferencedInode = 41
	)

	image := completenessFixture(t, []uint64{fixtureRootInode, unlinkedInode, unreferencedInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)
	image.writeInode(unlinkedInode, FileTypeRegularFile|0644, ForkTypeExtents, 512, 1)
	image.writeInode(unreferencedInode, FileTypeRegularFile|0644, ForkTypeExtents, 512, 1)

	image.setUnlinkedBucket(5, unlinkedInode)
	image.setNextUnlinked(unlinkedInode, fixtureNullInode)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{})

	if !report.Balanced {
		t.Fatalf("report not balanced: %+v", report.Anomalies)
	}
	if got, want := report.UnlinkedInodes, uint64(1); got != want {
		t.Errorf("unlinked = %d, want %d", got, want)
	}
	if got, want := report.UnreferencedInodes, uint64(1); got != want {
		t.Errorf("unreferenced = %d, want %d", got, want)
	}

	unlinked, found := orphanByInode(report, unlinkedInode)
	if !found {
		t.Fatalf("inode %d missing from the orphan list", unlinkedInode)
	}
	if unlinked.Class != InodeClassUnlinked {
		t.Errorf("inode %d: class = %q, want %q", unlinkedInode, unlinked.Class, InodeClassUnlinked)
	}
	if unlinked.UnlinkedBucket != 5 {
		t.Errorf("inode %d: bucket = %d, want 5", unlinkedInode, unlinked.UnlinkedBucket)
	}

	unreferenced, found := orphanByInode(report, unreferencedInode)
	if !found {
		t.Fatalf("inode %d missing from the orphan list", unreferencedInode)
	}
	if unreferenced.Class != InodeClassUnreferenced {
		t.Errorf("inode %d: class = %q, want %q",
			unreferencedInode, unreferenced.Class, InodeClassUnreferenced)
	}
}

// TestCompletenessDescendsOrphanedDirectories checks that the contents of a
// lost directory keep their names and their structure.
func TestCompletenessDescendsOrphanedDirectories(t *testing.T) {
	const (
		orphanDirectory = 40
		childFile       = 41
		childDirectory  = 42
		grandchildFile  = 43
	)

	image := completenessFixture(t, []uint64{
		fixtureRootInode, orphanDirectory, childFile, childDirectory, grandchildFile,
	})

	// The root does not name the orphaned directory: that entry is what was
	// lost. The directory itself is intact and still knows what it holds.
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)
	image.addShortFormDirectory(orphanDirectory, fixtureRootInode, []fixtureEntry{
		{name: "notes.txt", inodeNumber: childFile, fileType: DirEntryFileTypeRegularFile},
		{name: "sub", inodeNumber: childDirectory, fileType: DirEntryFileTypeDirectory},
	})
	image.addShortFormDirectory(childDirectory, orphanDirectory, []fixtureEntry{
		{name: "deep.bin", inodeNumber: grandchildFile, fileType: DirEntryFileTypeRegularFile},
	})
	image.writeInode(childFile, FileTypeRegularFile|0644, ForkTypeExtents, 7, 0)
	image.writeInode(grandchildFile, FileTypeRegularFile|0644, ForkTypeExtents, 9, 0)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{})

	if !report.Balanced {
		t.Fatalf("report not balanced: %+v", report.Anomalies)
	}
	if got, want := report.UnreferencedInodes, uint64(4); got != want {
		t.Fatalf("unreferenced = %d, want %d", got, want)
	}

	// The orphaned directory's parent link still points at the root, which is
	// reachable, so the report can say where in the tree it belonged.
	directory, found := orphanByInode(report, orphanDirectory)
	if !found {
		t.Fatalf("orphaned directory %d missing from the report", orphanDirectory)
	}
	if directory.Type != InodeTypeDirectory {
		t.Errorf("type = %q, want %q", directory.Type, InodeTypeDirectory)
	}
	if directory.ParentInodeNumber != fixtureRootInode {
		t.Errorf("parent inode = %d, want %d", directory.ParentInodeNumber, fixtureRootInode)
	}
	if directory.ParentPath != "/" {
		t.Errorf("parent path = %q, want %q", directory.ParentPath, "/")
	}

	expectedPaths := map[uint64]string{
		childFile:      "/notes.txt",
		childDirectory: "/sub",
		grandchildFile: "/sub/deep.bin",
	}
	for inodeNumber, wantPath := range expectedPaths {
		orphan, found := orphanByInode(report, inodeNumber)
		if !found {
			t.Errorf("inode %d missing from the report", inodeNumber)
			continue
		}
		if orphan.RecoveredPath != wantPath {
			t.Errorf("inode %d: recovered path = %q, want %q", inodeNumber, orphan.RecoveredPath, wantPath)
		}
		if orphan.RecoveredPathRoot != orphanDirectory {
			t.Errorf("inode %d: recovered path root = %d, want %d",
				inodeNumber, orphan.RecoveredPathRoot, orphanDirectory)
		}
	}
}

// TestCompletenessRefusesToBalanceWhenTheAGIDisagrees checks the report does
// not certify a listing whose underlying counts do not add up.
func TestCompletenessRefusesToBalanceWhenTheAGIDisagrees(t *testing.T) {
	image := completenessFixture(t, []uint64{fixtureRootInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)

	// Claim one more allocated inode than the b-tree describes.
	image.setAGIInodeCounts(fixtureInodesPerChunk, fixtureInodesPerChunk-2)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{})

	if report.Balanced {
		t.Fatal("report called a listing complete despite the allocation group headers disagreeing")
	}
	if !hasAnomalyCode(report.Anomalies, "AGI_TOTAL_MISMATCH") {
		t.Errorf("no AGI_TOTAL_MISMATCH anomaly; got %+v", report.Anomalies)
	}
}

// TestCompletenessTreatsStaleSuperblockCountersAsExpected checks that a lazily
// maintained superblock counter which disagrees is reported without
// invalidating the reconciliation, since that is the normal state of an image
// captured from a running system.
func TestCompletenessTreatsStaleSuperblockCountersAsExpected(t *testing.T) {
	image := completenessFixture(t, []uint64{fixtureRootInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)

	// XFS_SB_VERSION2_LAZYSBCOUNTBIT in sb_features2, and counters that no
	// longer match what the b-tree holds.
	binary.BigEndian.PutUint32(image.data[200:204], 0x00000008)
	image.setSuperblockInodeCounts(4096, 4000)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{})

	if !report.SuperblockLazy {
		t.Fatal("lazy superblock counters not detected")
	}
	if !report.Balanced {
		t.Errorf("a stale lazy counter invalidated the reconciliation: %+v", report.Anomalies)
	}
	if !hasAnomalyCode(report.Anomalies, "SUPERBLOCK_COUNTERS_STALE") {
		t.Errorf("no SUPERBLOCK_COUNTERS_STALE anomaly; got %+v", report.Anomalies)
	}
}

// TestCompletenessFailsOnExactSuperblockCounterMismatch checks the other side:
// when the counters are not lazily maintained they are supposed to be right,
// and a disagreement is a real inconsistency.
func TestCompletenessFailsOnExactSuperblockCounterMismatch(t *testing.T) {
	image := completenessFixture(t, []uint64{fixtureRootInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)
	image.setSuperblockInodeCounts(4096, 4000)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{})

	if report.Balanced {
		t.Fatal("report balanced despite exact superblock counters disagreeing")
	}
	if !hasAnomalyCode(report.Anomalies, "SUPERBLOCK_COUNTER_MISMATCH") {
		t.Errorf("no SUPERBLOCK_COUNTER_MISMATCH anomaly; got %+v", report.Anomalies)
	}
}

// TestCompletenessReportsReachableButUnallocatedInodes checks the case where
// the directory tree names an inode the inode b-tree says is free. Whichever
// structure is wrong, the listing cannot be trusted.
func TestCompletenessReportsReachableButUnallocatedInodes(t *testing.T) {
	const danglingInode = fixtureFirstInode

	// The b-tree allocates only the root, but the root names a second inode.
	image := completenessFixture(t, []uint64{fixtureRootInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "dangling", inodeNumber: danglingInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.writeInode(danglingInode, FileTypeRegularFile|0644, ForkTypeExtents, 4, 0)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{})

	if report.Balanced {
		t.Fatal("report balanced despite a directory entry naming an unallocated inode")
	}
	if !hasAnomalyCode(report.Anomalies, "REACHABLE_INODE_NOT_ALLOCATED") {
		t.Errorf("no REACHABLE_INODE_NOT_ALLOCATED anomaly; got %+v", report.Anomalies)
	}
}

// TestCompletenessRefusesToBalanceOnATruncatedWalk checks that a walk stopped
// by a cap cannot support a completeness claim, since every inode it did not
// get to would otherwise be misreported as unreachable.
func TestCompletenessRefusesToBalanceOnATruncatedWalk(t *testing.T) {
	image := completenessFixture(t, []uint64{fixtureRootInode, fixtureFirstInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "file", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.writeInode(fixtureFirstInode, FileTypeRegularFile|0644, ForkTypeExtents, 1, 0)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{MaxWalkEntries: 1})

	if report.Balanced {
		t.Fatal("report balanced despite a truncated directory walk")
	}
	if !hasAnomalyCode(report.Anomalies, "WALK_TRUNCATED") {
		t.Errorf("no WALK_TRUNCATED anomaly; got %+v", report.Anomalies)
	}
}

// TestCompletenessRefusesToBalanceOnAScannedInodeSet checks that a best-effort
// fallback is never presented as proof.
func TestCompletenessRefusesToBalanceOnAScannedInodeSet(t *testing.T) {
	image := completenessFixture(t, []uint64{fixtureRootInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)

	volume := image.open(t)
	defer volume.Close()

	// Resolve the root before the b-tree is destroyed, so that the directory
	// walk still works and only the inode set is degraded.
	if _, err := volume.ResolveInodeByPath("/"); err != nil {
		t.Fatalf("ResolveInodeByPath failed: %v", err)
	}
	image.corruptInodeBtreeRoot()

	report := completenessReport(t, volume, InodeCompletenessOptions{
		Enumeration: InodeEnumerationOptions{BestEffort: true},
	})

	if report.Balanced {
		t.Fatal("a scanned inode set was reported as a balanced reconciliation")
	}
	if report.Source != InodeSourceChunkScan {
		t.Errorf("source = %q, want %q", report.Source, InodeSourceChunkScan)
	}
	if !hasAnomalyCode(report.Anomalies, "INODE_SET_NOT_AUTHORITATIVE") {
		t.Errorf("no INODE_SET_NOT_AUTHORITATIVE anomaly; got %+v", report.Anomalies)
	}
}

// TestCompletenessMarksASubtreeRootAsPartial checks that starting somewhere
// other than the filesystem root cannot be read as a completeness claim, since
// everything outside that subtree is unreachable by construction.
func TestCompletenessMarksASubtreeRootAsPartial(t *testing.T) {
	const subdirectory = fixtureFirstInode

	image := completenessFixture(t, []uint64{fixtureRootInode, subdirectory})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "sub", inodeNumber: subdirectory, fileType: DirEntryFileTypeDirectory},
	})
	image.addShortFormDirectory(subdirectory, fixtureRootInode, nil)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{RootPath: "/sub"})

	if report.Balanced {
		t.Fatal("a partial walk was reported as a complete reconciliation")
	}
	if !hasAnomalyCode(report.Anomalies, "PARTIAL_ROOT") {
		t.Errorf("no PARTIAL_ROOT anomaly; got %+v", report.Anomalies)
	}
}

// TestCompletenessCapsOrphanDetailWithoutDistortingCounts checks that the cap
// bounds output rather than truth: a caller that limits how many orphans are
// described must still get the right number of them.
func TestCompletenessCapsOrphanDetailWithoutDistortingCounts(t *testing.T) {
	allocated := []uint64{fixtureRootInode}
	for inodeNumber := uint64(40); inodeNumber < 46; inodeNumber++ {
		allocated = append(allocated, inodeNumber)
	}

	image := completenessFixture(t, allocated)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)
	for inodeNumber := uint64(40); inodeNumber < 46; inodeNumber++ {
		image.writeInode(inodeNumber, FileTypeRegularFile|0644, ForkTypeExtents, 1, 0)
	}

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{MaxOrphans: 2})

	if got, want := report.UnreferencedInodes, uint64(6); got != want {
		t.Errorf("unreferenced count = %d, want the complete %d", got, want)
	}
	if got, want := len(report.Orphans), 2; got != want {
		t.Errorf("described %d orphans, want %d", got, want)
	}
	if !report.OrphansTruncated {
		t.Error("OrphansTruncated not set despite the cap biting")
	}
	if !hasAnomalyCode(report.Anomalies, "ORPHAN_LIST_TRUNCATED") {
		t.Errorf("no ORPHAN_LIST_TRUNCATED anomaly; got %+v", report.Anomalies)
	}
	if !report.Balanced {
		t.Errorf("capping the orphan detail broke the reconciliation: %+v", report.Anomalies)
	}
}

// TestCompletenessSummaryStatesTheVerdict checks the human-readable form says
// plainly whether the listing can be called complete.
func TestCompletenessSummaryStatesTheVerdict(t *testing.T) {
	image := completenessFixture(t, []uint64{fixtureRootInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)

	volume := image.open(t)
	defer volume.Close()

	report := completenessReport(t, volume, InodeCompletenessOptions{})
	summary := report.Summary()

	for _, expected := range []string{"Inode Completeness", "balanced", "Inode b-tree walk"} {
		if !strings.Contains(summary, expected) {
			t.Errorf("summary does not mention %q:\n%s", expected, summary)
		}
	}
}

// TestReportIncludesCompletenessOnlyWhenAsked checks that the combined report
// stays exactly as it was for callers who did not ask for reconciliation, since
// it costs a walk of every allocation group's inode b-tree.
func TestReportIncludesCompletenessOnlyWhenAsked(t *testing.T) {
	image := completenessFixture(t, []uint64{fixtureRootInode, fixtureFirstInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "file", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.writeInode(fixtureFirstInode, FileTypeRegularFile|0644, ForkTypeExtents, 3, 0)

	volume := image.open(t)
	defer volume.Close()

	plain, err := volume.Report()
	if err != nil {
		t.Fatalf("Report failed: %v", err)
	}
	if plain.Completeness != nil {
		t.Error("completeness was included without being asked for")
	}

	reconciled, err := volume.ReportWithOptions(ReportOptions{IncludeInodeCompleteness: true})
	if err != nil {
		t.Fatalf("ReportWithOptions failed: %v", err)
	}
	if reconciled.Completeness == nil {
		t.Fatal("completeness was requested but not produced")
	}
	if !reconciled.Completeness.Balanced {
		t.Errorf("report not balanced: %+v", reconciled.Completeness.Anomalies)
	}
	if !strings.Contains(reconciled.Summary(), "Inode completeness") {
		t.Errorf("summary omits the completeness verdict:\n%s", reconciled.Summary())
	}
}

// TestCompletenessHonoursCancellation checks that a cancelled context stops the
// reconciliation rather than running it to completion.
func TestCompletenessHonoursCancellation(t *testing.T) {
	image := completenessFixture(t, []uint64{fixtureRootInode})
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)

	volume := image.open(t)
	defer volume.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := volume.InodeCompletenessReport(ctx, InodeCompletenessOptions{}); err == nil {
		t.Fatal("a cancelled context produced a report")
	}
}
