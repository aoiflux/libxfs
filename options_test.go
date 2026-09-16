package libxfs

// Base-offset acceptance.
//
// The claim under test is that a volume reached through a whole-image reader
// with a base offset reports the same filesystem as one reached through a
// reader scoped to the volume, with every reported offset shifted by exactly
// the base and nothing else changed.
//
// It is checked against committed corpus images rather than a synthetic disk,
// because the bug this guards against is a missed reporting site rather than a
// wrong formula, and a missed site only shows up where that kind of offset
// actually occurs. The cases are chosen so that between them they reach every
// site:
//
//   - files is the one whose file extents survived xfs_metadump, so it carries
//     the great majority of the fork ranges - see fragmentedFileFixture.
//   - manyag is where a base-offset bug and an allocation-group resolution bug
//     would otherwise produce the same symptom, which a single-group image
//     cannot distinguish.
//   - dirtylog and orphan carry log records and log items.
//   - holes and sparse contribute directory forks and little else, their file
//     data having been discarded by the metadump restore.
//
// One site - the extent-free log item - is reached by no fixture at all, and
// has a test of its own below.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// baseOffsetCases are the fixtures the acceptance runs over.
var baseOffsetCases = []string{"holes", "manyag", "sparse", "files", "dirtylog", "orphan"}

// testBaseOffset is deliberately not a multiple of the filesystem block size.
// A base that happened to be block-aligned would let an implementation that
// mixed the base into a block number rather than into a byte offset pass.
const testBaseOffset int64 = 1024*1024 + 512

// openFixturePair opens one fixture image twice: once from a reader scoped to
// the volume with no base offset, and once from a reader over a larger image
// with the volume at testBaseOffset. It returns both volumes and both images.
func openFixturePair(t *testing.T, caseName string) (scoped, based *Volume, volumeImage, wholeImage []byte) {
	t.Helper()

	path := filepath.Join(fixtureCorpusDir, caseName, "image.img.gz")
	if _, err := os.Stat(path); err != nil {
		t.Skipf("fixture %s has no committed image", caseName)
	}
	volumeImage = decompressFixtureImage(t, path)

	// The prefix is filled with a recognisable pattern rather than zeros, so
	// that a read landing in it fails loudly instead of returning plausible
	// empty structures.
	wholeImage = make([]byte, testBaseOffset+int64(len(volumeImage))+4096)
	for i := range wholeImage {
		wholeImage[i] = 0xa5
	}
	copy(wholeImage[testBaseOffset:], volumeImage)

	scoped, err := OpenWithOptions(bytes.NewReader(volumeImage), Options{})
	if err != nil {
		t.Fatalf("opening %s scoped to the volume: %v", caseName, err)
	}
	t.Cleanup(func() { _ = scoped.Close() })

	based, err = OpenWithOptions(bytes.NewReader(wholeImage), Options{BaseOffset: testBaseOffset})
	if err != nil {
		t.Fatalf("opening %s at base offset %d: %v", caseName, testBaseOffset, err)
	}
	t.Cleanup(func() { _ = based.Close() })

	return scoped, based, volumeImage, wholeImage
}

// TestBaseOffsetShiftsEveryReportedOffset is the S7 acceptance criterion.
func TestBaseOffsetShiftsEveryReportedOffset(t *testing.T) {
	for _, caseName := range baseOffsetCases {
		caseName := caseName
		t.Run(caseName, func(t *testing.T) {
			scoped, based, volumeImage, wholeImage := openFixturePair(t, caseName)
			ctx := context.Background()

			if got := based.BaseOffset(); got != testBaseOffset {
				t.Fatalf("BaseOffset() = %d, want %d", got, testBaseOffset)
			}
			if got := scoped.BaseOffset(); got != 0 {
				t.Fatalf("BaseOffset() on a default-opened volume = %d, want 0", got)
			}

			// The two volumes must agree about the filesystem itself. If they
			// did not, every offset comparison below would be comparing two
			// different things.
			if scoped.Superblock().UUIDString() != based.Superblock().UUIDString() {
				t.Fatal("the two volumes are not the same filesystem")
			}

			checkedRanges := 0
			for _, inodeNumber := range enumerateFixtureInodes(t, scoped) {
				checkedRanges += compareForkRuns(t, ctx, scoped, based, inodeNumber,
					volumeImage, wholeImage)
			}
			if checkedRanges == 0 {
				t.Fatal("no byte ranges were compared; the fixture exercises nothing")
			}
			t.Logf("compared %d byte ranges", checkedRanges)

			compareBlockOffsets(t, scoped, based)
			compareLogOffsets(t, ctx, scoped, based)
		})
	}
}

