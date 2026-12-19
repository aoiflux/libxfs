package libxfs

// Tests for allocated-inode enumeration.
//
// As elsewhere in this package's fixtures, every offset and constant here is
// written out from the on-disk format rather than taken from the parser. A
// fixture that shares a constant with the code under test cannot catch a wrong
// constant.

import (
	"context"
	"encoding/binary"
	"errors"
	"strings"
	"testing"
	"time"
)

// Inode b-tree record offsets, from xfs_format.h. The four bytes after
// ir_startino are a union: one 32-bit freecount, or holemask/count/freecount.
const (
	fixtureInobtRecordSize        = 16
	fixtureInobtOffsetStartInode  = 0
	fixtureInobtOffsetFreeCount   = 4
	fixtureInobtOffsetHoleMask    = 4
	fixtureInobtOffsetSparseCount = 6
	fixtureInobtOffsetSparseFree  = 7
	fixtureInobtOffsetFreeMask    = 8

	// Short-form b-tree header sizes: v4 is magic/level/numrecs/siblings, v5
	// adds blkno, lsn, uuid, owner and crc.
	fixtureBtreeHeaderSizeV4 = 16
	fixtureBtreeHeaderSizeV5 = 56

	fixtureInobtRootBlock = 5
	fixtureAGIOffset      = 2 * 512
)

// -- fixture helpers ---------------------------------------------------------

// btreeRootOffset returns where the inode b-tree root block begins.
func (f *fixtureImage) btreeRootOffset() int {
	return fixtureInobtRootBlock * fixtureBlockSize
}

// btreeRecordAreaOffset returns where the root block's records begin.
func (f *fixtureImage) btreeRecordAreaOffset() int {
	if f.formatVersion == 5 {
		return f.btreeRootOffset() + fixtureBtreeHeaderSizeV5
	}
	return f.btreeRootOffset() + fixtureBtreeHeaderSizeV4
}

// setInodeBtreeRecords replaces the root block's leaf records wholesale.
func (f *fixtureImage) setInodeBtreeRecords(records [][fixtureInobtRecordSize]byte) {
	root := f.btreeRootOffset()
	binary.BigEndian.PutUint16(f.data[root+4:root+6], 0)
	binary.BigEndian.PutUint16(f.data[root+6:root+8], uint16(len(records)))

	area := f.btreeRecordAreaOffset()
	for index, record := range records {
		at := area + index*fixtureInobtRecordSize
		copy(f.data[at:at+fixtureInobtRecordSize], record[:])
	}
}

// classicInobtRecord builds a record in the layout used without the
// sparse-inodes feature.
func classicInobtRecord(startInode uint32, freeCount uint32, freeMask uint64) [fixtureInobtRecordSize]byte {
	var record [fixtureInobtRecordSize]byte
	binary.BigEndian.PutUint32(record[fixtureInobtOffsetStartInode:], startInode)
	binary.BigEndian.PutUint32(record[fixtureInobtOffsetFreeCount:], freeCount)
	binary.BigEndian.PutUint64(record[fixtureInobtOffsetFreeMask:], freeMask)
	return record
}

// sparseInobtRecord builds a record in the layout used with the sparse-inodes
// feature, where the same four bytes carry a hole mask and two byte counters.
func sparseInobtRecord(startInode uint32, holeMask uint16, count uint8, freeCount uint8,
	freeMask uint64) [fixtureInobtRecordSize]byte {

	var record [fixtureInobtRecordSize]byte
	binary.BigEndian.PutUint32(record[fixtureInobtOffsetStartInode:], startInode)
	binary.BigEndian.PutUint16(record[fixtureInobtOffsetHoleMask:], holeMask)
	record[fixtureInobtOffsetSparseCount] = count
	record[fixtureInobtOffsetSparseFree] = freeCount
	binary.BigEndian.PutUint64(record[fixtureInobtOffsetFreeMask:], freeMask)
	return record
}

// setAGIInodeCounts rewrites agi_count and agi_freecount.
func (f *fixtureImage) setAGIInodeCounts(count, freeCount uint32) {
	binary.BigEndian.PutUint32(f.data[fixtureAGIOffset+16:fixtureAGIOffset+20], count)
	binary.BigEndian.PutUint32(f.data[fixtureAGIOffset+28:fixtureAGIOffset+32], freeCount)
}

// setSuperblockInodeCounts rewrites sb_icount and sb_ifree.
func (f *fixtureImage) setSuperblockInodeCounts(icount, ifree uint64) {
	binary.BigEndian.PutUint64(f.data[128:136], icount)
	binary.BigEndian.PutUint64(f.data[136:144], ifree)
}

// setUnlinkedBucket points one agi_unlinked chain head at a relative inode.
func (f *fixtureImage) setUnlinkedBucket(bucket int, relativeInode uint32) {
	at := fixtureAGIOffset + 40 + bucket*4
	binary.BigEndian.PutUint32(f.data[at:at+4], relativeInode)
}

