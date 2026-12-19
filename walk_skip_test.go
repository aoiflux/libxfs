package libxfs

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The walk's account of what it left out.
//
// A walk that returns nil after stepping over part of a volume is the failure
// these tests exist to prevent: a comparison of two captures would read the
// missing part as deleted. Each test damages exactly one structure and checks
// that the damage surfaces in all three places it must - as an error under
// Strict, as one OnSkip call naming the path, inode, reason and error, and as
// one anomaly - and that it costs nothing outside its own subtree.

// Inode numbers in newSkipWalkFixture.
const (
	skipWalkBlockDir  = fixtureFirstInode     // 33: one block-format block
	skipWalkDataDir   = fixtureFirstInode + 1 // 34: data blocks at 0 and 2, and a leaf index
	skipWalkFile      = fixtureFirstInode + 2 // 35: named file.txt and link.txt
	skipWalkFirstLeaf = fixtureFirstInode + 3 // 36..41: the directories' files
	skipWalkLeafCount = 6
)

// skipWalkTree is every path the walk delivers from an undamaged
// newSkipWalkFixture, in order. link.txt is not among them: it names the inode
// file.txt already delivered, so the walk reports it as a revisit instead.
var skipWalkTree = []string{
	"/blockdir", "/blockdir/b0", "/blockdir/b1",
	"/datadir", "/datadir/d0", "/datadir/d1", "/datadir/e0", "/datadir/e1",
	"/file.txt",
}

// skipWalkFixture is a small tree holding a directory of each on-disk shape a
// walk lists, so that a test can damage one and know which path, inode and
// reason the damage has to surface as.
type skipWalkFixture struct {
	image *fixtureImage
	// blockDirBlock is the physical block where blockdir's only block starts.
	blockDirBlock uint64
	// dataDirBlocks maps datadir's directory-block indexes to the physical
	// block each starts at. Index 1 is a hole and is absent; the leaf block
	// indexing the other two sits at the start of the leaf space.
	dataDirBlocks map[uint64]uint64
}

func newSkipWalkFixture(t testing.TB, formatVersion, dirBlockLog uint8) *skipWalkFixture {
	t.Helper()

	image := newFixtureImage(formatVersion, dirBlockLog)
	dirBlockSize := uint64(image.dirBlockSize)

	// Written out of order, and with the hard link before its first name, so
	// the revisit depends on the walk's sorting rather than on disk order.
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "link.txt", inodeNumber: skipWalkFile, fileType: DirEntryFileTypeRegularFile},
		{name: "datadir", inodeNumber: skipWalkDataDir, fileType: DirEntryFileTypeDirectory},
		{name: "file.txt", inodeNumber: skipWalkFile, fileType: DirEntryFileTypeRegularFile},
		{name: "blockdir", inodeNumber: skipWalkBlockDir, fileType: DirEntryFileTypeDirectory},
	})
	blockDir := image.addMappedDirectory(skipWalkBlockDir, dirBlockSize, map[uint64][]byte{
		0: image.buildDirectoryBlock(image.directoryBlockMagic(),
			append(dotEntries(skipWalkBlockDir, fixtureRootInode), namedEntries("b", 2, skipWalkFirstLeaf)...)),
	})
	dataDir := image.addIndexedDirectory(skipWalkDataDir, 3*dirBlockSize, map[uint64][]fixtureEntry{
		0: append(dotEntries(skipWalkDataDir, fixtureRootInode), namedEntries("d", 2, skipWalkFirstLeaf+2)...),
		2: namedEntries("e", 2, skipWalkFirstLeaf+4),
	})
	for inode := uint64(skipWalkFile); inode < skipWalkFirstLeaf+skipWalkLeafCount; inode++ {
		image.writeInode(inode, FileTypeRegularFile|0644, ForkTypeExtents, 0, 0)
	}

	return &skipWalkFixture{image: image, blockDirBlock: blockDir[0], dataDirBlocks: dataDir}
}

func (s *skipWalkFixture) zeroDirectoryBlock(physicalBlock uint64) {
	start := physicalBlock * uint64(s.image.blockSize)
	clear(s.image.data[start : start+uint64(s.image.dirBlockSize)])
}

