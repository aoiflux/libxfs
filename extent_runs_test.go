package libxfs

import (
	"context"
	"encoding/binary"
	"reflect"
	"testing"
)

// newGeometryImage builds a superblock whose allocation groups are deliberately
// not a power of two blocks long, so that the stride between groups on disk
// differs from 1<<sb_agblklog.
//
// That difference is the whole reason an fsblock cannot be scaled directly, and
// the single allocation group in the ordinary fixture cannot show it: group
// zero is the one group where the naive and correct answers agree.
//
// Offsets are taken from xfs_dsb, not from the parser's constants.
func newGeometryImage(t *testing.T, agBlocks uint32, agBlockLog uint8, agCount uint32) *Volume {
	t.Helper()
	return newGeometryImageWithOptions(t, agBlocks, agBlockLog, agCount, Options{})
}

// newGeometryImageWithOptions is newGeometryImage with open-time options, so a
// test can reach the same synthetic geometry through a base offset.
func newGeometryImageWithOptions(t *testing.T, agBlocks uint32, agBlockLog uint8,
	agCount uint32, options Options) *Volume {

	t.Helper()

	const blockSize = 4096
	const sectorSize = 512
	const inodeSize = 256
	const inodesPerBlock = 16
	const inodesPerBlockLog = 4
	const unlinkedBuckets = 64
	const nullInode = uint32(0xffffffff)

	totalBlocks := uint64(agBlocks) * uint64(agCount)
	data := make([]byte, totalBlocks*blockSize)

	superblock := make([]byte, 512)
	copy(superblock[0:4], []byte("XFSB"))
	binary.BigEndian.PutUint32(superblock[4:8], blockSize)
	binary.BigEndian.PutUint64(superblock[8:16], totalBlocks)
	binary.BigEndian.PutUint64(superblock[56:64], 32)
	binary.BigEndian.PutUint32(superblock[84:88], agBlocks)
	binary.BigEndian.PutUint32(superblock[88:92], agCount)
	binary.BigEndian.PutUint16(superblock[100:102], 0x0010|5)
	binary.BigEndian.PutUint16(superblock[102:104], sectorSize)
	binary.BigEndian.PutUint16(superblock[104:106], inodeSize)
	binary.BigEndian.PutUint16(superblock[106:108], inodesPerBlock)
	superblock[123] = inodesPerBlockLog
	superblock[124] = agBlockLog

	// Every allocation group carries a copy of the superblock and its own AGI.
	// Without them the volume will not open, and a single-group image cannot
	// show the difference this test is about.
	for group := uint64(0); group < uint64(agCount); group++ {
		base := group * uint64(agBlocks) * blockSize
		copy(data[base:base+512], superblock)

		agi := base + 2*sectorSize
		copy(data[agi:agi+4], []byte("XAGI"))
		binary.BigEndian.PutUint32(data[agi+4:agi+8], 1)
		binary.BigEndian.PutUint32(data[agi+8:agi+12], uint32(group))
		binary.BigEndian.PutUint32(data[agi+12:agi+16], agBlocks)
		for bucket := uint64(0); bucket < unlinkedBuckets; bucket++ {
			at := agi + 40 + bucket*4
			binary.BigEndian.PutUint32(data[at:at+4], nullInode)
		}
	}

	// A base offset means the volume does not start at byte zero of the
	// reader, so the image is prefixed rather than relocated: the filesystem
	// itself is byte for byte the same.
	if options.BaseOffset > 0 {
		prefixed := make([]byte, options.BaseOffset+int64(len(data)))
		for i := range prefixed {
			prefixed[i] = 0xa5
		}
		copy(prefixed[options.BaseOffset:], data)
		data = prefixed
	}

	volume, err := OpenWithOptions(&mockReaderAt{data: data}, options)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	t.Cleanup(func() { _ = volume.Close() })
	return volume
}

// TestFileSystemBlockOffsetUnpacksAllocationGroup is the regression this whole
// API exists for: a block in group two must resolve through sb_agblocks, not
// through 1<<sb_agblklog.
func TestFileSystemBlockOffsetUnpacksAllocationGroup(t *testing.T) {
	const agBlocks = 6
	const agBlockLog = 3 // 1<<3 == 8, deliberately unequal to agBlocks
	const blockSize = 4096

	volume := newGeometryImage(t, agBlocks, agBlockLog, 4)

	for _, group := range []uint64{0, 1, 2, 3} {
		const relativeBlock = 5
		fsblock := group<<agBlockLog | relativeBlock

		offset, err := volume.FileSystemBlockOffset(fsblock)
		if err != nil {
			t.Fatalf("group %d: FileSystemBlockOffset(%d) failed: %v", group, fsblock, err)
		}

		want := int64((group*agBlocks + relativeBlock) * blockSize)
		if offset != want {
			t.Errorf("group %d: offset = %d, want %d", group, offset, want)
		}

		// The naive reading is what a caller is forced into without this
		// conversion. It must agree only for group zero.
		naive := int64(fsblock * blockSize)
		if group == 0 && offset != naive {
			t.Errorf("group 0: offset %d should equal the naive %d", offset, naive)
		}
		if group != 0 && offset == naive {
			t.Errorf("group %d: offset %d matches the naive reading, so the "+
				"allocation group was not unpacked", group, offset)
		}
	}
}