// setNextUnlinked writes an inode's di_next_unlinked link.
func (f *fixtureImage) setNextUnlinked(inodeNumber uint64, next uint32) {
	at := inodeNumber*fixtureInodeSize + 96
	binary.BigEndian.PutUint32(f.data[at:at+4], next)
}

// corruptInodeBtreeRoot destroys the b-tree root's magic so that the walk of
// that allocation group has to fail.
func (f *fixtureImage) corruptInodeBtreeRoot() {
	root := f.btreeRootOffset()
	copy(f.data[root:root+4], []byte("junk"))
}

// enumerate is the common call under test.
func enumerateFixture(t *testing.T, volume *Volume, options InodeEnumerationOptions) InodeEnumeration {
	t.Helper()
	result, err := volume.EnumerateAllocatedInodes(context.Background(), options)
	if err != nil {
		t.Fatalf("EnumerateAllocatedInodes failed: %v", err)
	}
	return result
}

// -- record decoding ---------------------------------------------------------

// TestInodeChunkRecordLayoutDependsOnSparseFeature pins the single most
// dangerous thing about these records: the same sixteen bytes mean different
// things depending on a superblock feature bit, and the difference is silent.
//
// The record below has ir_holemask 0x00f0 and ir_count 48. Read as a classic
// record those same bytes are a freecount of 15,728,656.
func TestInodeChunkRecordLayoutDependsOnSparseFeature(t *testing.T) {
	record := sparseInobtRecord(64, 0x00f0, 48, 3, 0x0000000000000007)
	buffer := record[:]

	sparse, ok := parseInodeChunkRecord(buffer, 0, true)
	if !ok {
		t.Fatal("sparse decode failed")
	}
	if sparse.HoleMask != 0x00f0 {
		t.Errorf("sparse decode: hole mask = 0x%04x, want 0x00f0", sparse.HoleMask)
	}
	if sparse.Count != 48 {
		t.Errorf("sparse decode: count = %d, want 48", sparse.Count)
	}
	if sparse.FreeCount != 3 {
		t.Errorf("sparse decode: free count = %d, want 3", sparse.FreeCount)
	}

	classic, ok := parseInodeChunkRecord(buffer, 0, false)
	if !ok {
		t.Fatal("classic decode failed")
	}
	if classic.HoleMask != 0 {
		t.Errorf("classic decode: hole mask = 0x%04x, want 0", classic.HoleMask)
	}
	if classic.Count != 64 {
		t.Errorf("classic decode: count = %d, want 64", classic.Count)
	}
	if classic.FreeCount != 0x00f03003 {
		t.Errorf("classic decode: free count = %d, want %d", classic.FreeCount, 0x00f03003)
	}

	// The consequence that matters: decoding the sparse record as a classic one
	// hides the hole, so slot 16 would be reported as a real inode.
	if !sparse.IsHole(16) {
		t.Error("sparse decode: slot 16 should be a hole")
	}
	if classic.IsHole(16) {
		t.Error("classic decode: slot 16 should not be reported as a hole")
	}
}

// TestInodeChunkSlotsAreClassified checks the three states a slot can be in.
func TestInodeChunkSlotsAreClassified(t *testing.T) {
	// Holes in the first four slots (mask bit 0) and slots 8..11 (mask bit 2);
	// slots 4 and 5 free; everything else allocated.
	chunk := InodeChunk{
		StartInode: 1000,
		HoleMask:   0b0000_0000_0000_0101,
		Count:      56,
		FreeCount:  2,
		FreeMask:   0b11_0000,
	}

	cases := []struct {
		slot                        int
		hole, free, allocated       bool
		expectedAbsoluteInodeNumber uint64
	}{
		{slot: 0, hole: true, expectedAbsoluteInodeNumber: 1000},
		{slot: 3, hole: true, expectedAbsoluteInodeNumber: 1003},
		{slot: 4, free: true, expectedAbsoluteInodeNumber: 1004},
		{slot: 5, free: true, expectedAbsoluteInodeNumber: 1005},
		{slot: 6, allocated: true, expectedAbsoluteInodeNumber: 1006},
		{slot: 9, hole: true, expectedAbsoluteInodeNumber: 1009},
		{slot: 63, allocated: true, expectedAbsoluteInodeNumber: 1063},
	}

	for _, testCase := range cases {
		if got := chunk.IsHole(testCase.slot); got != testCase.hole {
			t.Errorf("slot %d: IsHole = %v, want %v", testCase.slot, got, testCase.hole)
		}
		if got := chunk.IsFree(testCase.slot); got != testCase.free {
			t.Errorf("slot %d: IsFree = %v, want %v", testCase.slot, got, testCase.free)
		}
		if got := chunk.IsAllocated(testCase.slot); got != testCase.allocated {
			t.Errorf("slot %d: IsAllocated = %v, want %v", testCase.slot, got, testCase.allocated)
		}
		if got := chunk.InodeNumber(testCase.slot); got != testCase.expectedAbsoluteInodeNumber {
			t.Errorf("slot %d: InodeNumber = %d, want %d",
				testCase.slot, got, testCase.expectedAbsoluteInodeNumber)
		}
	}

	// Eight slots are holes and two of the rest are free.
	if got, want := chunk.AllocatedCount(), 64-8-2; got != want {
		t.Errorf("AllocatedCount = %d, want %d", got, want)
	}

	// A hole is not free space: nothing should be reported for those slots.
	for _, inodeNumber := range chunk.AllocatedInodes(nil) {
		slot := int(inodeNumber - chunk.StartInode)
		if chunk.IsHole(slot) {
			t.Errorf("AllocatedInodes returned inode %d, which is in a hole", inodeNumber)
		}
	}
}