// zeroBlockDirBlock leaves blockdir's only block mapped but holding zeros, as
// damage or a never-written region of a sparse disk image would.
func (s *skipWalkFixture) zeroBlockDirBlock() { s.zeroDirectoryBlock(s.blockDirBlock) }

// zeroDataDirBlock does the same to datadir's second data block.
func (s *skipWalkFixture) zeroDataDirBlock() { s.zeroDirectoryBlock(s.dataDirBlocks[2]) }

// moveDataDirBlockBeyondVolume rewrites datadir's second extent to a logical
// block past the end of the volume, with di_size covering it, as only a
// damaged extent map can. The block itself is intact.
func (s *skipWalkFixture) moveDataDirBlockBeyondVolume() {
	image := s.image
	blocksPerDirBlock := uint64(image.dirBlockSize) / uint64(image.blockSize)
	beyondVolume := uint64(fixtureAGBlocks) * 2

	forkOffset := skipWalkDataDir*fixtureInodeSize + uint64(image.inodeHeaderSize())
	extent := encodeExtent(beyondVolume*blocksPerDirBlock, s.dataDirBlocks[2], uint32(blocksPerDirBlock), false)
	image.writeAt(forkOffset+uint64(len(extent)), extent[:])
	image.setInodeSize(skipWalkDataDir, (beyondVolume+1)*uint64(image.dirBlockSize))
}

// zeroBlockDirExtent zeroes blockdir's only extent record. The inode is intact
// and its block still holds its entries, but nothing maps the block any more.
func (s *skipWalkFixture) zeroBlockDirExtent() {
	forkOffset := skipWalkBlockDir*fixtureInodeSize + uint64(s.image.inodeHeaderSize())
	s.image.writeAt(forkOffset, make([]byte, extentRecordSize))
}

// zeroDataDirExtent zeroes the extent record mapping datadir's second data
// block. The hash index still names the block, which now reads as a hole.
func (s *skipWalkFixture) zeroDataDirExtent() { zeroExtentRecord(s.image, skipWalkDataDir, 1) }

// moveDataDirBlockPastDirectorySpace rewrites datadir's second extent to a
// logical block past the last of a directory's three spaces, where no
// directory block can be. di_size is unchanged and the block is intact.
func (s *skipWalkFixture) moveDataDirBlockPastDirectorySpace() {
	image := s.image
	blocksPerDirBlock := uint64(image.dirBlockSize) / uint64(image.blockSize)

	forkOffset := skipWalkDataDir*fixtureInodeSize + uint64(image.inodeHeaderSize())
	extent := encodeExtent(dirSpaceEnd/uint64(image.blockSize), s.dataDirBlocks[2], uint32(blocksPerDirBlock), false)
	image.writeAt(forkOffset+uint64(len(extent)), extent[:])
}

// corruptDataDirMagic gives datadir's second block a magic no directory block
// carries, which listings have always refused.
func (s *skipWalkFixture) corruptDataDirMagic() {
	image := s.image
	image.writeAt(s.dataDirBlocks[2]*uint64(image.blockSize), []byte("JUNK"))
}

// corruptDataDirInode destroys datadir's inode signature, so it will not open.
func (s *skipWalkFixture) corruptDataDirInode() {
	s.image.writeAt(skipWalkDataDir*fixtureInodeSize, []byte("XX"))
}

// skipRecord is one OnSkip call.
type skipRecord struct {
	path   string
	name   string
	inode  uint64
	reason SkipReason
	err    error
}

func (r skipRecord) String() string {
	return fmt.Sprintf("%s %d %s", r.path, r.inode, r.reason)
}

// walkRecording is everything one walk reported.
type walkRecording struct {
	visits    []string
	skips     []skipRecord
	anomalies []ReportAnomaly
	err       error
}

// recordWalk walks from the fixture root under options, with an OnSkip that
// records every call and lets the walk continue.
func recordWalk(volume *Volume, options WalkOptions) walkRecording {
	var recording walkRecording
	options.OnSkip = func(path string, entry DirectoryEntry, reason SkipReason, err error) error {
		recording.skips = append(recording.skips, skipRecord{
			path: path, name: entry.Name, inode: entry.InodeNumber, reason: reason, err: err,
		})
		return nil
	}
	recording.anomalies, recording.err = volume.WalkWithOptions(context.Background(), fixtureRootInode, options,
		func(path string, _ uint64, _ DirectoryEntry) error {
			recording.visits = append(recording.visits, path)
			return nil
		})
	return recording
}