// TestFileSystemBlockOffsetRejectsUnaddressableBlock checks that a block past
// the end of the volume is refused rather than turned into an offset.
func TestFileSystemBlockOffsetRejectsUnaddressableBlock(t *testing.T) {
	volume := newGeometryImage(t, 6, 3, 4)

	// Group 9 does not exist: the volume has four.
	if _, err := volume.FileSystemBlockOffset(9<<3 | 1); err == nil {
		t.Fatal("FileSystemBlockOffset accepted a block outside the volume")
	}
}

func TestFileSystemBlockOffsetOnClosedVolume(t *testing.T) {
	volume := newGeometryImage(t, 6, 3, 4)
	if err := volume.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if _, err := volume.FileSystemBlockOffset(5); err != ErrVolumeClosed {
		t.Fatalf("err = %v, want ErrVolumeClosed", err)
	}
}

// fixtureWithExtentFile builds an image holding one file with a hole, a written
// run and an unwritten run, which is every case a byte range can be in.
func fixtureWithExtentFile(t *testing.T) *fixtureImage {
	t.Helper()

	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "data", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})
	image.addExtentFile(fixtureFirstInode, 4*fixtureBlockSize, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: 40, blockCount: 1},
		// A gap at logical block 1 becomes a hole once the fork is filled.
		{logicalBlock: 2, physicalBlock: 60, blockCount: 1},
		{logicalBlock: 3, physicalBlock: 70, blockCount: 1, sparse: true},
	})
	return image
}

// TestDataRunsMatchesReportFragments is the acceptance criterion the request
// named: the same ranges as a forensic report, without the report's work.
func TestDataRunsMatchesReportFragments(t *testing.T) {
	volume := fixtureWithExtentFile(t).open(t)
	defer volume.Close()

	runs, err := volume.DataRuns(context.Background(), fixtureFirstInode)
	if err != nil {
		t.Fatalf("DataRuns failed: %v", err)
	}

	report, err := volume.InodeForensicReport(fixtureFirstInode)
	if err != nil {
		t.Fatalf("InodeForensicReport failed: %v", err)
	}

	if !reflect.DeepEqual(runs, report.Fragments) {
		t.Fatalf("DataRuns and report fragments differ:\n runs   = %+v\n report = %+v",
			runs, report.Fragments)
	}
	if len(runs) == 0 {
		t.Fatal("the fixture produced no ranges, so the comparison proved nothing")
	}
}

// TestDataRunsSkipsVerificationWork proves DataRuns is the cheap path: the same
// inode makes a forensic report emit checksum anomalies, and DataRuns returns
// the ranges without raising any error at all.
func TestDataRunsSkipsVerificationWork(t *testing.T) {
	volume := fixtureWithExtentFile(t).open(t)
	defer volume.Close()

	// The fixture never computes di_crc, so every v3 inode in it fails the
	// checksum a report verifies.
	report, err := volume.InodeForensicReport(fixtureFirstInode)
	if err != nil {
		t.Fatalf("InodeForensicReport failed: %v", err)
	}
	sawCRCAnomaly := false
	for _, anomaly := range report.Anomalies {
		if anomaly.Code == "VERIFY_INODE_CRC_MISMATCH" {
			sawCRCAnomaly = true
		}
	}
	if !sawCRCAnomaly {
		t.Fatal("the fixture inode was expected to fail CRC verification, so this " +
			"test cannot tell whether DataRuns skipped it")
	}

	if _, err := volume.DataRuns(context.Background(), fixtureFirstInode); err != nil {
		t.Fatalf("DataRuns failed on an inode a report only flags: %v", err)
	}
}