// TestInodeChunkRecordConsistencyIsChecked exercises the cross-field rules the
// kernel's own inode b-tree verifier applies.
func TestInodeChunkRecordConsistencyIsChecked(t *testing.T) {
	cases := []struct {
		name        string
		chunk       InodeChunk
		wantProblem string
	}{
		{
			name:  "intact classic record",
			chunk: InodeChunk{Count: 64, FreeCount: 2, FreeMask: 0b11},
		},
		{
			name:  "intact sparse record",
			chunk: InodeChunk{HoleMask: 0b1111, Count: 48, FreeCount: 1, FreeMask: 1 << 16},
		},
		{
			name:        "count below the four inode granularity",
			chunk:       InodeChunk{Count: 2},
			wantProblem: "ir_count",
		},
		{
			name:        "count disagrees with hole mask",
			chunk:       InodeChunk{HoleMask: 0b1111, Count: 64},
			wantProblem: "ir_holemask",
		},
		{
			name:        "free count disagrees with free mask",
			chunk:       InodeChunk{Count: 64, FreeCount: 5, FreeMask: 0b11},
			wantProblem: "ir_free",
		},
		{
			name:        "free bits inside a hole are not counted",
			chunk:       InodeChunk{HoleMask: 0b1, Count: 60, FreeCount: 0, FreeMask: 0b1111},
			wantProblem: "",
		},
		{
			name:        "start inode not chunk aligned",
			chunk:       InodeChunk{RelativeStartInode: 3, Count: 64},
			wantProblem: "chunk aligned",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			problem := checkInodeChunkRecord(testCase.chunk)
			switch {
			case testCase.wantProblem == "" && problem != "":
				t.Fatalf("record rejected unexpectedly: %s", problem)
			case testCase.wantProblem != "" && problem == "":
				t.Fatalf("record accepted, expected a complaint about %q", testCase.wantProblem)
			case testCase.wantProblem != "" && !strings.Contains(problem, testCase.wantProblem):
				t.Fatalf("complaint %q does not mention %q", problem, testCase.wantProblem)
			}
		})
	}
}

// -- enumeration -------------------------------------------------------------

// TestOpenInodeTellsInUseFreeAndUnreadableApart pins the states OpenInode
// documents, which a caller comparing two captures relies on when a walk left
// an inode out and it has to ask why: in use, not allocated, not a number this
// volume can hold, and unreadable are different answers, and the last must
// never pass for any of the others.
func TestOpenInodeTellsInUseFreeAndUnreadableApart(t *testing.T) {
	const (
		inUse      = fixtureFirstInode
		free       = fixtureFirstInode + 1
		unreadable = fixtureFirstInode + 2
		// Inodes are numbered past the one chunk the b-tree describes.
		uncovered = fixtureInodesPerChunk + 1
	)

	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)
	for _, inode := range []uint64{inUse, free, unreadable} {
		image.writeInode(inode, FileTypeRegularFile|0644, ForkTypeExtents, 0, 0)
	}
	image.setInodeBtreeRecords([][fixtureInobtRecordSize]byte{
		classicInobtRecord(0, 1, uint64(1)<<free),
	})
	image.writeAt(unreadable*fixtureInodeSize, []byte("XX"))

	volume := image.open(t)
	defer volume.Close()

	if _, err := volume.OpenInode(inUse); err != nil {
		t.Errorf("in-use inode: err = %v, want nil", err)
	}
	for _, inode := range []uint64{free, uncovered} {
		if _, err := volume.OpenInode(inode); !errors.Is(err, ErrInodeNotFound) {
			t.Errorf("inode %d: err = %v, want ErrInodeNotFound", inode, err)
		}
	}
	// The fixture has one allocation group, so this names none.
	if _, err := volume.OpenInode(uint64(1) << 40); !errors.Is(err, ErrInvalidInodeNumber) {
		t.Errorf("inode outside every allocation group: err = %v, want ErrInvalidInodeNumber", err)
	}
	_, err := volume.OpenInode(unreadable)
	if err == nil || errors.Is(err, ErrInodeNotFound) || !errors.Is(err, ErrInvalidInode) {
		t.Errorf("unreadable inode: err = %v, want ErrInvalidInode and not ErrInodeNotFound", err)
	}
}