func skipStrings(skips []skipRecord) []string {
	out := make([]string, 0, len(skips))
	for _, skip := range skips {
		out = append(out, skip.String())
	}
	return out
}

func assertSameStrings(t *testing.T, what string, got, want []string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%s:\n got  %q\n want %q", what, got, want)
	}
}

// without returns paths with every entry of lost removed, in order.
func without(paths []string, lost ...string) []string {
	out := make([]string, 0, len(paths))
	for _, path := range paths {
		if !contains(lost, path) {
			out = append(out, path)
		}
	}
	return out
}

func TestWalkSkipReasons(t *testing.T) {
	dataDirChildren := []string{"/datadir/d0", "/datadir/d1", "/datadir/e0", "/datadir/e1"}

	cases := []struct {
		name   string
		damage func(*skipWalkFixture)
		path   string
		inode  uint64
		reason SkipReason
		code   string
		// wantIs is what the error must wrap, and wantField the ParseError
		// field naming the damage, when it is one.
		wantIs    error
		wantField string
		lost      []string
	}{
		{
			name: "zeroed block-format block", damage: (*skipWalkFixture).zeroBlockDirBlock,
			path: "/blockdir", inode: skipWalkBlockDir, reason: SkipReadError, code: WalkAnomalyDirectoryListFailed,
			wantIs: ErrInvalidInode, wantField: "directory_block_zeroed",
			lost: []string{"/blockdir/b0", "/blockdir/b1"},
		},
		{
			name: "zeroed data block", damage: (*skipWalkFixture).zeroDataDirBlock,
			path: "/datadir", inode: skipWalkDataDir, reason: SkipReadError, code: WalkAnomalyDirectoryListFailed,
			wantIs: ErrInvalidInode, wantField: "directory_block_zeroed",
			lost: dataDirChildren,
		},
		{
			name: "data mapped beyond the volume", damage: (*skipWalkFixture).moveDataDirBlockBeyondVolume,
			path: "/datadir", inode: skipWalkDataDir, reason: SkipReadError, code: WalkAnomalyDirectoryListFailed,
			wantIs: ErrInvalidInode, wantField: "directory_data_beyond_volume",
			lost: dataDirChildren,
		},
		{
			name: "first block unmapped", damage: (*skipWalkFixture).zeroBlockDirExtent,
			path: "/blockdir", inode: skipWalkBlockDir, reason: SkipReadError, code: WalkAnomalyDirectoryListFailed,
			wantIs: ErrInvalidInode, wantField: "directory_first_block_missing",
			lost: []string{"/blockdir/b0", "/blockdir/b1"},
		},
		{
			name: "middle block unmapped", damage: (*skipWalkFixture).zeroDataDirExtent,
			path: "/datadir", inode: skipWalkDataDir, reason: SkipReadError, code: WalkAnomalyDirectoryListFailed,
			wantIs: ErrInvalidInode, wantField: "directory_indexed_block_missing",
			lost: dataDirChildren,
		},
		{
			name: "data mapped past the directory spaces", damage: (*skipWalkFixture).moveDataDirBlockPastDirectorySpace,
			path: "/datadir", inode: skipWalkDataDir, reason: SkipReadError, code: WalkAnomalyDirectoryListFailed,
			wantIs: ErrInvalidInode, wantField: "directory_data_out_of_range",
			lost: dataDirChildren,
		},
		{
			name: "unrecognised block magic", damage: (*skipWalkFixture).corruptDataDirMagic,
			path: "/datadir", inode: skipWalkDataDir, reason: SkipReadError, code: WalkAnomalyDirectoryListFailed,
			wantIs: ErrUnsupportedDirFormat,
			lost:   dataDirChildren,
		},
		{
			name: "unreadable directory inode", damage: (*skipWalkFixture).corruptDataDirInode,
			path: "/datadir", inode: skipWalkDataDir, reason: SkipInodeUnreadable, code: WalkAnomalyInodeOpenFailed,
			wantIs: ErrInvalidInode,
			lost:   append([]string{"/datadir"}, dataDirChildren...),
		},
	}

	layouts := []struct{ formatVersion, dirBlockLog uint8 }{{5, 0}, {4, 1}}
	for _, layout := range layouts {
		for _, tc := range cases {
			name := fmt.Sprintf("v%d-dirblklog%d/%s", layout.formatVersion, layout.dirBlockLog, tc.name)
			t.Run(name, func(t *testing.T) {
				fixture := newSkipWalkFixture(t, layout.formatVersion, layout.dirBlockLog)
				tc.damage(fixture)
				volume := fixture.image.open(t)
				defer volume.Close()

				// Strict refuses, naming the path. The damage comes before
				// link.txt in walk order, so nothing reached OnSkip first.
				strict := recordWalk(volume, WalkOptions{Strict: true})
				if strict.err == nil {
					t.Fatalf("a strict walk returned nil over damage at %s, having delivered %q",
						tc.path, strict.visits)
				}
				if !errors.Is(strict.err, tc.wantIs) || !strings.Contains(strict.err.Error(), tc.path) {
					t.Fatalf("strict err = %v, want it to wrap %v and name %s", strict.err, tc.wantIs, tc.path)
				}
				if len(strict.skips) != 0 {
					t.Fatalf("a strict walk called OnSkip for what it refused: %q", skipStrings(strict.skips))
				}

				lenient := recordWalk(volume, WalkOptions{})
				if lenient.err != nil {
					t.Fatalf("a lenient walk failed: %v", lenient.err)
				}

				// One call for the damage, and the revisit every walk of this
				// tree reports.
				assertSameStrings(t, "OnSkip calls", skipStrings(lenient.skips), []string{
					fmt.Sprintf("%s %d %s", tc.path, tc.inode, tc.reason),
					fmt.Sprintf("/link.txt %d %s", skipWalkFile, SkipRevisit),
				})
				damage := lenient.skips[0]
				if !errors.Is(damage.err, tc.wantIs) {
					t.Errorf("OnSkip err = %v, want it to wrap %v", damage.err, tc.wantIs)
				}
				if tc.wantField != "" {
					var parseErr *ParseError
					if !errors.As(damage.err, &parseErr) || parseErr.Field != tc.wantField {
						t.Errorf("OnSkip err = %v, want a ParseError for %s", damage.err, tc.wantField)
					}
				}
				if lenient.skips[1].err != nil {
					t.Errorf("a revisit carried an error: %v", lenient.skips[1].err)
				}

				if len(lenient.anomalies) != 1 {
					t.Fatalf("got %d anomalies, want exactly 1: %+v", len(lenient.anomalies), lenient.anomalies)
				}
				anomaly := lenient.anomalies[0]
				if anomaly.Code != tc.code || anomaly.Path != tc.path || anomaly.Inode != tc.inode {
					t.Errorf("anomaly = %+v, want %s at %s inode %d", anomaly, tc.code, tc.path, tc.inode)
				}

				// The damage costs its own subtree and nothing else.
				assertSameStrings(t, "delivered paths", lenient.visits, without(skipWalkTree, tc.lost...))
			})
		}
	}
}