// enumerateFixtureInodes lists the inodes to compare, capped so that a large
// fixture does not make this test the slowest in the package.
func enumerateFixtureInodes(t *testing.T, v *Volume) []uint64 {
	t.Helper()

	const maxInodes = 64
	enumeration, err := v.EnumerateAllocatedInodes(context.Background(),
		InodeEnumerationOptions{BestEffort: true, MaxInodes: maxInodes})
	if err != nil {
		t.Fatalf("enumerating inodes: %v", err)
	}
	return enumeration.Inodes
}

// compareForkRuns asserts that both forks of one inode report the same ranges
// shifted by the base, and that each located range reads back identically from
// the two images. It returns how many ranges it compared.
func compareForkRuns(t *testing.T, ctx context.Context, scoped, based *Volume,
	inodeNumber uint64, volumeImage, wholeImage []byte) int {

	t.Helper()

	compared := 0
	forks := []struct {
		name string
		runs func(*Volume) ([]ByteRange, error)
	}{
		{"data", func(v *Volume) ([]ByteRange, error) { return v.DataRuns(ctx, inodeNumber) }},
		{"attribute", func(v *Volume) ([]ByteRange, error) { return v.AttributeRuns(ctx, inodeNumber) }},
	}

	for _, fork := range forks {
		scopedRuns, scopedErr := fork.runs(scoped)
		basedRuns, basedErr := fork.runs(based)
		if (scopedErr == nil) != (basedErr == nil) {
			t.Fatalf("inode %d %s fork: errors disagree: %v vs %v",
				inodeNumber, fork.name, scopedErr, basedErr)
		}
		if scopedErr != nil {
			continue
		}
		if len(scopedRuns) != len(basedRuns) {
			t.Fatalf("inode %d %s fork: %d runs scoped, %d runs based",
				inodeNumber, fork.name, len(scopedRuns), len(basedRuns))
		}

		for i := range scopedRuns {
			want, got := scopedRuns[i], basedRuns[i]
			compared++

			// Everything that is not a position on the medium must be
			// identical. A base offset that leaked into a length or a block
			// number would be caught here rather than in the offset check.
			if want.LengthBytes != got.LengthBytes ||
				want.FileOffset != got.FileOffset ||
				want.LogicalBlockNumber != got.LogicalBlockNumber ||
				want.PhysicalBlockNumber != got.PhysicalBlockNumber ||
				want.NumberOfBlocks != got.NumberOfBlocks ||
				want.IsSparse != got.IsSparse ||
				want.IsUnwritten != got.IsUnwritten {
				t.Fatalf("inode %d %s fork run %d: non-positional fields differ:\n%+v\n%+v",
					inodeNumber, fork.name, i, want, got)
			}

			if want.StartOffset == 0 && want.EndOffset == 0 {
				// A hole, or a range whose block number did not resolve. It
				// has no location, and must not acquire one at the base.
				if got.StartOffset != 0 || got.EndOffset != 0 {
					t.Fatalf("inode %d %s fork run %d: an unlocated range gained "+
						"a location at the base: %+v", inodeNumber, fork.name, i, got)
				}
				continue
			}

			assertShifted(t, want.StartOffset, got.StartOffset,
				"inode %d %s fork run %d StartOffset", inodeNumber, fork.name, i)
			assertShifted(t, want.EndOffset, got.EndOffset,
				"inode %d %s fork run %d EndOffset", inodeNumber, fork.name, i)

			// The bytes at the reported offsets must be the same bytes. This
			// is what proves the offsets name the data rather than merely
			// differing by the right amount.
			scopedBytes := sliceImage(t, volumeImage, want.StartOffset, want.LengthBytes)
			basedBytes := sliceImage(t, wholeImage, got.StartOffset, got.LengthBytes)
			if !bytes.Equal(scopedBytes, basedBytes) {
				t.Fatalf("inode %d %s fork run %d: the two reported offsets name "+
					"different bytes", inodeNumber, fork.name, i)
			}
		}
	}
	return compared
}