// TestEnumerateAllocatedInodesReadsTheBtree checks the basic contract on the
// default fixture, whose single record marks all 64 inodes of one chunk in use.
func TestEnumerateAllocatedInodesReadsTheBtree(t *testing.T) {
	for _, formatVersion := range []uint8{4, 5} {
		image := newFixtureImage(formatVersion, 0)
		volume := image.open(t)
		defer volume.Close()

		result := enumerateFixture(t, volume, InodeEnumerationOptions{IncludeChunks: true})

		if result.Source != InodeSourceInodeBtree {
			t.Errorf("v%d: source = %q, want %q", formatVersion, result.Source, InodeSourceInodeBtree)
		}
		if !result.Balanced {
			t.Errorf("v%d: enumeration not balanced: %+v", formatVersion, result.Anomalies)
		}
		if got, want := len(result.Inodes), fixtureInodesPerChunk; got != want {
			t.Errorf("v%d: enumerated %d inodes, want %d", formatVersion, got, want)
		}
		if got, want := result.AllocatedCount, uint64(fixtureInodesPerChunk); got != want {
			t.Errorf("v%d: allocated count = %d, want %d", formatVersion, got, want)
		}
		if got, want := len(result.Chunks), 1; got != want {
			t.Errorf("v%d: kept %d chunks, want %d", formatVersion, got, want)
		}

		for index := 1; index < len(result.Inodes); index++ {
			if result.Inodes[index] <= result.Inodes[index-1] {
				t.Fatalf("v%d: inode numbers are not ascending at index %d", formatVersion, index)
			}
		}
	}
}

// TestEnumerateAllocatedInodesIncludesUnreachableInodes is the point of the
// whole exercise: an inode that no directory refers to is still enumerated.
func TestEnumerateAllocatedInodesIncludesUnreachableInodes(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "reachable", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.writeInode(fixtureFirstInode, FileTypeRegularFile|0644, ForkTypeExtents, 0, 0)

	// An inode with no directory entry anywhere. It is allocated by the
	// b-tree record the fixture already wrote.
	const orphanInode = fixtureFirstInode + 1
	image.writeInode(orphanInode, FileTypeRegularFile|0600, ForkTypeExtents, 4096, 1)

	volume := image.open(t)
	defer volume.Close()

	entries, err := volume.ListDirectoryEntries(fixtureRootInode)
	if err != nil {
		t.Fatalf("ListDirectoryEntries failed: %v", err)
	}
	for _, entry := range entries {
		if entry.InodeNumber == orphanInode {
			t.Fatal("fixture is wrong: the orphan is reachable from the root")
		}
	}

	result := enumerateFixture(t, volume, InodeEnumerationOptions{})
	if !containsInode(result.Inodes, orphanInode) {
		t.Errorf("inode %d is allocated but was not enumerated", orphanInode)
	}
}

// TestEnumerateAllocatedInodesSkipsSparseHoles checks that slots with no
// backing disk are not reported as inodes.
func TestEnumerateAllocatedInodesSkipsSparseHoles(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.setFeaturesIncompat(FeatureIncompatSparseInodes)

	// One chunk at relative inode 0 whose first 16 slots are holes: hole mask
	// bits 0..3, so ir_count is 48. Nothing is free.
	image.setInodeBtreeRecords([][fixtureInobtRecordSize]byte{
		sparseInobtRecord(0, 0x000f, 48, 0, 0),
	})
	image.setAGIInodeCounts(48, 0)
	image.setSuperblockInodeCounts(48, 0)

	volume := image.open(t)
	defer volume.Close()

	result := enumerateFixture(t, volume, InodeEnumerationOptions{})
	if !result.Balanced {
		t.Errorf("enumeration not balanced: %+v", result.Anomalies)
	}
	if got, want := len(result.Inodes), 48; got != want {
		t.Fatalf("enumerated %d inodes, want %d", got, want)
	}
	if result.Inodes[0] != 16 {
		t.Errorf("first enumerated inode = %d, want 16 (0..15 are holes)", result.Inodes[0])
	}
	for _, inodeNumber := range result.Inodes {
		if inodeNumber < 16 {
			t.Errorf("inode %d lies in a hole and should not be enumerated", inodeNumber)
		}
	}
}

// TestSparseFixtureHoldsKernelSparseChunks checks the sparse corpus fixture for
// what it was built to hold: inode chunks the kernel could allocate only part
// of.
//
// The test above checks hole masks against a record written from this
// package's own reading of the format. Only an image the kernel made can show
// that the reading is right. A rebuild that came out with whole chunks only
// would leave the oracle tests passing without testing a hole mask at all, and
// this is the test that notices. The walk must also reconcile with the AGI
// headers and with the free inode b-tree, which carries the same sparse record
// wherever a sparse chunk has a free inode.
func TestSparseFixtureHoldsKernelSparseChunks(t *testing.T) {
	volume := openCapabilityFixture(t, "sparse")

	chunks, sparse, sparseWithFree := 0, 0, 0
	result, err := volume.WalkInodeChunks(context.Background(),
		InodeEnumerationOptions{VerifyFreeInodeBtree: true},
		func(chunk InodeChunk) error {
			chunks++
			if chunk.HoleMask != 0 {
				sparse++
				if chunk.FreeCount > 0 {
					sparseWithFree++
				}
			}
			return nil
		})
	if err != nil {
		t.Fatalf("WalkInodeChunks: %v", err)
	}
	if sparse == 0 {
		t.Fatalf("none of the sparse fixture's %d inode chunks is sparse, so nothing tests a hole mask "+
			"on an image the kernel made; rebuild it with tools/corpus/mkcorpus.sh sparse", chunks)
	}
	if !result.Balanced || len(result.Anomalies) != 0 {
		t.Fatalf("the walk over %d sparse chunks did not reconcile: balanced %v, anomalies %+v",
			sparse, result.Balanced, result.Anomalies)
	}
	t.Logf("%d of %d chunks are sparse, %d of those with free inodes", sparse, chunks, sparseWithFree)
}