// TestWalkOnSkipErrorStopsTheWalk checks every reason's exit: an error from
// OnSkip ends the walk at once and comes back exactly as it was returned.
func TestWalkOnSkipErrorStopsTheWalk(t *testing.T) {
	cases := []struct {
		name    string
		damage  func(*skipWalkFixture)
		options WalkOptions
		reason  SkipReason
	}{
		{"read-error", (*skipWalkFixture).zeroDataDirBlock, WalkOptions{}, SkipReadError},
		{"inode-unreadable", (*skipWalkFixture).corruptDataDirInode, WalkOptions{}, SkipInodeUnreadable},
		{"revisit", nil, WalkOptions{Strict: true}, SkipRevisit},
		{"entry-limit", nil, WalkOptions{MaxEntries: 3}, SkipEntryLimit},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newSkipWalkFixture(t, 5, 0)
			if tc.damage != nil {
				tc.damage(fixture)
			}
			volume := fixture.image.open(t)
			defer volume.Close()

			sentinel := errors.New("the caller has seen enough")
			var reasons []SkipReason
			stopped := false
			visitsAfterStop := 0

			options := tc.options
			options.OnSkip = func(_ string, _ DirectoryEntry, reason SkipReason, _ error) error {
				reasons = append(reasons, reason)
				stopped = true
				return sentinel
			}
			_, err := volume.WalkWithOptions(context.Background(), fixtureRootInode, options,
				func(string, uint64, DirectoryEntry) error {
					if stopped {
						visitsAfterStop++
					}
					return nil
				})

			if err != sentinel {
				t.Fatalf("err = %v, want the OnSkip error returned unchanged", err)
			}
			if len(reasons) != 1 || reasons[0] != tc.reason {
				t.Fatalf("OnSkip saw %q, want a single %s", reasons, tc.reason)
			}
			if visitsAfterStop != 0 {
				t.Errorf("the walk made %d visits after OnSkip stopped it", visitsAfterStop)
			}
		})
	}
}