// compareBlockOffsets checks the exported single-block conversion.
func compareBlockOffsets(t *testing.T, scoped, based *Volume) {
	t.Helper()

	superblock := scoped.Superblock()
	blocks := []uint64{
		0, // the superblock itself, whose volume-relative offset is zero
		1,
		superblock.RootDirectoryInodeNumber >> superblock.RelativeInodeNumberBits,
	}

	checked := 0
	for _, block := range blocks {
		want, wantErr := scoped.FileSystemBlockOffset(block)
		got, gotErr := based.FileSystemBlockOffset(block)
		if (wantErr == nil) != (gotErr == nil) {
			t.Fatalf("block %d: errors disagree: %v vs %v", block, wantErr, gotErr)
		}
		if wantErr != nil {
			continue
		}
		checked++
		// Block zero is the case a "zero means absent" shortcut would get
		// wrong: its volume-relative offset is genuinely zero, and its
		// image-absolute offset is genuinely the base.
		if got-want != testBaseOffset {
			t.Fatalf("FileSystemBlockOffset(%d): %d vs %d, difference %d, want %d",
				block, want, got, got-want, testBaseOffset)
		}
	}
	if checked == 0 {
		t.Fatal("no block offsets were compared")
	}
}

// compareLogOffsets checks the log scan, its records and their items.
func compareLogOffsets(t *testing.T, ctx context.Context, scoped, based *Volume) {
	t.Helper()

	scopedScan, scopedErr := scoped.LogRecordsWithOptions(ctx, LogOptions{})
	basedScan, basedErr := based.LogRecordsWithOptions(ctx, LogOptions{})
	if (scopedErr == nil) != (basedErr == nil) {
		t.Fatalf("log scan errors disagree: %v vs %v", scopedErr, basedErr)
	}
	if scopedErr != nil {
		t.Logf("log not readable on this fixture: %v", scopedErr)
		return
	}
	t.Logf("log scan holds %d records", len(scopedScan.Records))

	assertShifted(t, scopedScan.StartOffset, basedScan.StartOffset, "LogScan.StartOffset")
	assertShifted(t, scopedScan.EndOffset, basedScan.EndOffset, "LogScan.EndOffset")

	if len(scopedScan.Records) != len(basedScan.Records) {
		t.Fatalf("log holds %d records scoped and %d based",
			len(scopedScan.Records), len(basedScan.Records))
	}

	for i := range scopedScan.Records {
		want, got := scopedScan.Records[i], basedScan.Records[i]
		assertShifted(t, want.StartOffset, got.StartOffset, "record %d StartOffset", i)
		assertShifted(t, want.EndOffset, got.EndOffset, "record %d EndOffset", i)

		if len(want.Operations) != len(got.Operations) {
			t.Fatalf("record %d holds %d operations scoped and %d based",
				i, len(want.Operations), len(got.Operations))
		}
	}

	compareTransactionItems(t, ctx, scoped, based)
}