// TestEnumerateAllocatedInodesExcludesFreeSlots checks that free slots are
// counted but not enumerated.
//
// A free slot still has an inode's worth of bytes behind it, and often the
// remains of the file that used to live there, but it is not an allocated
// inode and reporting it as one would inflate every count built on this.
func TestEnumerateAllocatedInodesExcludesFreeSlots(t *testing.T) {
	image := newFixtureImage(5, 0)

	// Slots 0, 1 and 63 free; the other 61 in use.
	const freeMask = uint64(1)<<0 | uint64(1)<<1 | uint64(1)<<63
	image.setInodeBtreeRecords([][fixtureInobtRecordSize]byte{
		classicInobtRecord(0, 3, freeMask),
	})
	image.setAGIInodeCounts(64, 3)
	image.setSuperblockInodeCounts(64, 3)

	volume := image.open(t)
	defer volume.Close()

	result := enumerateFixture(t, volume, InodeEnumerationOptions{})
	if !result.Balanced {
		t.Errorf("enumeration not balanced: %+v", result.Anomalies)
	}
	if got, want := len(result.Inodes), 61; got != want {
		t.Fatalf("enumerated %d inodes, want %d", got, want)
	}
	if got, want := result.FreeCount, uint64(3); got != want {
		t.Errorf("free count = %d, want %d", got, want)
	}
	if got, want := result.BackedSlotCount, uint64(64); got != want {
		t.Errorf("backed slot count = %d, want %d", got, want)
	}
	for _, freeInode := range []uint64{0, 1, 63} {
		if containsInode(result.Inodes, freeInode) {
			t.Errorf("inode %d is free but was enumerated as allocated", freeInode)
		}
	}
}

// TestEnumerateAllocatedInodesReportsAGIDisagreement checks that a walk which
// does not match the AGI header says so rather than quietly returning its own
// answer.
func TestEnumerateAllocatedInodesReportsAGIDisagreement(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.setAGIInodeCounts(64, 8)

	volume := image.open(t)
	defer volume.Close()

	result := enumerateFixture(t, volume, InodeEnumerationOptions{})
	if result.Balanced {
		t.Fatal("enumeration reported balanced despite disagreeing with the AGI")
	}
	if !hasAnomalyCode(result.Anomalies, "AGI_COUNT_MISMATCH") {
		t.Errorf("no AGI_COUNT_MISMATCH anomaly; got %+v", result.Anomalies)
	}
}

// TestEnumerateAllocatedInodesRejectsDamageByDefault checks that the strict
// default refuses rather than guessing.
func TestEnumerateAllocatedInodesRejectsDamageByDefault(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.corruptInodeBtreeRoot()

	volume := image.open(t)
	defer volume.Close()

	_, err := volume.EnumerateAllocatedInodes(context.Background(), InodeEnumerationOptions{})
	if err == nil {
		t.Fatal("a damaged inode b-tree was accepted without BestEffort")
	}
	if !errors.Is(err, ErrInvalidInode) {
		t.Errorf("error = %v, want it to wrap ErrInvalidInode", err)
	}
}

// TestEnumerateAllocatedInodesFallsBackToScanning checks that BestEffort
// recovers what it can from an allocation group whose b-tree is unusable, and
// that the result is labelled so a caller cannot mistake it for the real thing.
func TestEnumerateAllocatedInodesFallsBackToScanning(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "file", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.writeInode(fixtureFirstInode, FileTypeRegularFile|0644, ForkTypeExtents, 0, 0)
	image.corruptInodeBtreeRoot()

	volume := image.open(t)
	defer volume.Close()

	result := enumerateFixture(t, volume, InodeEnumerationOptions{BestEffort: true})

	if result.Source != InodeSourceChunkScan {
		t.Errorf("source = %q, want %q", result.Source, InodeSourceChunkScan)
	}
	if result.Balanced {
		t.Error("a scanned result must never be reported as balanced")
	}
	if !hasAnomalyCode(result.Anomalies, "INODE_BTREE_WALK_FAILED") {
		t.Errorf("no INODE_BTREE_WALK_FAILED anomaly; got %+v", result.Anomalies)
	}
	if !hasAnomalyCode(result.Anomalies, "INODE_CHUNK_SCAN_USED") {
		t.Errorf("no INODE_CHUNK_SCAN_USED anomaly; got %+v", result.Anomalies)
	}

	// The scan infers allocation from di_mode, so the inodes the fixture
	// actually wrote should come back.
	for _, inodeNumber := range []uint64{fixtureRootInode, fixtureFirstInode} {
		if !containsInode(result.Inodes, inodeNumber) {
			t.Errorf("scan did not recover inode %d", inodeNumber)
		}
	}
}