// TestWalkHealthyTreeReportsOnlyItsRevisit checks that a volume with nothing
// wrong with it produces no anomaly and no skip other than the further name of
// its hard-linked file, which is reported so a caller can account for it, and
// that the walk itself is exactly what it was before OnSkip existed.
func TestWalkHealthyTreeReportsOnlyItsRevisit(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	for _, strict := range []bool{false, true} {
		recording := recordWalk(volume, WalkOptions{Strict: strict})
		if recording.err != nil {
			t.Fatalf("strict=%v: walk failed: %v", strict, recording.err)
		}
		if len(recording.anomalies) != 0 {
			t.Fatalf("strict=%v: a healthy tree produced anomalies: %+v", strict, recording.anomalies)
		}

		var wantVisits []string
		for _, line := range walkFixtureTreeOrder {
			wantVisits = append(wantVisits, strings.Fields(line)[0])
		}
		assertSameStrings(t, "delivered paths", recording.visits, wantVisits)

		assertSameStrings(t, "OnSkip calls", skipStrings(recording.skips), []string{
			fmt.Sprintf("/mid/shared.dat %d %s", fixtureFirstInode+5, SkipRevisit),
		})
		revisit := recording.skips[0]
		if revisit.name != "shared.dat" || revisit.err != nil {
			t.Errorf("revisit = %+v, want the entry named shared.dat and no error", revisit)
		}
	}
}

// TestWalkReportsEntryLimit checks the one early stop Strict allows: a cap the
// caller set. It is reported once, naming the first entry left out.
func TestWalkReportsEntryLimit(t *testing.T) {
	volume := newWalkFixtureTree(t).open(t)
	defer volume.Close()

	for _, strict := range []bool{false, true} {
		recording := recordWalk(volume, WalkOptions{MaxEntries: 3, Strict: strict})
		if recording.err != nil {
			t.Fatalf("strict=%v: a capped walk failed: %v", strict, recording.err)
		}
		assertSameStrings(t, "delivered paths", recording.visits, []string{"/alpha.txt", "/empty"})
		assertSameStrings(t, "OnSkip calls", skipStrings(recording.skips), []string{
			fmt.Sprintf("/mid %d %s", fixtureFirstInode+2, SkipEntryLimit),
		})
		if len(recording.anomalies) != 1 || recording.anomalies[0].Code != WalkAnomalyMaxEntriesReached {
			t.Fatalf("strict=%v: anomalies = %+v, want one %s", strict, recording.anomalies,
				WalkAnomalyMaxEntriesReached)
		}
	}
}

// TestWalkAnomalyCodesAndSkipReasonsAreStable pins values consumers match on.
// The codes are written into every report that records them, and the reasons
// are shared with libfat and libxfat, so renaming any of them would silently
// break a consumer rather than fail to compile one.
func TestWalkAnomalyCodesAndSkipReasonsAreStable(t *testing.T) {
	for _, pair := range [][2]string{
		{WalkAnomalyInodeOpenFailed, "INODE_OPEN_FAILED"},
		{WalkAnomalyDirectoryListFailed, "DIRECTORY_LIST_FAILED"},
		{WalkAnomalyMaxEntriesReached, "MAX_ENTRIES_REACHED"},
		{string(SkipInodeUnreadable), "inode-unreadable"},
		{string(SkipReadError), "read-error"},
		{string(SkipRevisit), "revisit"},
		{string(SkipEntryLimit), "entry-limit"},
	} {
		if pair[0] != pair[1] {
			t.Errorf("value %q, want %q", pair[0], pair[1])
		}
	}
}