// compareTransactionItems checks the offsets on log items, which are the ones a
// changed-block consumer reads.
func compareTransactionItems(t *testing.T, ctx context.Context, scoped, based *Volume) {
	t.Helper()

	scopedTransactions, err := scoped.LogTransactions(ctx)
	if err != nil {
		t.Logf("log transactions not readable: %v", err)
		return
	}
	basedTransactions, err := based.LogTransactions(ctx)
	if err != nil {
		t.Fatalf("log transactions readable scoped but not based: %v", err)
	}
	if len(scopedTransactions) != len(basedTransactions) {
		t.Fatalf("%d transactions scoped, %d based",
			len(scopedTransactions), len(basedTransactions))
	}

	for i := range scopedTransactions {
		wantItems := scopedTransactions[i].Items
		gotItems := basedTransactions[i].Items
		if len(wantItems) != len(gotItems) {
			t.Fatalf("transaction %d holds %d items scoped and %d based",
				i, len(wantItems), len(gotItems))
		}
		for j := range wantItems {
			want, got := wantItems[j], gotItems[j]
			if want.Buffer != nil && want.Buffer.EndOffset > 0 {
				assertShifted(t, want.Buffer.StartOffset, got.Buffer.StartOffset,
					"transaction %d item %d buffer StartOffset", i, j)
				assertShifted(t, want.Buffer.EndOffset, got.Buffer.EndOffset,
					"transaction %d item %d buffer EndOffset", i, j)
			}
			if want.Inode != nil && want.Inode.EndOffset > 0 {
				assertShifted(t, want.Inode.StartOffset, got.Inode.StartOffset,
					"transaction %d item %d inode StartOffset", i, j)
				assertShifted(t, want.Inode.EndOffset, got.Inode.EndOffset,
					"transaction %d item %d inode EndOffset", i, j)
				assertShifted(t, want.Inode.InodeLocation, got.Inode.InodeLocation,
					"transaction %d item %d InodeLocation", i, j)
			}
			if want.ExtentFree != nil {
				for k := range want.ExtentFree.Extents {
					wantExtent := want.ExtentFree.Extents[k]
					gotExtent := got.ExtentFree.Extents[k]
					if wantExtent.StartOffset == 0 {
						continue
					}
					assertShifted(t, wantExtent.StartOffset, gotExtent.StartOffset,
						"transaction %d item %d extent %d StartOffset", i, j, k)
				}
			}
		}
	}

	// ChangedByteRanges is the call a changed-block consumer actually makes, so
	// it is checked as a whole rather than trusted to follow from the items.
	scopedRanges, err := scoped.ChangedByteRanges(ctx)
	if err != nil {
		return
	}
	basedRanges, err := based.ChangedByteRanges(ctx)
	if err != nil {
		t.Fatalf("ChangedByteRanges readable scoped but not based: %v", err)
	}
	if len(scopedRanges) != len(basedRanges) {
		t.Fatalf("%d changed ranges scoped, %d based", len(scopedRanges), len(basedRanges))
	}
	for i := range scopedRanges {
		assertShifted(t, scopedRanges[i].StartOffset, basedRanges[i].StartOffset,
			"changed range %d StartOffset", i)
		assertShifted(t, scopedRanges[i].EndOffset, basedRanges[i].EndOffset,
			"changed range %d EndOffset", i)
	}
}

// TestBaseOffsetLeavesReportFragmentsConsistent checks the reporting path, which
// reaches byte ranges by a different route than the fork walkers do.
func TestBaseOffsetLeavesReportFragmentsConsistent(t *testing.T) {
	scoped, based, _, _ := openFixturePair(t, "holes")
	ctx := context.Background()

	for _, inodeNumber := range enumerateFixtureInodes(t, scoped) {
		scopedReport, scopedErr := scoped.InodeForensicReport(inodeNumber)
		basedReport, basedErr := based.InodeForensicReport(inodeNumber)
		if scopedErr != nil || basedErr != nil {
			continue
		}
		if len(scopedReport.Fragments) != len(basedReport.Fragments) {
			t.Fatalf("inode %d: %d fragments scoped, %d based",
				inodeNumber, len(scopedReport.Fragments), len(basedReport.Fragments))
		}

		// The fragments must equal the runs, on both volumes. This is the
		// invariant the InodeFragment = ByteRange alias exists to protect, and
		// a base offset applied on one path but not the other would break it.
		scopedRuns, err := scoped.DataRuns(ctx, inodeNumber)
		if err != nil {
			t.Fatalf("inode %d: DataRuns: %v", inodeNumber, err)
		}
		if len(scopedRuns) != len(scopedReport.Fragments) {
			t.Fatalf("inode %d: DataRuns and report fragments disagree in length", inodeNumber)
		}
		for i := range scopedRuns {
			if scopedRuns[i] != scopedReport.Fragments[i] {
				t.Fatalf("inode %d fragment %d: DataRuns and the report disagree:\n%+v\n%+v",
					inodeNumber, i, scopedRuns[i], scopedReport.Fragments[i])
			}
		}

		for i := range scopedReport.Fragments {
			want, got := scopedReport.Fragments[i], basedReport.Fragments[i]
			if want.StartOffset == 0 {
				if got.StartOffset != 0 {
					t.Fatalf("inode %d fragment %d gained a location at the base",
						inodeNumber, i)
				}
				continue
			}
			assertShifted(t, want.StartOffset, got.StartOffset,
				"inode %d fragment %d StartOffset", inodeNumber, i)
		}
	}
}