// TestChunkScanStopsAtTheEndOfTheVolume checks that a group claiming more
// blocks than exist does not send the fallback scan reading to that claimed end.
//
// Every field the scan bounds itself by comes from the image, so an image can
// state any size it likes. Real damage is localised and worth reading past; a
// run of failures means the scan has left the medium, and following a fabricated
// size to its end is unbounded work with nothing to find. Found by fuzzing,
// where it stalled the enumeration target outright.
func TestChunkScanStopsAtTheEndOfTheVolume(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.corruptInodeBtreeRoot()

	// agi_length far beyond the image, alongside a superblock that agrees the
	// filesystem is that large, so nothing else bounds the sweep first.
	//
	// sb_agblklog is capped by the inode addressing check, so 26 is as large as
	// this geometry allows: 26 block bits plus 4 inodes-per-block bits is 30,
	// and the relative inode number must stay under 32 bits.
	binary.BigEndian.PutUint32(image.data[fixtureAGIOffset+12:fixtureAGIOffset+16], 1<<26)
	binary.BigEndian.PutUint64(image.data[8:16], 1<<40)
	binary.BigEndian.PutUint32(image.data[84:88], 1<<26)
	image.data[124] = 26

	volume := image.open(t)
	defer volume.Close()

	done := make(chan InodeEnumeration, 1)
	go func() {
		result, err := volume.EnumerateAllocatedInodes(context.Background(),
			InodeEnumerationOptions{BestEffort: true})
		if err != nil {
			close(done)
			return
		}
		done <- result
	}()

	select {
	case result, ok := <-done:
		if !ok {
			return
		}
		if !hasAnomalyCode(result.Anomalies, "INODE_CHUNK_SCAN_PAST_END") {
			t.Errorf("no INODE_CHUNK_SCAN_PAST_END anomaly; got %+v", result.Anomalies)
		}
		if len(result.Anomalies) > 64 {
			t.Errorf("recorded %d anomalies; a scan past the end must not accumulate one per span",
				len(result.Anomalies))
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the scan did not stop after running off the end of the volume")
	}
}

// TestOpenTerminatesOnAnOverstatedAllocationGroupCount checks that a superblock
// claiming four billion allocation groups does not send Open into a loop that
// never ends.
//
// The per-group offset is the product of three fields the image controls. In
// int64 that product overflows, and a wrapped offset lands back inside the
// volume instead of past its end, so every read succeeds and the loop runs to
// the claimed count. Found by fuzzing the enumeration path, which stalled on
// inputs that never reached the enumeration at all.
func TestOpenTerminatesOnAnOverstatedAllocationGroupCount(t *testing.T) {
	image := newFixtureImage(5, 0)
	binary.BigEndian.PutUint32(image.data[88:92], 0xffffffff)
	binary.BigEndian.PutUint32(image.data[84:88], 1<<26)
	binary.BigEndian.PutUint64(image.data[8:16], 1<<40)
	image.data[124] = 26

	done := make(chan error, 1)
	go func() {
		volume, err := Open(&mockReaderAt{data: image.data})
		if volume != nil {
			_ = volume.Close()
		}
		done <- err
	}()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a superblock claiming four billion allocation groups was accepted")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("Open did not terminate on an overstated allocation group count")
	}
}

// TestWalkInodeChunksStreams checks that the streaming form sees every record
// and retains nothing.
func TestWalkInodeChunksStreams(t *testing.T) {
	image := newFixtureImage(5, 0)
	volume := image.open(t)
	defer volume.Close()

	var streamed []uint64
	result, err := volume.WalkInodeChunks(context.Background(), InodeEnumerationOptions{},
		func(chunk InodeChunk) error {
			streamed = chunk.AllocatedInodes(streamed)
			return nil
		})
	if err != nil {
		t.Fatalf("WalkInodeChunks failed: %v", err)
	}

	if len(result.Inodes) != 0 {
		t.Errorf("streaming walk retained %d inode numbers, want none", len(result.Inodes))
	}
	if got, want := uint64(len(streamed)), result.AllocatedCount; got != want {
		t.Errorf("streamed %d inodes but counted %d", got, want)
	}
}

// TestWalkInodeChunksPropagatesCallbackError checks that a caller can stop the
// walk.
func TestWalkInodeChunksPropagatesCallbackError(t *testing.T) {
	image := newFixtureImage(5, 0)
	volume := image.open(t)
	defer volume.Close()

	stop := errors.New("enough")
	_, err := volume.WalkInodeChunks(context.Background(), InodeEnumerationOptions{},
		func(InodeChunk) error { return stop })
	if !errors.Is(err, stop) {
		t.Fatalf("error = %v, want it to wrap the callback's error", err)
	}
}