// TestDataRunsClassifiesRanges checks that a hole, a written run and an
// unwritten run are each reported the way a caller has to tell them apart.
func TestDataRunsClassifiesRanges(t *testing.T) {
	volume := fixtureWithExtentFile(t).open(t)
	defer volume.Close()

	runs, err := volume.DataRuns(context.Background(), fixtureFirstInode)
	if err != nil {
		t.Fatalf("DataRuns failed: %v", err)
	}
	if len(runs) != 4 {
		t.Fatalf("got %d ranges, want 4 (written, hole, written, unwritten): %+v", len(runs), runs)
	}

	// Written run at physical block 40. The image has one allocation group, so
	// the offset is the plain product; the multi-group case is covered above.
	if runs[0].IsSparse || runs[0].StartOffset != 40*fixtureBlockSize {
		t.Errorf("range 0 = %+v, want a written run starting at block 40", runs[0])
	}
	if runs[0].EndOffset != runs[0].StartOffset+runs[0].LengthBytes {
		t.Errorf("range 0 end %d does not follow from start %d and length %d",
			runs[0].EndOffset, runs[0].StartOffset, runs[0].LengthBytes)
	}

	// The synthesized hole: sparse, not unwritten, and deliberately offsetless.
	hole := runs[1]
	if !hole.IsSparse || hole.IsUnwritten {
		t.Errorf("range 1 = %+v, want a hole (sparse, not unwritten)", hole)
	}
	if hole.StartOffset != 0 || hole.EndOffset != 0 {
		t.Errorf("hole %+v carries an offset; a hole has no location", hole)
	}

	// The unwritten run: reads as zeros, but names real blocks, so it keeps its
	// location. That is the distinction that makes it worth examining.
	unwritten := runs[3]
	if !unwritten.IsUnwritten || !unwritten.IsSparse {
		t.Errorf("range 3 = %+v, want an unwritten run", unwritten)
	}
	if unwritten.StartOffset != 70*fixtureBlockSize {
		t.Errorf("unwritten range starts at %d, want %d",
			unwritten.StartOffset, 70*fixtureBlockSize)
	}
}

func TestDataRunsHonoursContextAndClose(t *testing.T) {
	volume := fixtureWithExtentFile(t).open(t)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := volume.DataRuns(cancelled, fixtureFirstInode); err != context.Canceled {
		t.Fatalf("err = %v, want context.Canceled", err)
	}

	if err := volume.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	if _, err := volume.DataRuns(context.Background(), fixtureFirstInode); err != ErrVolumeClosed {
		t.Fatalf("err = %v, want ErrVolumeClosed", err)
	}
}

func TestDataRunsByPath(t *testing.T) {
	volume := fixtureWithExtentFile(t).open(t)
	defer volume.Close()

	byNumber, err := volume.DataRuns(context.Background(), fixtureFirstInode)
	if err != nil {
		t.Fatalf("DataRuns failed: %v", err)
	}
	byPath, err := volume.DataRunsByPath(context.Background(), "/data")
	if err != nil {
		t.Fatalf("DataRunsByPath failed: %v", err)
	}
	if !reflect.DeepEqual(byNumber, byPath) {
		t.Fatalf("path and inode forms disagree:\n %+v\n %+v", byNumber, byPath)
	}
}

// TestAttributeRunsEmptyWithoutAttributeFork checks the common case: a file with
// no extended attributes maps no attribute blocks.
func TestAttributeRunsEmptyWithoutAttributeFork(t *testing.T) {
	volume := fixtureWithExtentFile(t).open(t)
	defer volume.Close()

	runs, err := volume.AttributeRuns(context.Background(), fixtureFirstInode)
	if err != nil {
		t.Fatalf("AttributeRuns failed: %v", err)
	}
	if len(runs) != 0 {
		t.Fatalf("got %d attribute ranges for an inode with no attribute fork: %+v", len(runs), runs)
	}
}

// TestExtentByteRangesReportsUnresolvableExtent checks that an extent naming a
// block this volume cannot address is flagged rather than silently reported as
// starting at offset zero.
func TestExtentByteRangesReportsUnresolvableExtent(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "bad", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
	})
	// fixtureAGBlocks blocks exist; this names one far past the end.
	image.addExtentFile(fixtureFirstInode, fixtureBlockSize, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: fixtureAGBlocks * 16, blockCount: 1},
	})

	volume := image.open(t)
	defer volume.Close()

	report, err := volume.InodeForensicReport(fixtureFirstInode)
	if err != nil {
		t.Fatalf("InodeForensicReport failed: %v", err)
	}

	found := false
	for _, anomaly := range report.Anomalies {
		if anomaly.Code == "EXTENT_OFFSET_UNRESOLVED" {
			found = true
			if anomaly.Inode != fixtureFirstInode {
				t.Errorf("anomaly names inode %d, want %d", anomaly.Inode, fixtureFirstInode)
			}
		}
	}
	if !found {
		t.Fatalf("no EXTENT_OFFSET_UNRESOLVED anomaly for an unaddressable extent: %+v",
			report.Anomalies)
	}

	// The range is still reported, because the mapping itself is evidence even
	// when it does not resolve.
	if len(report.Fragments) != 1 {
		t.Fatalf("got %d fragments, want 1", len(report.Fragments))
	}
	if report.Fragments[0].StartOffset != 0 || report.Fragments[0].EndOffset != 0 {
		t.Errorf("an unresolved fragment must carry no offset, got %+v", report.Fragments[0])
	}
}
