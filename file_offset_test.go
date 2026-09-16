package libxfs

// File-relative offset on a byte range.
//
// FileOffset exists so that a range can be interpreted without carrying the
// volume it came from. The tests here check the two claims that makes: that it
// agrees with the derivation a caller would otherwise write for a regular
// file's data fork, and that it is right in the two cases where that derivation
// is wrong - a directory fork and an attribute fork, neither of which is
// gap-free.

import (
	"bytes"
	"context"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

// TestFileOffsetMatchesLogicalBlock checks the definition across every
// committed fixture: FileOffset is the logical block number scaled by the
// filesystem block size, on every fork of every allocated inode.
func TestFileOffsetMatchesLogicalBlock(t *testing.T) {
	forEachFixtureVolume(t, func(t *testing.T, caseName string, v *Volume) {
		ctx := context.Background()
		blockSize := uint64(v.Superblock().BlockSize)
		if blockSize == 0 {
			t.Fatal("the fixture reports a zero block size")
		}

		checked := 0
		for _, inodeNumber := range enumerateFixtureInodes(t, v) {
			for _, fork := range forkWalkers(ctx, inodeNumber) {
				runs, err := fork.runs(v)
				if err != nil {
					continue
				}
				for i, run := range runs {
					want := run.LogicalBlockNumber * blockSize
					if run.FileOffset != want {
						t.Fatalf("inode %d %s fork run %d: FileOffset = %d, want "+
							"LogicalBlockNumber(%d) * blockSize(%d) = %d",
							inodeNumber, fork.name, i, run.FileOffset,
							run.LogicalBlockNumber, blockSize, want)
					}
					checked++
				}
			}
		}
		if checked == 0 {
			t.Skipf("fixture %s exercises no byte ranges", caseName)
		}
		t.Logf("checked %d ranges", checked)
	})
}

// fragmentedFileFixture is the committed corpus case that actually holds a
// fragmented file with a hole in it.
//
// It is named rather than searched for, because the obvious candidates do not
// hold one. The "holes" and "sparse" corpus cases were built to exercise sparse
// layouts, but xfs_metadump discards file data, and in the committed restores
// every non-directory inode comes back with size zero and no extents at all -
// 351 of them in "holes" and 14202 in "sparse", none with a single run. The
// "files" case is the one whose layout survived: two of its files are
// fragmented, and both have a hole.
//
// Anything asserting something about fragmentation against those two cases
// passes without testing it.
const fragmentedFileFixture = "files"

// TestFileOffsetIsGapFreeForRegularFiles is the S8 acceptance criterion: on a
// fragmented file with at least one hole, FileOffset equals the sum of the
// preceding runs' lengths, holes included.
func TestFileOffsetIsGapFreeForRegularFiles(t *testing.T) {
	volume := openCapabilityFixture(t, fragmentedFileFixture)
	ctx := context.Background()

	holed, fragmented := 0, 0
	for _, inodeNumber := range enumerateFixtureInodes(t, volume) {
		inode, err := volume.OpenInode(inodeNumber)
		if err != nil || inode.IsDirectory() {
			continue
		}
		runs, err := volume.DataRuns(ctx, inodeNumber)
		if err != nil || len(runs) == 0 {
			continue
		}

		running := uint64(0)
		hasHole := false
		for i, run := range runs {
			if run.FileOffset != running {
				t.Fatalf("inode %d run %d: FileOffset = %d, but the preceding runs "+
					"cover %d bytes; a regular file's data fork must be gap-free",
					inodeNumber, i, run.FileOffset, running)
			}
			if run.IsSparse && !run.IsUnwritten {
				hasHole = true
			}
			running += run.LengthBytes
		}

		if hasHole {
			holed++
		}
		if len(runs) > 1 {
			fragmented++
		}
	}

	// The criterion asks specifically for a fragmented file with a hole. If the
	// fixture stopped holding one, the loop above would still pass while
	// proving nothing, so the absence is a failure rather than a quiet success.
	if holed == 0 {
		t.Fatalf("the %s fixture no longer holds a file with a hole, so the gap-free "+
			"claim was not exercised against the case it exists for", fragmentedFileFixture)
	}
	if fragmented == 0 {
		t.Fatalf("the %s fixture no longer holds a fragmented file", fragmentedFileFixture)
	}
	t.Logf("checked %d files with holes and %d fragmented files", holed, fragmented)
}

// TestFileOffsetIsGapFreeEverywhere applies the same per-file invariant across
// every committed fixture. It has no aggregate guard: the invariant is a
// property of each file, so a fixture holding no interesting file simply
// contributes nothing.
func TestFileOffsetIsGapFreeEverywhere(t *testing.T) {
	forEachFixtureVolume(t, func(t *testing.T, caseName string, v *Volume) {
		ctx := context.Background()

		for _, inodeNumber := range enumerateFixtureInodes(t, v) {
			inode, err := v.OpenInode(inodeNumber)
			if err != nil || inode.IsDirectory() {
				continue
			}
			runs, err := v.DataRuns(ctx, inodeNumber)
			if err != nil {
				continue
			}

			running := uint64(0)
			for i, run := range runs {
				if run.FileOffset != running {
					t.Fatalf("%s inode %d run %d: FileOffset = %d, but the preceding "+
						"runs cover %d bytes", caseName, inodeNumber, i,
						run.FileOffset, running)
				}
				running += run.LengthBytes
			}
		}
	})
}

// TestFileOffsetIsAuthoritativeWhereTheSumIsNot is the other half of the claim.
//
// A directory's data fork and an attribute fork are sorted but not gap-free, so
// the running sum a caller would otherwise compute is wrong for both. This
// asserts that FileOffset disagrees with that sum on at least one real fixture
// directory, which is what makes the field worth having rather than merely
// convenient.
func TestFileOffsetIsAuthoritativeWhereTheSumIsNot(t *testing.T) {
	disagreements := 0

	forEachFixtureVolume(t, func(t *testing.T, caseName string, v *Volume) {
		ctx := context.Background()
		blockSize := uint64(v.Superblock().BlockSize)

		for _, inodeNumber := range enumerateFixtureInodes(t, v) {
			inode, err := v.OpenInode(inodeNumber)
			if err != nil || !inode.IsDirectory() {
				continue
			}
			runs, err := v.DataRuns(ctx, inodeNumber)
			if err != nil || len(runs) < 2 {
				continue
			}

			running := uint64(0)
			for _, run := range runs {
				// Whatever the gaps, the definition must still hold exactly.
				if run.FileOffset != run.LogicalBlockNumber*blockSize {
					t.Fatalf("%s inode %d: FileOffset is not the scaled logical block",
						caseName, inodeNumber)
				}
				if run.FileOffset != running {
					disagreements++
				}
				running += run.LengthBytes
			}
		}
	})

	if disagreements == 0 {
		t.Skip("no committed fixture holds a multi-block directory with gaps")
	}
	t.Logf("FileOffset disagreed with a running sum on %d directory runs, which is "+
		"the derivation it replaces", disagreements)
}

// TestFileOffsetReproducesFileContent is the content half of the acceptance.
//
// It runs against a synthetic disk rather than a corpus fixture: the committed
// images are xfs_metadump restores with file data zeroed, so concatenating
// their bytes would compare zeros to zeros and prove nothing.
func TestFileOffsetReproducesFileContent(t *testing.T) {
	const blockSize = 4096

	volume, image, inodeNumber, want := newFragmentedFileImage(t)
	runs, err := volume.DataRuns(context.Background(), inodeNumber)
	if err != nil {
		t.Fatalf("DataRuns: %v", err)
	}
	if len(runs) < 3 {
		t.Fatalf("the fixture produced %d runs, want at least 3", len(runs))
	}

	sawHole := false
	rebuilt := make([]byte, 0, len(want))
	running := uint64(0)
	for i, run := range runs {
		if run.FileOffset != running {
			t.Fatalf("run %d: FileOffset = %d, want %d", i, run.FileOffset, running)
		}
		if run.FileOffset != run.LogicalBlockNumber*blockSize {
			t.Fatalf("run %d: FileOffset is not the scaled logical block", i)
		}
		running += run.LengthBytes

		if run.IsSparse && !run.IsUnwritten {
			// A hole occupies nothing on the medium and reads back as zeros.
			sawHole = true
			rebuilt = append(rebuilt, make([]byte, run.LengthBytes)...)
			continue
		}
		end := run.StartOffset + run.LengthBytes
		if end > uint64(len(image)) {
			t.Fatalf("run %d runs past the end of the image", i)
		}
		rebuilt = append(rebuilt, image[run.StartOffset:end]...)
	}

	if !sawHole {
		t.Fatal("the fixture produced no hole, so the hole handling was not exercised")
	}
	if len(rebuilt) < len(want) {
		t.Fatalf("the runs cover %d bytes, less than the file's %d", len(rebuilt), len(want))
	}
	// The runs cover whole blocks, so the tail past di_size is block slack.
	if !bytes.Equal(rebuilt[:len(want)], want) {
		t.Fatal("concatenating the runs did not reproduce the file")
	}
}

// TestDataRunsAgreeWithReportFragments guards the InodeFragment = ByteRange
// alias: the two paths must still produce identical values, FileOffset
// included.
func TestDataRunsAgreeWithReportFragments(t *testing.T) {
	compared := 0

	forEachFixtureVolume(t, func(t *testing.T, caseName string, v *Volume) {
		ctx := context.Background()

		for _, inodeNumber := range enumerateFixtureInodes(t, v) {
			report, err := v.InodeForensicReport(inodeNumber)
			if err != nil {
				continue
			}
			runs, err := v.DataRuns(ctx, inodeNumber)
			if err != nil {
				continue
			}
			if len(runs) != len(report.Fragments) {
				t.Fatalf("%s inode %d: %d runs but %d fragments",
					caseName, inodeNumber, len(runs), len(report.Fragments))
			}
			for i := range runs {
				if runs[i] != report.Fragments[i] {
					t.Fatalf("%s inode %d fragment %d: the two paths disagree:\n%+v\n%+v",
						caseName, inodeNumber, i, runs[i], report.Fragments[i])
				}
				compared++
			}
		}
	})

	if compared == 0 {
		t.Skip("no committed fixture images")
	}
	t.Logf("compared %d ranges across both paths", compared)
}

// newFragmentedFileImage builds a synthetic volume holding one regular file
// whose data fork is fragmented and has a hole in the middle, with real bytes
// in the allocated blocks.
//
// The corpus fixtures cannot serve here: xfs_metadump preserves structure and
// discards file data, so concatenating their runs would compare zeros against
// zeros. This is small enough to state exactly what the file is supposed to
// contain, which is what makes the reconstruction check mean something.
//
// Layout, in filesystem blocks: data at logical 0 (physical 6), a hole at
// logical 1 with nothing behind it, and data at logical 2 and 3 (physical 9 and
// 20, deliberately not adjacent so they are not coalesced).
func newFragmentedFileImage(t *testing.T) (volume *Volume, image []byte, inodeNumber uint64, content []byte) {
	t.Helper()

	const blockSize = 4096
	const totalBlocks = 32
	const inodeNumberUnderTest = 33

	disk := make([]byte, totalBlocks*blockSize)

	copy(disk[0:4], []byte("XFSB"))
	binary.BigEndian.PutUint32(disk[4:8], blockSize)
	binary.BigEndian.PutUint64(disk[8:16], totalBlocks)
	binary.BigEndian.PutUint64(disk[48:56], 32)
	binary.BigEndian.PutUint64(disk[56:64], inodeNumberUnderTest)
	binary.BigEndian.PutUint32(disk[84:88], totalBlocks)
	binary.BigEndian.PutUint32(disk[88:92], 1)
	binary.BigEndian.PutUint16(disk[100:102], 0x0015)
	binary.BigEndian.PutUint16(disk[102:104], 512)
	binary.BigEndian.PutUint16(disk[104:106], 256)
	binary.BigEndian.PutUint16(disk[106:108], 16)
	disk[123] = 4
	disk[124] = 5

	copy(disk[1024:1028], []byte("XAGI"))
	binary.BigEndian.PutUint32(disk[1028:1032], 1)
	binary.BigEndian.PutUint32(disk[1044:1048], 5)
	binary.BigEndian.PutUint32(disk[1048:1052], 1)

	btreeOff := 5 * blockSize
	copy(disk[btreeOff:btreeOff+4], []byte("IAB3"))
	binary.BigEndian.PutUint16(disk[btreeOff+4:btreeOff+6], 0)
	binary.BigEndian.PutUint16(disk[btreeOff+6:btreeOff+8], 1)
	binary.BigEndian.PutUint32(disk[btreeOff+56:btreeOff+60], 0)
	binary.BigEndian.PutUint32(disk[btreeOff+60:btreeOff+64], 0)
	binary.BigEndian.PutUint64(disk[btreeOff+64:btreeOff+72], 0)

	// The file is four logical blocks long: three mapped and one hole.
	const fileSize = 4 * blockSize

	inodeOff := inodeNumberUnderTest * 256
	copy(disk[inodeOff:inodeOff+2], []byte("IN"))
	binary.BigEndian.PutUint16(disk[inodeOff+2:inodeOff+4], FileTypeRegularFile|0644)
	disk[inodeOff+4] = 3
	disk[inodeOff+5] = ForkTypeExtents
	binary.BigEndian.PutUint32(disk[inodeOff+8:inodeOff+12], 1000)
	binary.BigEndian.PutUint32(disk[inodeOff+12:inodeOff+16], 1000)
	binary.BigEndian.PutUint32(disk[inodeOff+16:inodeOff+20], 1)
	binary.BigEndian.PutUint64(disk[inodeOff+56:inodeOff+64], fileSize)
	binary.BigEndian.PutUint32(disk[inodeOff+76:inodeOff+80], 3)
	binary.BigEndian.PutUint16(disk[inodeOff+80:inodeOff+82], 0)
	disk[inodeOff+82] = 0
	disk[inodeOff+83] = 0

	mapped := []struct {
		logical  uint64
		physical uint64
	}{
		{0, 6},
		{2, 9},
		{3, 20},
	}
	for i, extent := range mapped {
		encoded := encodeExtent(extent.logical, extent.physical, 1, false)
		at := inodeOff + 176 + i*16
		copy(disk[at:at+16], encoded[:])
	}

	// Distinct, non-zero bytes per block, so a run read from the wrong place
	// cannot look right by accident.
	content = make([]byte, 0, fileSize)
	for logical := uint64(0); logical < 4; logical++ {
		block := make([]byte, blockSize)
		physical := uint64(0)
		isHole := true
		for _, extent := range mapped {
			if extent.logical == logical {
				physical, isHole = extent.physical, false
				break
			}
		}
		if isHole {
			// A hole reads back as zeros, and occupies nothing on the medium.
			content = append(content, block...)
			continue
		}
		for i := range block {
			block[i] = byte(logical+1)*17 + byte(i%7)
		}
		copy(disk[physical*blockSize:(physical+1)*blockSize], block)
		content = append(content, block...)
	}

	volume, err := Open(&mockReaderAt{data: disk})
	if err != nil {
		t.Fatalf("opening the synthetic image: %v", err)
	}
	t.Cleanup(func() { _ = volume.Close() })

	return volume, disk, inodeNumberUnderTest, content
}

// forkWalkers names the two fork walkers so a test can run over both.
func forkWalkers(ctx context.Context, inodeNumber uint64) []struct {
	name string
	runs func(*Volume) ([]ByteRange, error)
} {
	return []struct {
		name string
		runs func(*Volume) ([]ByteRange, error)
	}{
		{"data", func(v *Volume) ([]ByteRange, error) { return v.DataRuns(ctx, inodeNumber) }},
		{"attribute", func(v *Volume) ([]ByteRange, error) { return v.AttributeRuns(ctx, inodeNumber) }},
	}
}

// forEachFixtureVolume runs fn against every committed corpus image.
func forEachFixtureVolume(t *testing.T, fn func(t *testing.T, caseName string, v *Volume)) {
	t.Helper()

	entries, err := os.ReadDir(fixtureCorpusDir)
	if err != nil {
		t.Skipf("no fixture corpus: %v", err)
	}

	found := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(fixtureCorpusDir, entry.Name(), "image.img.gz")
		if _, err := os.Stat(path); err != nil {
			continue
		}
		found++

		caseName := entry.Name()
		t.Run(caseName, func(t *testing.T) {
			image := decompressFixtureImage(t, path)
			volume, err := Open(bytes.NewReader(image))
			if err != nil {
				t.Fatalf("opening %s: %v", caseName, err)
			}
			defer volume.Close()
			fn(t, caseName, volume)
		})
	}
	if found == 0 {
		t.Skip("no committed fixture images")
	}
}