// TestEnumerateAllocatedInodesHonoursCancellation checks that a cancelled
// context stops the walk.
func TestEnumerateAllocatedInodesHonoursCancellation(t *testing.T) {
	image := newFixtureImage(5, 0)
	volume := image.open(t)
	defer volume.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := volume.EnumerateAllocatedInodes(ctx, InodeEnumerationOptions{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

// TestEnumerateAllocatedInodesCapsCollection checks that MaxInodes bounds the
// returned set while leaving the counts complete, since a truncated count would
// silently break every reconciliation built on it.
func TestEnumerateAllocatedInodesCapsCollection(t *testing.T) {
	image := newFixtureImage(5, 0)
	volume := image.open(t)
	defer volume.Close()

	result := enumerateFixture(t, volume, InodeEnumerationOptions{MaxInodes: 10})

	if got, want := len(result.Inodes), 10; got != want {
		t.Errorf("collected %d inodes, want %d", got, want)
	}
	if !result.Truncated {
		t.Error("Truncated not set despite the cap biting")
	}
	if got, want := result.AllocatedCount, uint64(fixtureInodesPerChunk); got != want {
		t.Errorf("allocated count = %d, want the complete %d", got, want)
	}
	if !hasAnomalyCode(result.Anomalies, "INODE_ENUMERATION_TRUNCATED") {
		t.Errorf("no INODE_ENUMERATION_TRUNCATED anomaly; got %+v", result.Anomalies)
	}
}

// TestInodeNumbersAboveThirtyTwoBitsAreAddressable checks that an inode number
// past the 32-bit boundary can still be opened.
//
// Inode numbers are composed from an allocation group index and an offset
// within it, so on a filesystem with many groups they exceed 32 bits long
// before anything else about them changes. Rejecting them would make every such
// filesystem's upper groups invisible.
func TestInodeNumbersAboveThirtyTwoBitsAreAddressable(t *testing.T) {
	image := newFixtureImage(5, 0)
	volume := image.open(t)
	defer volume.Close()

	// The fixture has one allocation group, so a number in group 1 is out of
	// range. What must not happen is a complaint about its magnitude.
	const beyondThirtyTwoBits = uint64(1) << 40
	_, err := volume.OpenInode(beyondThirtyTwoBits)
	if err == nil {
		t.Fatal("expected an error for an inode outside the volume")
	}
	if !strings.Contains(err.Error(), "allocation group") {
		t.Errorf("error = %v, want it to be about the allocation group rather than the number's size", err)
	}
}

// -- unlinked chains ---------------------------------------------------------

// TestUnlinkedInodesFollowsChains checks recovery of files that were deleted
// while still open.
func TestUnlinkedInodesFollowsChains(t *testing.T) {
	image := newFixtureImage(5, 0)

	// Two inodes on one chain, and a third on another bucket. Chain order runs
	// from the bucket head through di_next_unlinked to the terminator.
	const (
		firstUnlinked  = 40
		secondUnlinked = 41
		otherUnlinked  = 50
	)
	for _, inodeNumber := range []uint64{firstUnlinked, secondUnlinked, otherUnlinked} {
		image.writeInode(inodeNumber, FileTypeRegularFile|0644, ForkTypeExtents, 128, 1)
	}

	image.setUnlinkedBucket(3, firstUnlinked)
	image.setNextUnlinked(firstUnlinked, secondUnlinked)
	image.setNextUnlinked(secondUnlinked, fixtureNullInode)

	image.setUnlinkedBucket(7, otherUnlinked)
	image.setNextUnlinked(otherUnlinked, fixtureNullInode)

	volume := image.open(t)
	defer volume.Close()

	unlinked, anomalies, err := volume.UnlinkedInodes(context.Background())
	if err != nil {
		t.Fatalf("UnlinkedInodes failed: %v", err)
	}
	if len(anomalies) != 0 {
		t.Errorf("unexpected anomalies: %+v", anomalies)
	}
	if got, want := len(unlinked), 3; got != want {
		t.Fatalf("found %d unlinked inodes, want %d", got, want)
	}

	byInode := make(map[uint64]UnlinkedInode, len(unlinked))
	for _, entry := range unlinked {
		byInode[entry.InodeNumber] = entry
	}

	if entry := byInode[firstUnlinked]; entry.Bucket != 3 || entry.Position != 0 {
		t.Errorf("inode %d: bucket %d position %d, want bucket 3 position 0",
			firstUnlinked, entry.Bucket, entry.Position)
	}
	if entry := byInode[secondUnlinked]; entry.Bucket != 3 || entry.Position != 1 {
		t.Errorf("inode %d: bucket %d position %d, want bucket 3 position 1",
			secondUnlinked, entry.Bucket, entry.Position)
	}
	if entry := byInode[otherUnlinked]; entry.Bucket != 7 {
		t.Errorf("inode %d: bucket %d, want 7", otherUnlinked, entry.Bucket)
	}
}

// TestUnlinkedChainLoopIsReported checks that a chain pointing back at itself
// is stopped and reported rather than followed forever.
func TestUnlinkedChainLoopIsReported(t *testing.T) {
	image := newFixtureImage(5, 0)
	const first, second = 40, 41
	image.writeInode(first, FileTypeRegularFile|0644, ForkTypeExtents, 0, 0)
	image.writeInode(second, FileTypeRegularFile|0644, ForkTypeExtents, 0, 0)

	image.setUnlinkedBucket(1, first)
	image.setNextUnlinked(first, second)
	image.setNextUnlinked(second, first)

	volume := image.open(t)
	defer volume.Close()

	unlinked, anomalies, err := volume.UnlinkedInodes(context.Background())
	if err != nil {
		t.Fatalf("UnlinkedInodes failed: %v", err)
	}
	if got, want := len(unlinked), 2; got != want {
		t.Errorf("recovered %d inodes before the loop, want %d", got, want)
	}
	if !hasAnomalyCode(anomalies, "UNLINKED_CHAIN_LOOPS") {
		t.Errorf("no UNLINKED_CHAIN_LOOPS anomaly; got %+v", anomalies)
	}
}

// TestZeroedUnlinkedArrayIsReportedOnce checks that an AGI whose unlinked array
// was never written produces one clear finding rather than 64 broken chains.
func TestZeroedUnlinkedArrayIsReportedOnce(t *testing.T) {
	image := newFixtureImage(5, 0)
	for bucket := 0; bucket < fixtureUnlinkedBuckets; bucket++ {
		image.setUnlinkedBucket(bucket, 0)
	}

	volume := image.open(t)
	defer volume.Close()

	unlinked, anomalies, err := volume.UnlinkedInodes(context.Background())
	if err != nil {
		t.Fatalf("UnlinkedInodes failed: %v", err)
	}
	if len(unlinked) != 0 {
		t.Errorf("recovered %d inodes from a zeroed unlinked array, want none", len(unlinked))
	}
	if got, want := len(anomalies), 1; got != want {
		t.Fatalf("recorded %d anomalies, want %d: %+v", got, want, anomalies)
	}
	if anomalies[0].Code != "AGI_UNLINKED_UNINITIALISED" {
		t.Errorf("anomaly code = %q, want AGI_UNLINKED_UNINITIALISED", anomalies[0].Code)
	}
}

// TestAllocationGroupInodeInfoExposesAccounting checks the AGI accessor.
func TestAllocationGroupInodeInfoExposesAccounting(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.setAGIInodeCounts(64, 7)

	volume := image.open(t)
	defer volume.Close()

	if got, want := volume.AllocationGroupCount(), 1; got != want {
		t.Fatalf("AllocationGroupCount = %d, want %d", got, want)
	}

	info, err := volume.AllocationGroupInodeInfo(0)
	if err != nil {
		t.Fatalf("AllocationGroupInodeInfo failed: %v", err)
	}
	if info.Count != 64 || info.FreeCount != 7 {
		t.Errorf("count/freecount = %d/%d, want 64/7", info.Count, info.FreeCount)
	}
	if got, want := info.AllocatedInodes(), uint32(57); got != want {
		t.Errorf("AllocatedInodes = %d, want %d", got, want)
	}
	if info.Length != fixtureAGBlocks {
		t.Errorf("Length = %d, want %d", info.Length, fixtureAGBlocks)
	}
	if info.HasUnlinkedInodes() {
		t.Error("HasUnlinkedInodes is true for a fixture with no unlinked inodes")
	}

	if _, err := volume.AllocationGroupInodeInfo(1); err == nil {
		t.Error("expected an error for an out of range allocation group")
	}
}

// TestSuperblockInodeCountersAreExposed checks the superblock accounting and
// the underflow guard on a damaged pair of counters.
func TestSuperblockInodeCountersAreExposed(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.setSuperblockInodeCounts(4096, 96)

	volume := image.open(t)
	defer volume.Close()

	superblock := volume.Superblock()
	if superblock.Icount != 4096 || superblock.Ifree != 96 {
		t.Fatalf("icount/ifree = %d/%d, want 4096/96", superblock.Icount, superblock.Ifree)
	}
	if got, want := superblock.AllocatedInodes(), uint64(4000); got != want {
		t.Errorf("AllocatedInodes = %d, want %d", got, want)
	}

	damaged := Superblock{Icount: 10, Ifree: 99}
	if got := damaged.AllocatedInodes(); got != 0 {
		t.Errorf("AllocatedInodes on damaged counters = %d, want 0 rather than a wrapped value", got)
	}
}

// -- helpers -----------------------------------------------------------------

func containsInode(inodes []uint64, wanted uint64) bool {
	for _, inodeNumber := range inodes {
		if inodeNumber == wanted {
			return true
		}
	}
	return false
}

func hasAnomalyCode(anomalies []ReportAnomaly, code string) bool {
	for _, anomaly := range anomalies {
		if anomaly.Code == code {
			return true
		}
	}
	return false
}