// TestOpenRejectsNegativeBaseOffset checks the contract's rejection clause.
func TestOpenRejectsNegativeBaseOffset(t *testing.T) {
	image := buildMinimalReportDisk()

	_, err := OpenWithOptions(&mockReaderAt{data: image}, Options{BaseOffset: -1})
	if err == nil {
		t.Fatal("a negative base offset was accepted")
	}
	if !errors.Is(err, ErrInvalidOption) {
		t.Fatalf("error does not wrap ErrInvalidOption: %v", err)
	}

	if _, err := OpenVolumeFromPathWithOptions("nonexistent.img", Options{BaseOffset: -1}); err == nil {
		t.Fatal("a negative base offset was accepted through the path opener")
	}
}

// TestOpenRejectsNilReader keeps the nil check reachable through both openers.
func TestOpenRejectsNilReader(t *testing.T) {
	if _, err := Open(nil); !errors.Is(err, ErrNilReader) {
		t.Fatalf("Open(nil) = %v, want ErrNilReader", err)
	}
	if _, err := OpenWithOptions(nil, Options{}); !errors.Is(err, ErrNilReader) {
		t.Fatalf("OpenWithOptions(nil) = %v, want ErrNilReader", err)
	}
}

// TestZeroOptionsMatchesOpen checks that the additive claim holds: a volume
// opened with the zero Options behaves exactly as one opened with Open.
func TestZeroOptionsMatchesOpen(t *testing.T) {
	image := buildMinimalReportDisk()

	plain, err := Open(&mockReaderAt{data: image})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer plain.Close()

	explicit, err := OpenWithOptions(&mockReaderAt{data: image}, Options{})
	if err != nil {
		t.Fatalf("OpenWithOptions: %v", err)
	}
	defer explicit.Close()

	if plain.BaseOffset() != 0 || explicit.BaseOffset() != 0 {
		t.Fatal("the zero Options did not reproduce the default base offset")
	}
	if plain.Superblock() != explicit.Superblock() {
		t.Fatal("the two volumes parsed different superblocks")
	}
}

// TestBaseOffsetReadsFileContentIdentically checks the content path rather than
// the reporting path: the same file must read back byte for byte through both
// volumes, which is what proves the base offset reached the reads as well.
func TestBaseOffsetReadsFileContentIdentically(t *testing.T) {
	scoped, based, _, _ := openFixturePair(t, "files")
	ctx := context.Background()

	rootInode, err := scoped.ResolveInodeByPath("/")
	if err != nil {
		t.Fatalf("resolving root: %v", err)
	}

	checked := 0
	err = scoped.Walk(ctx, rootInode, func(path string, parentInode uint64, entry DirectoryEntry) error {
		if checked >= 16 {
			return nil
		}
		inode, err := scoped.OpenInode(entry.InodeNumber)
		if err != nil || inode.IsDirectory() || inode.Size == 0 {
			return nil
		}

		scopedData, scopedErr := scoped.ReadFileData(entry.InodeNumber)
		basedData, basedErr := based.ReadFileData(entry.InodeNumber)
		if (scopedErr == nil) != (basedErr == nil) {
			t.Fatalf("%s: read errors disagree: %v vs %v", path, scopedErr, basedErr)
		}
		if scopedErr != nil {
			return nil
		}
		if !bytes.Equal(scopedData, basedData) {
			t.Fatalf("%s: content differs between the two volumes", path)
		}
		checked++
		return nil
	})
	if err != nil {
		t.Fatalf("walking: %v", err)
	}
	if checked == 0 {
		t.Skip("the fixture holds no readable regular files")
	}
	t.Logf("compared the contents of %d files", checked)
}

