package libxfs

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// A committed snapshot of Report output over a synthetic tree.
//
// Report's inode discovery is a sequential depth-first walk whose ordering is
// what makes the whole report deterministic. Promoting that walk to the
// exported Volume.Walk means rewriting it, and the ways that can go subtly
// wrong — a different sibling order, a lost subtree, a root counted twice —
// all produce a report that still looks reasonable. Comparing against bytes
// captured before the change is the only check that catches them.
//
// Regenerate with LIBXFS_WRITE_FIXTURES set, and only when the difference has
// been read and is intended.

const walkGoldenPath = "testdata/report_walk_golden.json"

// newWalkFixtureTree builds a tree deep and wide enough for ordering to matter:
// siblings that sort differently from the order they are written in, nested
// directories, an empty directory, and a file shared by two names.
func newWalkFixtureTree(t *testing.T) *fixtureImage {
	t.Helper()

	image := newFixtureImage(5, 0)

	const (
		inodeZulu   = fixtureFirstInode     // 33
		inodeAlpha  = fixtureFirstInode + 1 // 34
		inodeMid    = fixtureFirstInode + 2 // 35
		inodeEmpty  = fixtureFirstInode + 3 // 36
		inodeNested = fixtureFirstInode + 4 // 37
		inodeShared = fixtureFirstInode + 5 // 38
	)

	// Written deliberately out of order, so a walk that forgets to sort
	// produces a different report than one that does.
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "zulu.bin", inodeNumber: inodeZulu, fileType: DirEntryFileTypeRegularFile},
		{name: "mid", inodeNumber: inodeMid, fileType: DirEntryFileTypeDirectory},
		{name: "alpha.txt", inodeNumber: inodeAlpha, fileType: DirEntryFileTypeRegularFile},
		{name: "empty", inodeNumber: inodeEmpty, fileType: DirEntryFileTypeDirectory},
	})
	image.addShortFormDirectory(inodeMid, fixtureRootInode, []fixtureEntry{
		{name: "nested", inodeNumber: inodeNested, fileType: DirEntryFileTypeDirectory},
		{name: "shared.dat", inodeNumber: inodeShared, fileType: DirEntryFileTypeRegularFile},
	})
	image.addShortFormDirectory(inodeNested, inodeMid, []fixtureEntry{
		// The same inode under a second name, which a visited set must collapse.
		{name: "again.dat", inodeNumber: inodeShared, fileType: DirEntryFileTypeRegularFile},
	})
	image.addShortFormDirectory(inodeEmpty, fixtureRootInode, nil)

	image.addExtentFile(inodeZulu, 2*fixtureBlockSize, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: 40, blockCount: 2},
	})
	image.addExtentFile(inodeAlpha, 3*fixtureBlockSize, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: 50, blockCount: 1},
		{logicalBlock: 2, physicalBlock: 55, blockCount: 1},
	})
	image.addExtentFile(inodeShared, fixtureBlockSize, []fixtureExtent{
		{logicalBlock: 0, physicalBlock: 60, blockCount: 1},
	})

	for _, inode := range []uint64{inodeZulu, inodeAlpha, inodeShared} {
		image.setInodeGeneration(inode, uint32(inode)*7)
		image.writeInodeTimestamps(inode, int64(inode)*1_000_000_000)
	}
	image.setUUIDs(fixtureUUID(0x30), [16]byte{})

	return image
}

// walkGoldenReport renders the report with every field that varies between runs
// removed, so the comparison is about the walk rather than about the clock.
func walkGoldenReport(t *testing.T, volume *Volume) []byte {
	t.Helper()

	report, err := volume.ReportWithOptions(ReportOptions{
		IncludeDirectoryArtifacts: true,
	})
	if err != nil {
		t.Fatalf("ReportWithOptions failed: %v", err)
	}
	report.GeneratedAt = report.GeneratedAt.UTC().Truncate(0)

	rendered, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		t.Fatalf("marshalling the report failed: %v", err)
	}

	var normalized map[string]any
	if err := json.Unmarshal(rendered, &normalized); err != nil {
		t.Fatalf("re-reading the report failed: %v", err)
	}
	delete(normalized, "generated_at")

	out, err := json.MarshalIndent(normalized, "", "  ")
	if err != nil {
		t.Fatalf("re-marshalling the report failed: %v", err)
	}
	return append(out, '\n')
}

// stripCarriageReturns makes the comparison independent of how the golden
// file happened to land on disk. The report is always marshalled with LF,
// but Git for Windows checks text out as CRLF by default, which rewrites
// every line of the committed file on a Windows clone. .gitattributes pins
// the file to LF for fresh checkouts; this covers clones predating it.
func stripCarriageReturns(data []byte) []byte {
	return bytes.ReplaceAll(data, []byte("\r\n"), []byte("\n"))
}

// TestReportWalkGolden is the gate on any change to inode discovery.
func TestReportWalkGolden(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	got := walkGoldenReport(t, volume)

	if os.Getenv(fixtureWriteEnvVar) != "" {
		if err := os.MkdirAll(filepath.Dir(walkGoldenPath), 0o755); err != nil {
			t.Fatalf("creating the fixture directory failed: %v", err)
		}
		if err := os.WriteFile(walkGoldenPath, got, 0o644); err != nil {
			t.Fatalf("writing %s failed: %v", walkGoldenPath, err)
		}
		t.Logf("wrote %s (%d bytes)", walkGoldenPath, len(got))
		return
	}

	want, err := os.ReadFile(walkGoldenPath)
	if err != nil {
		t.Fatalf("reading %s failed (%v); regenerate it with %s set",
			walkGoldenPath, err, fixtureWriteEnvVar)
	}
	if string(stripCarriageReturns(got)) != string(stripCarriageReturns(want)) {
		t.Fatalf("report output changed.\nRead the difference before regenerating with %s set.\n"+
			"--- want ---\n%s\n--- got ---\n%s", fixtureWriteEnvVar, want, got)
	}
}

// TestReportWalkGoldenIsNotTrivial guards the guard: a golden over an empty or
// single-entry tree would pass through almost any rewrite of the walk.
func TestReportWalkGoldenIsNotTrivial(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	report, err := volume.ReportWithOptions(ReportOptions{IncludeDirectoryArtifacts: true})
	if err != nil {
		t.Fatalf("ReportWithOptions failed: %v", err)
	}

	// Root, four directories and three files, with the shared inode counted
	// once however many names point at it.
	const wantFiles = 7
	if len(report.Files) != wantFiles {
		paths := make([]string, 0, len(report.Files))
		for _, file := range report.Files {
			paths = append(paths, file.Path)
		}
		t.Fatalf("report covers %d inodes, want %d: %v", len(report.Files), wantFiles, paths)
	}

	seenNested := false
	for _, file := range report.Files {
		if file.Path == "/mid/nested" {
			seenNested = true
		}
	}
	if !seenNested {
		t.Error("the golden tree lost its nested directory, so ordering depth is untested")
	}
}