// TestBaseOffsetShiftsExtentFreeItems covers the one reporting site no
// committed fixture reaches.
//
// An extent-free item names blocks a transaction intended to free, and no
// corpus image happens to hold one: mkfs and the workloads that built the
// corpus never left an EFI in the log. The site is reached directly instead,
// against the synthetic multi-group geometry, which also makes this the only
// base-offset check where the allocation-group unpacking and the base offset
// are both non-trivial at once.
func TestBaseOffsetShiftsExtentFreeItems(t *testing.T) {
	const agBlocks = 6
	const agBlockLog = 3
	const blockSize = 4096
	const relativeBlock = 5
	const group = 2
	const blockCount = 3

	scoped := newGeometryImageWithOptions(t, agBlocks, agBlockLog, 4, Options{})
	based := newGeometryImageWithOptions(t, agBlocks, agBlockLog, 4,
		Options{BaseOffset: testBaseOffset})

	region := buildExtentFreeRegion(group<<agBlockLog|relativeBlock, blockCount)

	var scopedItem, basedItem LogItem
	scopedFree := scoped.parseLogExtentFreeItem(region, binary.BigEndian, true, &scopedItem)
	basedFree := based.parseLogExtentFreeItem(region, binary.BigEndian, true, &basedItem)
	if scopedFree == nil || basedFree == nil {
		t.Fatal("the crafted extent-free region did not parse")
	}
	if len(scopedFree.Extents) != 1 || len(basedFree.Extents) != 1 {
		t.Fatalf("parsed %d and %d extents, want 1 each",
			len(scopedFree.Extents), len(basedFree.Extents))
	}

	want, got := scopedFree.Extents[0], basedFree.Extents[0]
	if want.StartOffset == 0 {
		t.Fatal("the extent did not resolve to a location, so there is nothing to shift")
	}

	// The unshifted offset must be the group-unpacked one, not the naive
	// product, or this test would pass on an implementation that got the
	// allocation group wrong and the base offset right.
	expected := uint64((group*agBlocks + relativeBlock) * blockSize)
	if want.StartOffset != expected {
		t.Fatalf("StartOffset = %d, want %d", want.StartOffset, expected)
	}
	assertShifted(t, want.StartOffset, got.StartOffset, "extent-free StartOffset")
	assertShifted(t, want.EndOffset, got.EndOffset, "extent-free EndOffset")

	if want.LengthBytes != got.LengthBytes || want.LengthBytes != blockCount*blockSize {
		t.Fatalf("LengthBytes = %d and %d, want %d",
			want.LengthBytes, got.LengthBytes, blockCount*blockSize)
	}
	// An extent-free item names freed blocks, not a piece of a file, so it has
	// no file-relative position to report.
	if want.FileOffset != 0 || got.FileOffset != 0 {
		t.Fatalf("an extent-free range reported a file offset: %d and %d",
			want.FileOffset, got.FileOffset)
	}
}

// buildExtentFreeRegion crafts an xfs_extent_free_log_format naming one extent.
func buildExtentFreeRegion(startBlock uint64, blockCount uint32) []byte {
	region := make([]byte, xlogExtentFreeOffsetExtents+xlogExtentFreeExtentSize)
	binary.BigEndian.PutUint16(region[xlogExtentFreeOffsetType:], 0x1236)
	binary.BigEndian.PutUint16(region[xlogExtentFreeOffsetSize:], 1)
	binary.BigEndian.PutUint32(region[xlogExtentFreeOffsetCount:], 1)
	binary.BigEndian.PutUint64(region[xlogExtentFreeOffsetID:], 0x0102030405060708)

	at := xlogExtentFreeOffsetExtents
	binary.BigEndian.PutUint64(region[at+xlogExtentOffsetStartBlock:], startBlock)
	binary.BigEndian.PutUint32(region[at+xlogExtentOffsetBlockCount:], blockCount)
	return region
}

// assertShifted fails unless got is want plus exactly the base offset.
func assertShifted(t *testing.T, want, got uint64, format string, args ...any) {
	t.Helper()

	if got < want {
		t.Fatalf(format+": %d moved backwards to %d", append(args, want, got)...)
	}
	if difference := got - want; difference != uint64(testBaseOffset) {
		t.Fatalf(format+": %d became %d, a difference of %d, want %d",
			append(args, want, got, difference, testBaseOffset)...)
	}
}

// sliceImage returns length bytes at offset, or fails if the image is short.
func sliceImage(t *testing.T, image []byte, offset, length uint64) []byte {
	t.Helper()

	if length == 0 {
		return nil
	}
	end := offset + length
	if end > uint64(len(image)) {
		t.Fatalf("a reported range [%d,%d) runs past the end of a %d byte image",
			offset, end, len(image))
	}
	return image[offset:end]
}

// verify that the fixture readers satisfy the interface the openers take.
var _ io.ReaderAt = (*bytes.Reader)(nil)
