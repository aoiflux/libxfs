package libxfs

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"
)

// linkRoot points the root directory at a single child directory inode so
// that path based APIs can reach the fixture directory.
func linkRoot(image *fixtureImage, childInode uint64) {
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "dir", inodeNumber: childInode, fileType: DirEntryFileTypeDirectory},
	})
}

func assertNames(t *testing.T, got []DirectoryEntry, want ...string) {
	t.Helper()
	names := entryNames(got)
	if len(names) != len(want) {
		t.Fatalf("entry count mismatch: got %v want %v", names, want)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Fatalf("entry %d mismatch: got %v want %v", i, names, want)
		}
	}
}

// TestListDirectoryEntriesV5BlockDirectory is the regression test for the v5
// directory data header size.
//
// xfs_dir3_data_hdr is 64 bytes: xfs_dir3_blk_hdr(48) + best_free[3](12) +
// pad(4). Parsing a v5 block directory with a 56 byte header starts eight
// bytes early and misreads the first entry.
func TestListDirectoryEntriesV5BlockDirectory(t *testing.T) {
	image := newFixtureImage(5, 0)

	entries := append(dotEntries(fixtureFirstInode, fixtureRootInode),
		fixtureEntry{name: "alpha", inodeNumber: 40, fileType: DirEntryFileTypeRegularFile},
		fixtureEntry{name: "beta", inodeNumber: 41, fileType: DirEntryFileTypeDirectory},
	)
	block := image.buildDirectoryBlock(image.directoryBlockMagic(), entries)
	image.addBlockDirectory(fixtureFirstInode, [][]byte{block})
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)
	got, err := volume.ListDirectoryEntries(fixtureFirstInode)
	if err != nil {
		t.Fatalf("ListDirectoryEntries failed: %v", err)
	}
	assertNames(t, got, "alpha", "beta")

	if got[0].InodeNumber != 40 || got[1].InodeNumber != 41 {
		t.Fatalf("inode numbers mismatch: %+v", got)
	}
	if got[0].FileType != DirEntryFileTypeRegularFile || got[1].FileType != DirEntryFileTypeDirectory {
		t.Fatalf("file types mismatch: %+v", got)
	}
}

func TestListDirectoryEntriesV4BlockDirectory(t *testing.T) {
	image := newFixtureImage(4, 0)

	entries := append(dotEntries(fixtureFirstInode, fixtureRootInode),
		fixtureEntry{name: "alpha", inodeNumber: 40},
		fixtureEntry{name: "beta", inodeNumber: 41},
	)
	block := image.buildDirectoryBlock(image.directoryBlockMagic(), entries)
	image.addBlockDirectory(fixtureFirstInode, [][]byte{block})
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)
	got, err := volume.ListDirectoryEntries(fixtureFirstInode)
	if err != nil {
		t.Fatalf("ListDirectoryEntries failed: %v", err)
	}
	assertNames(t, got, "alpha", "beta")
}

// TestListDirectoryEntriesMultiBlockDirectory covers leaf/node format
// directories, where entries span several data blocks.
func TestListDirectoryEntriesMultiBlockDirectory(t *testing.T) {
	for _, formatVersion := range []uint8{4, 5} {
		image := newFixtureImage(formatVersion, 0)

		first := append(dotEntries(fixtureFirstInode, fixtureRootInode),
			namedEntries("a", 20, 100)...)
		blocks := [][]byte{
			image.buildDirectoryBlock(image.directoryDataMagic(), first),
			image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("b", 20, 200)),
			image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("c", 20, 300)),
		}
		image.addBlockDirectory(fixtureFirstInode, blocks)
		linkRoot(image, fixtureFirstInode)

		volume := image.open(t)
		listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode, DirectoryScanOptions{})
		if err != nil {
			t.Fatalf("v%d: listing failed: %v", formatVersion, err)
		}

		if len(listing.Entries) != 60 {
			t.Fatalf("v%d: expected 60 entries across 3 blocks, got %d", formatVersion, len(listing.Entries))
		}
		if listing.Format != DirectoryFormatMultiBlock {
			t.Fatalf("v%d: expected multi-block format, got %q", formatVersion, listing.Format)
		}
		if listing.BlocksScanned != 3 {
			t.Fatalf("v%d: expected 3 blocks scanned, got %d", formatVersion, listing.BlocksScanned)
		}
		if listing.Entries[0].Name != "a0" || listing.Entries[59].Name != "c19" {
			t.Fatalf("v%d: unexpected ordering: first=%s last=%s",
				formatVersion, listing.Entries[0].Name, listing.Entries[59].Name)
		}
	}
}

// TestListDirectoryEntriesLargeDirectoryBlock covers a directory block size
// larger than the filesystem block size (sb_dirblklog > 0).
func TestListDirectoryEntriesLargeDirectoryBlock(t *testing.T) {
	image := newFixtureImage(5, 4) // 64 KiB directory blocks on 4 KiB fs blocks
	if image.dirBlockSize != 65536 {
		t.Fatalf("unexpected directory block size: %d", image.dirBlockSize)
	}

	first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("x", 100, 100)...)
	blocks := [][]byte{
		image.buildDirectoryBlock(image.directoryDataMagic(), first),
		image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("y", 100, 500)),
	}
	image.addBlockDirectory(fixtureFirstInode, blocks)
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)
	listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode, DirectoryScanOptions{})
	if err != nil {
		t.Fatalf("listing failed: %v", err)
	}
	if len(listing.Entries) != 200 {
		t.Fatalf("expected 200 entries, got %d", len(listing.Entries))
	}
	if listing.BlocksScanned != 2 {
		t.Fatalf("expected 2 directory blocks scanned, got %d", listing.BlocksScanned)
	}
}

// TestListDirectoryEntriesSkipsHoles covers freed data blocks, which XFS
// punches out of the directory's logical space. Index 1 below is mapped by
// nothing, so it reads back as zeros without ever having been a block of
// anything; compare TestListDirectoryEntriesRejectsZeroedMappedBlock. The hash
// index names no entry there, which is what makes it a hole and not a lost
// block; compare TestListDirectoryEntriesRejectsLostMiddleBlock.
func TestListDirectoryEntriesSkipsHoles(t *testing.T) {
	image := newFixtureImage(5, 0)

	first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 5, 100)...)
	image.addIndexedDirectory(fixtureFirstInode, 3*uint64(image.dirBlockSize), map[uint64][]fixtureEntry{
		0: first,
		2: namedEntries("c", 5, 300),
	})
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)
	listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode, DirectoryScanOptions{})
	if err != nil {
		t.Fatalf("listing failed: %v", err)
	}
	if len(listing.Entries) != 10 {
		t.Fatalf("expected 10 entries across the hole, got %d", len(listing.Entries))
	}
	if len(listing.Anomalies) != 0 {
		t.Fatalf("a hole is normal and must not raise anomalies: %+v", listing.Anomalies)
	}
}

// assertDirectoryParseError checks that err is the ParseError a damaged
// directory listing reports, naming the field and offset of the damage.
func assertDirectoryParseError(t *testing.T, err error, field string, offset int64) {
	t.Helper()
	if !errors.Is(err, ErrInvalidInode) {
		t.Fatalf("err = %v, want one wrapping ErrInvalidInode", err)
	}
	var parseErr *ParseError
	if !errors.As(err, &parseErr) {
		t.Fatalf("err = %v, want a *ParseError", err)
	}
	if parseErr.Field != field || parseErr.Offset != offset {
		t.Fatalf("ParseError field=%q offset=%d, want field=%q offset=%d",
			parseErr.Field, parseErr.Offset, field, offset)
	}
}

// TestListDirectoryEntriesRejectsZeroedMappedBlock is XFS-1: a block the
// extent map points at that reads back as nothing but zeros. Every directory
// block begins with a magic number, so this was never a directory block. It
// is damage, or a region of a sparse disk image that was never written, and
// whatever entries it held are gone. Treating it as a hole lost them without
// a word: the rest of the directory came back with no error, and a directory
// of one block listed as empty, which reads as every file in it deleted.
func TestListDirectoryEntriesRejectsZeroedMappedBlock(t *testing.T) {
	for _, formatVersion := range []uint8{4, 5} {
		for _, dirBlockLog := range []uint8{0, 1} {
			name := "v" + itoa(int(formatVersion)) + "/dirblklog" + itoa(int(dirBlockLog))

			t.Run(name+"/data", func(t *testing.T) {
				image := newFixtureImage(formatVersion, dirBlockLog)
				dirBlockSize := uint64(image.dirBlockSize)
				first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 5, 100)...)
				image.addMappedDirectory(fixtureFirstInode, 3*dirBlockSize, map[uint64][]byte{
					0: image.buildDirectoryBlock(image.directoryDataMagic(), first),
					2: make([]byte, dirBlockSize),
				})
				linkRoot(image, fixtureFirstInode)
				volume := image.open(t)
				defer volume.Close()

				entries, err := volume.ListDirectoryEntries(fixtureFirstInode)
				assertDirectoryParseError(t, err, "directory_block_zeroed", int64(2*dirBlockSize))
				// What the intact block held still comes back alongside the error.
				if len(entries) != 5 {
					t.Fatalf("got %d entries alongside the error, want the 5 in block 0", len(entries))
				}

				listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode,
					DirectoryScanOptions{BestEffort: true})
				if err != nil {
					t.Fatalf("a best-effort scan failed: %v", err)
				}
				if !hasAnomaly(listing.Anomalies, "directory_block_zeroed") {
					t.Fatalf("a best-effort scan recorded no directory_block_zeroed: %+v", listing.Anomalies)
				}
			})

			t.Run(name+"/block", func(t *testing.T) {
				image := newFixtureImage(formatVersion, dirBlockLog)
				image.addBlockDirectory(fixtureFirstInode, [][]byte{make([]byte, image.dirBlockSize)})
				linkRoot(image, fixtureFirstInode)
				volume := image.open(t)
				defer volume.Close()

				entries, err := volume.ListDirectoryEntries(fixtureFirstInode)
				assertDirectoryParseError(t, err, "directory_block_zeroed", 0)
				if len(entries) != 0 {
					t.Fatalf("a directory whose only block is zeros listed %d entries", len(entries))
				}
			})
		}
	}
}

// TestListDirectoryEntriesRejectsDataBeyondVolume is the other half of XFS-1
// that loses entries. A directory's scan stops at the volume's capacity,
// because no valid directory reaches past it: XFS places a new data block at
// the lowest unused logical block. A damaged extent map can still put one
// there, and the kernel, which follows the map, would read it. Stopping short
// lost its entries and said nothing.
func TestListDirectoryEntriesRejectsDataBeyondVolume(t *testing.T) {
	image := newFixtureImage(5, 0)
	dirBlockSize := uint64(image.dirBlockSize)
	beyondVolume := uint64(fixtureAGBlocks) * 2

	first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 5, 100)...)
	image.addMappedDirectory(fixtureFirstInode, (beyondVolume+1)*dirBlockSize, map[uint64][]byte{
		0:            image.buildDirectoryBlock(image.directoryDataMagic(), first),
		beyondVolume: image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("z", 5, 300)),
	})
	linkRoot(image, fixtureFirstInode)
	volume := image.open(t)
	defer volume.Close()

	entries, err := volume.ListDirectoryEntries(fixtureFirstInode)
	capacity := int64(fixtureAGBlocks) * fixtureBlockSize
	assertDirectoryParseError(t, err, "directory_data_beyond_volume", capacity)
	if len(entries) != 5 {
		t.Fatalf("got %d entries alongside the error, want the 5 in block 0", len(entries))
	}

	listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode, DirectoryScanOptions{BestEffort: true})
	if err != nil {
		t.Fatalf("a best-effort scan failed: %v", err)
	}
	if !hasAnomaly(listing.Anomalies, "directory_data_beyond_volume") {
		t.Fatalf("a best-effort scan recorded no directory_data_beyond_volume: %+v", listing.Anomalies)
	}
}

// TestCorruptDirectorySizeAloneIsNotAnError pins the part of XFS-1 that loses
// nothing. A di_size past the volume and past the 32 GiB data space clamps the
// scan twice, but when nothing is mapped beyond the clamp no entry can have
// been missed, so the listing is whole and must not be refused.
func TestCorruptDirectorySizeAloneIsNotAnError(t *testing.T) {
	image := newFixtureImage(5, 0)
	entries := append(dotEntries(fixtureFirstInode, fixtureRootInode),
		fixtureEntry{name: "alpha", inodeNumber: 40, fileType: DirEntryFileTypeRegularFile})
	image.addBlockDirectory(fixtureFirstInode, [][]byte{
		image.buildDirectoryBlock(image.directoryBlockMagic(), entries),
	})
	linkRoot(image, fixtureFirstInode)
	image.setInodeSize(fixtureFirstInode, 1<<62)
	volume := image.open(t)
	defer volume.Close()

	listing, err := volume.ListDirectoryEntriesReport(fixtureFirstInode)
	if err != nil {
		t.Fatalf("a corrupt di_size with nothing mapped past the volume was refused: %v", err)
	}
	assertNames(t, listing.Entries, "alpha")
	for _, code := range []string{"directory_size_exceeds_data_space", "directory_size_exceeds_volume"} {
		if !hasAnomaly(listing.Anomalies, code) {
			t.Errorf("no %s anomaly: %+v", code, listing.Anomalies)
		}
	}
}

// TestListDirectoryEntriesRejectsMissingFirstBlock is XFS-5. A directory's
// first data block holds "." and "..", which XFS never removes, so that block
// is never freed and is never a hole. With nothing mapped there - its extent
// record zeroed, or moved where no scan reads - the scan took it for a freed
// block: the rest of the directory came back with no error, and a directory of
// one block listed as empty.
func TestListDirectoryEntriesRejectsMissingFirstBlock(t *testing.T) {
	for _, formatVersion := range []uint8{4, 5} {
		for _, dirBlockLog := range []uint8{0, 1} {
			name := "v" + itoa(int(formatVersion)) + "/dirblklog" + itoa(int(dirBlockLog))

			t.Run(name+"/data", func(t *testing.T) {
				image := newFixtureImage(formatVersion, dirBlockLog)
				image.addMappedDirectory(fixtureFirstInode, 3*uint64(image.dirBlockSize), map[uint64][]byte{
					1: image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("b", 5, 200)),
					2: image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("c", 5, 300)),
				})
				linkRoot(image, fixtureFirstInode)
				volume := image.open(t)
				defer volume.Close()

				entries, err := volume.ListDirectoryEntries(fixtureFirstInode)
				assertDirectoryParseError(t, err, "directory_first_block_missing", 0)
				if len(entries) != 10 {
					t.Fatalf("got %d entries alongside the error, want the 10 in blocks 1 and 2", len(entries))
				}

				listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode,
					DirectoryScanOptions{BestEffort: true})
				if err != nil {
					t.Fatalf("a best-effort scan failed: %v", err)
				}
				if !hasAnomaly(listing.Anomalies, "directory_first_block_missing") {
					t.Fatalf("a best-effort scan recorded no directory_first_block_missing: %+v", listing.Anomalies)
				}
			})

			t.Run(name+"/block", func(t *testing.T) {
				image := newFixtureImage(formatVersion, dirBlockLog)
				image.addMappedDirectory(fixtureFirstInode, uint64(image.dirBlockSize), nil)
				linkRoot(image, fixtureFirstInode)
				volume := image.open(t)
				defer volume.Close()

				entries, err := volume.ListDirectoryEntries(fixtureFirstInode)
				assertDirectoryParseError(t, err, "directory_first_block_missing", 0)
				if len(entries) != 0 {
					t.Fatalf("a directory with nothing mapped listed %d entries", len(entries))
				}
			})
		}
	}
}

// TestListDirectoryEntriesRejectsDataOutOfRange is the rest of XFS-5: written
// data mapped where no directory block can be. di_size is one past the last
// data block, and a directory maps nothing past its three 32 GiB spaces, so a
// block in either place was put there by a damaged extent map. The scan reads
// neither range, and lost whatever such a block held without a word.
func TestListDirectoryEntriesRejectsDataOutOfRange(t *testing.T) {
	cases := []struct {
		name string
		// misplaced is the directory-block index the stray block is mapped at,
		// and sizeBlocks the directory's di_size in directory blocks.
		misplaced  func(dirBlockSize uint64) uint64
		sizeBlocks uint64
		offset     func(dirBlockSize uint64) int64
	}{
		{
			name:       "past di_size",
			misplaced:  func(uint64) uint64 { return 2 },
			sizeBlocks: 2,
			offset:     func(dirBlockSize uint64) int64 { return int64(2 * dirBlockSize) },
		},
		{
			name:       "past the directory spaces",
			misplaced:  func(dirBlockSize uint64) uint64 { return dirSpaceEnd / dirBlockSize },
			sizeBlocks: 1,
			offset:     func(uint64) int64 { return int64(dirSpaceEnd) },
		},
	}

	layouts := []struct{ formatVersion, dirBlockLog uint8 }{{5, 0}, {4, 1}}
	for _, layout := range layouts {
		for _, tc := range cases {
			name := "v" + itoa(int(layout.formatVersion)) + "/dirblklog" + itoa(int(layout.dirBlockLog)) + "/" + tc.name
			t.Run(name, func(t *testing.T) {
				image := newFixtureImage(layout.formatVersion, layout.dirBlockLog)
				dirBlockSize := uint64(image.dirBlockSize)
				first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 5, 100)...)
				image.addMappedDirectory(fixtureFirstInode, tc.sizeBlocks*dirBlockSize, map[uint64][]byte{
					0:                          image.buildDirectoryBlock(image.directoryDataMagic(), first),
					tc.misplaced(dirBlockSize): image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("z", 5, 300)),
				})
				linkRoot(image, fixtureFirstInode)
				volume := image.open(t)
				defer volume.Close()

				entries, err := volume.ListDirectoryEntries(fixtureFirstInode)
				assertDirectoryParseError(t, err, "directory_data_out_of_range", tc.offset(dirBlockSize))
				if len(entries) != 5 {
					t.Fatalf("got %d entries alongside the error, want the 5 in block 0", len(entries))
				}

				listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode,
					DirectoryScanOptions{BestEffort: true})
				if err != nil {
					t.Fatalf("a best-effort scan failed: %v", err)
				}
				if !hasAnomaly(listing.Anomalies, "directory_data_out_of_range") {
					t.Fatalf("a best-effort scan recorded no directory_data_out_of_range: %+v", listing.Anomalies)
				}
			})
		}
	}
}

// zeroExtentRecord zeroes the position'th extent record in an inode's data
// fork. Records are kept in logical order, so position names a block.
func zeroExtentRecord(image *fixtureImage, inodeNumber uint64, position int) {
	forkOffset := inodeNumber*fixtureInodeSize + uint64(image.inodeHeaderSize())
	image.writeAt(forkOffset+uint64(position)*extentRecordSize, make([]byte, extentRecordSize))
}

// TestListDirectoryEntriesRejectsLostMiddleBlock is XFS-6. XFS frees a data
// block once it holds nothing, so a hole in the middle of a directory is
// normal, and a block whose extent record was zeroed, or moved where no scan
// reads, looks exactly like one. Only the hash index tells them apart, since
// it names the block of every live entry. Taken for a freed block, the lost
// block's entries vanished and the listing returned nil.
func TestListDirectoryEntriesRejectsLostMiddleBlock(t *testing.T) {
	damages := []struct {
		name   string
		damage func(image *fixtureImage, physicalBlock uint64)
	}{
		{"extent zeroed", func(image *fixtureImage, _ uint64) {
			zeroExtentRecord(image, fixtureFirstInode, 1)
		}},
		{"extent moved into the leaf space", func(image *fixtureImage, physicalBlock uint64) {
			// Two directory blocks past the leaf block, clear of its mapping.
			blocksPerDirBlock := uint64(image.dirBlockSize) / uint64(image.blockSize)
			record := encodeExtent((image.leafSpaceDirBlock()+2)*blocksPerDirBlock, physicalBlock,
				uint32(blocksPerDirBlock), false)
			forkOffset := fixtureFirstInode*fixtureInodeSize + uint64(image.inodeHeaderSize())
			image.writeAt(forkOffset+extentRecordSize, record[:])
		}},
	}

	for _, formatVersion := range []uint8{4, 5} {
		for _, dirBlockLog := range []uint8{0, 1} {
			for _, tc := range damages {
				name := "v" + itoa(int(formatVersion)) + "/dirblklog" + itoa(int(dirBlockLog)) + "/" + tc.name
				t.Run(name, func(t *testing.T) {
					image := newFixtureImage(formatVersion, dirBlockLog)
					dirBlockSize := uint64(image.dirBlockSize)
					placed := image.addIndexedDirectory(fixtureFirstInode, 3*dirBlockSize, map[uint64][]fixtureEntry{
						0: append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 5, 100)...),
						1: namedEntries("b", 5, 200),
						2: namedEntries("c", 5, 300),
					})
					tc.damage(image, placed[1])
					linkRoot(image, fixtureFirstInode)
					volume := image.open(t)
					defer volume.Close()

					entries, err := volume.ListDirectoryEntries(fixtureFirstInode)
					assertDirectoryParseError(t, err, "directory_indexed_block_missing", int64(dirBlockSize))
					if len(entries) != 10 {
						t.Fatalf("got %d entries alongside the error, want the 10 in blocks 0 and 2", len(entries))
					}

					listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode,
						DirectoryScanOptions{BestEffort: true})
					if err != nil {
						t.Fatalf("a best-effort scan failed: %v", err)
					}
					if !hasAnomaly(listing.Anomalies, "directory_indexed_block_missing") {
						t.Fatalf("a best-effort scan recorded no directory_indexed_block_missing: %+v", listing.Anomalies)
					}
				})
			}
		}
	}
}

// TestListDirectoryEntriesRejectsHoleWithoutIndex is the other side of XFS-6.
// A directory whose first block is a data block rather than a block-format
// block is in leaf or node format, so XFS keeps a hash index for it. When that
// index cannot be read, a lost block cannot be told from a freed one, and a
// listing with a hole in it is refused rather than vouched for.
func TestListDirectoryEntriesRejectsHoleWithoutIndex(t *testing.T) {
	image := newFixtureImage(5, 0)
	dirBlockSize := uint64(image.dirBlockSize)
	first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 5, 100)...)
	image.addMappedDirectory(fixtureFirstInode, 3*dirBlockSize, map[uint64][]byte{
		0: image.buildDirectoryBlock(image.directoryDataMagic(), first),
		2: image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("c", 5, 300)),
	})
	linkRoot(image, fixtureFirstInode)
	volume := image.open(t)
	defer volume.Close()

	entries, err := volume.ListDirectoryEntries(fixtureFirstInode)
	assertDirectoryParseError(t, err, "directory_hole_unverified", int64(dirBlockSize))
	// Why the index could not be read travels with the refusal.
	if !errors.Is(err, ErrUnsupportedDirFormat) {
		t.Errorf("err = %v, want it to carry the index's own error", err)
	}
	if len(entries) != 10 {
		t.Fatalf("got %d entries alongside the error, want the 10 in blocks 0 and 2", len(entries))
	}

	listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode, DirectoryScanOptions{BestEffort: true})
	if err != nil {
		t.Fatalf("a best-effort scan failed: %v", err)
	}
	if !hasAnomaly(listing.Anomalies, "directory_hole_unverified") {
		t.Fatalf("a best-effort scan recorded no directory_hole_unverified: %+v", listing.Anomalies)
	}
}

// TestListDirectoryHolesAgainstNodeIndex checks a hole against a node-format
// index, whose entries are spread over leaf blocks under a da node: a hole the
// index agrees with lists quietly, and a lost block is refused.
func TestListDirectoryHolesAgainstNodeIndex(t *testing.T) {
	for _, lose := range []bool{false, true} {
		name := "freed"
		if lose {
			name = "lost"
		}
		t.Run(name, func(t *testing.T) {
			image := newFixtureImage(5, 0)
			dirBlockSize := uint64(image.dirBlockSize)
			blocksPerDirBlock := dirBlockSize / uint64(image.blockSize)

			// Data at 0 and 2 with a hole at 1, a node and two leaves: five
			// extents, as many as a v5 fixture inode's fork holds.
			data := map[uint64][]fixtureEntry{
				0: append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 5, 100)...),
				2: namedEntries("c", 5, 300),
			}
			index := image.leafIndexForBlocks(data)
			half := len(index) / 2
			leafSpace := image.leafSpaceDirBlock()
			blocks := map[uint64][]byte{
				leafSpace: image.buildDirectoryNodeBlock([]uint32{
					uint32((leafSpace + 1) * blocksPerDirBlock),
					uint32((leafSpace + 2) * blocksPerDirBlock),
				}, 1),
				leafSpace + 1: image.buildDirectoryLeafBlock(index[:half], true),
				leafSpace + 2: image.buildDirectoryLeafBlock(index[half:], true),
			}
			for blockIndex, entries := range data {
				blocks[blockIndex] = image.buildDirectoryBlock(image.directoryDataMagic(), entries)
			}
			image.addMappedDirectory(fixtureFirstInode, 3*dirBlockSize, blocks)
			if lose {
				zeroExtentRecord(image, fixtureFirstInode, 1)
			}
			linkRoot(image, fixtureFirstInode)
			volume := image.open(t)
			defer volume.Close()

			listing, err := volume.ListDirectoryEntriesReport(fixtureFirstInode)
			if !lose {
				if err != nil {
					t.Fatalf("a hole the node index agrees with was refused: %v", err)
				}
				if len(listing.Entries) != 10 || len(listing.Anomalies) != 0 {
					t.Fatalf("got %d entries and anomalies %+v, want 10 and none",
						len(listing.Entries), listing.Anomalies)
				}
				return
			}
			assertDirectoryParseError(t, err, "directory_indexed_block_missing", int64(2*dirBlockSize))
			if len(listing.Entries) != 5 {
				t.Fatalf("got %d entries alongside the error, want the 5 in block 0", len(listing.Entries))
			}
		})
	}
}

// TestListDirectoryEntriesBtreeDirectory covers a directory whose data fork is
// an extent b-tree, exercising the b-tree extent mapping and the directory
// walker together.
func TestListDirectoryEntriesBtreeDirectory(t *testing.T) {
	for _, formatVersion := range []uint8{4, 5} {
		image := newFixtureImage(formatVersion, 0)

		first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 15, 100)...)
		blocks := [][]byte{
			image.buildDirectoryBlock(image.directoryDataMagic(), first),
			image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("b", 15, 200)),
		}
		image.addBtreeDirectory(fixtureFirstInode, blocks)
		linkRoot(image, fixtureFirstInode)

		volume := image.open(t)

		inode, err := volume.OpenInode(fixtureFirstInode)
		if err != nil {
			t.Fatalf("v%d: OpenInode failed: %v", formatVersion, err)
		}
		if inode.ForkType != ForkTypeBtree {
			t.Fatalf("v%d: expected a btree fork, got %d", formatVersion, inode.ForkType)
		}

		listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode, DirectoryScanOptions{})
		if err != nil {
			t.Fatalf("v%d: btree directory listing failed: %v", formatVersion, err)
		}
		if len(listing.Entries) != 30 {
			t.Fatalf("v%d: expected 30 entries, got %d", formatVersion, len(listing.Entries))
		}
		if listing.Entries[0].Name != "a0" || listing.Entries[29].Name != "b14" {
			t.Fatalf("v%d: unexpected ordering: %v", formatVersion, entryNames(listing.Entries))
		}
	}
}

func TestResolveInodeByPathThroughMultiBlockDirectory(t *testing.T) {
	image := newFixtureImage(5, 0)

	first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 30, 100)...)
	blocks := [][]byte{
		image.buildDirectoryBlock(image.directoryDataMagic(), first),
		image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("b", 30, 200)),
	}
	image.addBlockDirectory(fixtureFirstInode, blocks)
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)

	// The target lives in the second data block, which is only reachable once
	// the walker iterates past block zero.
	got, err := volume.ResolveInodeByPath("/dir/b17")
	if err != nil {
		t.Fatalf("ResolveInodeByPath failed: %v", err)
	}
	if got != 217 {
		t.Fatalf("unexpected inode: got %d want 217", got)
	}

	if _, err := volume.ResolveInodeByPath("/dir/missing"); !errors.Is(err, ErrInodeNotFound) {
		t.Fatalf("expected ErrInodeNotFound, got %v", err)
	}
}

func TestDirectoryParentInode(t *testing.T) {
	image := newFixtureImage(5, 0)

	entries := append(dotEntries(fixtureFirstInode, fixtureRootInode),
		fixtureEntry{name: "alpha", inodeNumber: 40, fileType: DirEntryFileTypeRegularFile})
	block := image.buildDirectoryBlock(image.directoryBlockMagic(), entries)
	image.addBlockDirectory(fixtureFirstInode, [][]byte{block})
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)

	parent, err := volume.DirectoryParentInode(fixtureFirstInode)
	if err != nil {
		t.Fatalf("DirectoryParentInode failed: %v", err)
	}
	if parent != fixtureRootInode {
		t.Fatalf("block directory parent mismatch: got %d want %d", parent, fixtureRootInode)
	}

	rootParent, err := volume.DirectoryParentInode(fixtureRootInode)
	if err != nil {
		t.Fatalf("DirectoryParentInode on short-form failed: %v", err)
	}
	if rootParent != fixtureRootInode {
		t.Fatalf("short-form parent mismatch: got %d want %d", rootParent, fixtureRootInode)
	}
}

// TestScanDirectoryRecordsCarvesAcrossBlocks checks that carved candidates are
// addressable: within a multi-block directory, a within-block offset alone is
// ambiguous.
func TestScanDirectoryRecordsCarvesAcrossBlocks(t *testing.T) {
	image := newFixtureImage(5, 0)

	first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 3, 100)...)
	blockZero := image.buildDirectoryBlock(image.directoryDataMagic(), first)

	// Second block: a free run covering everything after the header, holding
	// a stale entry that survived deletion.
	blockOne := make([]byte, image.dirBlockSize)
	copy(blockOne[0:4], image.directoryDataMagic())
	image.markFreeRun(blockOne, fixtureDir3DataHeaderSize, len(blockOne))

	ghostOffset := fixtureDir3DataHeaderSize + 32
	writeRawDirectoryEntry(blockOne, ghostOffset, fixtureEntry{
		name:        "deleted-file",
		inodeNumber: 999,
		fileType:    DirEntryFileTypeRegularFile,
	}, true)

	image.addBlockDirectory(fixtureFirstInode, [][]byte{blockZero, blockOne})
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)
	listing, err := volume.ScanDirectoryRecordsWithOptions(fixtureFirstInode, DirectoryScanOptions{})
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}

	var carved *DirectoryRecord
	for i := range listing.Records {
		if listing.Records[i].Name == "deleted-file" {
			carved = &listing.Records[i]
		}
	}
	if carved == nil {
		t.Fatalf("carved candidate not recovered: %+v", listing.Records)
	}

	if carved.Kind != RecordKindCarved || !carved.IsCarved || !carved.IsDeleted {
		t.Fatalf("carved record mislabelled: %+v", carved)
	}
	if carved.IsVerified() || !carved.IsProbabilistic() {
		t.Fatalf("carved record must not read as verified: %+v", carved)
	}
	if carved.BlockIndex != 1 {
		t.Fatalf("carved record block index mismatch: got %d want 1", carved.BlockIndex)
	}
	wantOffset := uint64(image.dirBlockSize) + uint64(ghostOffset)
	if carved.LogicalOffset != wantOffset {
		t.Fatalf("carved logical offset mismatch: got %d want %d", carved.LogicalOffset, wantOffset)
	}
	if carved.Confidence != ConfidenceHigh {
		t.Fatalf("expected high confidence from a matching tag, got %q", carved.Confidence)
	}
	if !hasReason(carved.ConfidenceReasons, ReasonTagMatchesOffset) {
		t.Fatalf("expected tag evidence, got %v", carved.ConfidenceReasons)
	}

	// Active records from block zero must remain distinguishable.
	for _, record := range listing.Records {
		if record.Name == "a0" {
			if !record.IsVerified() || record.IsProbabilistic() {
				t.Fatalf("active record mislabelled: %+v", record)
			}
			if record.Kind != RecordKindActive {
				t.Fatalf("active record kind mismatch: %+v", record)
			}
		}
	}
}

func TestScanDirectoryRecordsFreeSlotIsNotAnEntry(t *testing.T) {
	image := newFixtureImage(5, 0)

	entries := append(dotEntries(fixtureFirstInode, fixtureRootInode),
		fixtureEntry{name: "alpha", inodeNumber: 40, fileType: DirEntryFileTypeRegularFile})
	block := image.buildDirectoryBlock(image.directoryBlockMagic(), entries)
	image.addBlockDirectory(fixtureFirstInode, [][]byte{block})
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)
	records, err := volume.ScanDirectoryRecords(fixtureFirstInode)
	if err != nil {
		t.Fatalf("ScanDirectoryRecords failed: %v", err)
	}

	freeSlots := 0
	for _, record := range records {
		if record.Kind != RecordKindFreeSlot {
			continue
		}
		freeSlots++
		if record.Name != "" || record.InodeNumber != 0 {
			t.Fatalf("free slot must not carry a recovered identity: %+v", record)
		}
		if record.IsVerified() {
			t.Fatalf("free slot must not read as verified: %+v", record)
		}
		if record.Confidence != ConfidenceLow {
			t.Fatalf("free slot confidence mismatch: %+v", record)
		}
	}
	if freeSlots != 1 {
		t.Fatalf("expected exactly one free slot record, got %d: %+v", freeSlots, records)
	}
}

// TestBestEffortRecoversPartialDirectory checks that a damaged block does not
// discard entries already recovered from healthy blocks.
func TestBestEffortRecoversPartialDirectory(t *testing.T) {
	image := newFixtureImage(5, 0)

	first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 10, 100)...)
	blockZero := image.buildDirectoryBlock(image.directoryDataMagic(), first)

	blockOne := image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("b", 4, 200))
	// Damage the free-run header that covers the rest of the block, so its
	// declared length runs past the end of the entry region.
	freeRunOffset := fixtureDir3DataHeaderSize + 4*fixtureEntryLength(len("b0"), true)
	binary.BigEndian.PutUint16(blockOne[freeRunOffset+2:freeRunOffset+4], 0xfffe)

	image.addBlockDirectory(fixtureFirstInode, [][]byte{blockZero, blockOne})
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)

	if _, err := volume.ListDirectoryEntries(fixtureFirstInode); err == nil {
		t.Fatal("strict mode must reject a malformed directory entry")
	}

	listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode, DirectoryScanOptions{BestEffort: true})
	if err != nil {
		t.Fatalf("best-effort listing failed: %v", err)
	}
	if len(listing.Entries) < 11 {
		t.Fatalf("best-effort must retain entries recovered before the damage, got %d", len(listing.Entries))
	}
	if len(listing.Anomalies) == 0 {
		t.Fatal("best-effort recovery must report an anomaly")
	}
	if listing.Entries[0].Name != "a0" {
		t.Fatalf("unexpected first entry: %+v", listing.Entries[0])
	}
}

// TestDirectorySizeIsBounded checks that an implausible di_size neither
// allocates unbounded memory nor drives an unbounded walk.
func TestDirectorySizeIsBounded(t *testing.T) {
	image := newFixtureImage(5, 0)

	entries := append(dotEntries(fixtureFirstInode, fixtureRootInode),
		fixtureEntry{name: "alpha", inodeNumber: 40, fileType: DirEntryFileTypeRegularFile})
	block := image.buildDirectoryBlock(image.directoryBlockMagic(), entries)
	image.addBlockDirectory(fixtureFirstInode, [][]byte{block})
	linkRoot(image, fixtureFirstInode)

	// A directory claiming to be larger than the entire volume.
	image.setInodeSize(fixtureFirstInode, 1<<62)

	volume := image.open(t)
	listing, err := volume.ScanDirectoryRecordsWithOptions(fixtureFirstInode, DirectoryScanOptions{
		BestEffort: true,
		MaxBlocks:  64,
	})
	if err != nil {
		t.Fatalf("bounded scan failed: %v", err)
	}
	if listing.BlocksScanned > 64 {
		t.Fatalf("scan exceeded the block cap: %d", listing.BlocksScanned)
	}
	if !hasAnomaly(listing.Anomalies, "directory_size_exceeds_volume") {
		t.Fatalf("expected a volume-capacity anomaly, got %+v", listing.Anomalies)
	}
}

func TestDirectoryUnalignedSizeIsReported(t *testing.T) {
	image := newFixtureImage(5, 0)

	entries := append(dotEntries(fixtureFirstInode, fixtureRootInode),
		fixtureEntry{name: "alpha", inodeNumber: 40, fileType: DirEntryFileTypeRegularFile})
	block := image.buildDirectoryBlock(image.directoryBlockMagic(), entries)
	image.addBlockDirectory(fixtureFirstInode, [][]byte{block})
	linkRoot(image, fixtureFirstInode)

	image.setInodeSize(fixtureFirstInode, uint64(image.dirBlockSize)-9)

	volume := image.open(t)
	listing, err := volume.ScanDirectoryRecordsWithOptions(fixtureFirstInode, DirectoryScanOptions{BestEffort: true})
	if err != nil {
		t.Fatalf("scan failed: %v", err)
	}
	if !hasAnomaly(listing.Anomalies, "directory_size_unaligned") {
		t.Fatalf("expected an alignment anomaly, got %+v", listing.Anomalies)
	}
}

func TestDirectoryEntryCapTruncates(t *testing.T) {
	image := newFixtureImage(5, 0)

	first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 30, 100)...)
	blocks := [][]byte{
		image.buildDirectoryBlock(image.directoryDataMagic(), first),
		image.buildDirectoryBlock(image.directoryDataMagic(), namedEntries("b", 30, 200)),
	}
	image.addBlockDirectory(fixtureFirstInode, blocks)
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)
	listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode, DirectoryScanOptions{MaxEntries: 10})
	if err != nil {
		t.Fatalf("capped listing failed: %v", err)
	}
	if len(listing.Entries) != 10 {
		t.Fatalf("expected the cap to apply, got %d entries", len(listing.Entries))
	}
	if !listing.Truncated {
		t.Fatal("a capped listing must report truncation rather than look complete")
	}
	// A listing does not surface Records; only a forensic scan does.
	if len(listing.Records) != 0 {
		t.Fatalf("a listing should not build records, got %d", len(listing.Records))
	}

	scan, err := volume.ScanDirectoryRecordsWithOptions(fixtureFirstInode, DirectoryScanOptions{MaxEntries: 10})
	if err != nil {
		t.Fatalf("capped scan failed: %v", err)
	}
	if len(scan.Records) != 10 {
		t.Fatalf("expected the cap to apply to records, got %d", len(scan.Records))
	}
	if !scan.Truncated {
		t.Fatal("a capped scan must report truncation")
	}
}

// TestLargeDirectoryListing exercises a wide directory spanning many blocks,
// with long names, and asserts completeness and order.
func TestLargeDirectoryListing(t *testing.T) {
	image := newFixtureImage(5, 0)

	const entriesPerBlock = 60
	const blockCount = 20

	blocks := make([][]byte, 0, blockCount)
	expected := make([]string, 0, entriesPerBlock*blockCount)
	inode := uint64(1000)

	for b := 0; b < blockCount; b++ {
		entries := make([]fixtureEntry, 0, entriesPerBlock+2)
		if b == 0 {
			entries = append(entries, dotEntries(fixtureFirstInode, fixtureRootInode)...)
		}
		for i := 0; i < entriesPerBlock; i++ {
			name := "block" + itoa(b) + "_entry" + itoa(i)
			entries = append(entries, fixtureEntry{
				name:        name,
				inodeNumber: inode,
				fileType:    DirEntryFileTypeRegularFile,
			})
			expected = append(expected, name)
			inode++
		}
		blocks = append(blocks, image.buildDirectoryBlock(image.directoryDataMagic(), entries))
	}

	image.addBlockDirectory(fixtureFirstInode, blocks)
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)
	got, err := volume.ListDirectoryEntries(fixtureFirstInode)
	if err != nil {
		t.Fatalf("large directory listing failed: %v", err)
	}
	if len(got) != len(expected) {
		t.Fatalf("expected %d entries, got %d", len(expected), len(got))
	}
	for i := range expected {
		if got[i].Name != expected[i] {
			t.Fatalf("entry %d mismatch: got %q want %q", i, got[i].Name, expected[i])
		}
	}
}

func TestLongDirectoryEntryName(t *testing.T) {
	image := newFixtureImage(5, 0)

	longName := strings.Repeat("n", maxDirectoryNameBytes)
	entries := append(dotEntries(fixtureFirstInode, fixtureRootInode),
		fixtureEntry{name: longName, inodeNumber: 40, fileType: DirEntryFileTypeRegularFile},
		fixtureEntry{name: "after", inodeNumber: 41, fileType: DirEntryFileTypeRegularFile},
	)
	block := image.buildDirectoryBlock(image.directoryDataMagic(), entries)
	image.addBlockDirectory(fixtureFirstInode, [][]byte{block})
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)
	got, err := volume.ListDirectoryEntries(fixtureFirstInode)
	if err != nil {
		t.Fatalf("listing failed: %v", err)
	}
	assertNames(t, got, longName, "after")
}

// TestUnexpectedBlockInDataSpace covers a leaf block appearing below di_size,
// which should never happen on a healthy filesystem.
func TestUnexpectedBlockInDataSpace(t *testing.T) {
	image := newFixtureImage(5, 0)

	first := append(dotEntries(fixtureFirstInode, fixtureRootInode), namedEntries("a", 4, 100)...)

	leafBlock := make([]byte, image.dirBlockSize)
	binary.BigEndian.PutUint16(leafBlock[daBlockInfoMagicOffset:daBlockInfoMagicOffset+2], dirLeaf1MagicV5)

	image.addBlockDirectory(fixtureFirstInode, [][]byte{
		image.buildDirectoryBlock(image.directoryDataMagic(), first),
		leafBlock,
	})
	linkRoot(image, fixtureFirstInode)

	volume := image.open(t)

	if _, err := volume.ListDirectoryEntries(fixtureFirstInode); !errors.Is(err, ErrUnsupportedDirFormat) {
		t.Fatalf("strict mode should reject a leaf block in the data space, got %v", err)
	}

	listing, err := volume.ListDirectoryEntriesWithOptions(fixtureFirstInode, DirectoryScanOptions{BestEffort: true})
	if err != nil {
		t.Fatalf("best-effort listing failed: %v", err)
	}
	if len(listing.Entries) != 4 {
		t.Fatalf("expected the healthy block's entries, got %d", len(listing.Entries))
	}
	if !hasAnomaly(listing.Anomalies, "directory_unexpected_block") {
		t.Fatalf("expected an unexpected-block anomaly, got %+v", listing.Anomalies)
	}
}

func TestShortFormDirectoryExposesFileTypeAndParent(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "sub", inodeNumber: 40, fileType: DirEntryFileTypeDirectory},
		{name: "file", inodeNumber: 41, fileType: DirEntryFileTypeRegularFile},
	})

	volume := image.open(t)
	entries, err := volume.ListRootDirectoryEntries()
	if err != nil {
		t.Fatalf("ListRootDirectoryEntries failed: %v", err)
	}
	assertNames(t, entries, "sub", "file")

	if entries[0].FileType != DirEntryFileTypeDirectory {
		t.Fatalf("expected directory ftype, got %d", entries[0].FileType)
	}
	if entries[1].FileType != DirEntryFileTypeRegularFile {
		t.Fatalf("expected regular file ftype, got %d", entries[1].FileType)
	}
	if DirEntryFileTypeName(entries[1].FileType) != "regular_file" {
		t.Fatalf("unexpected ftype name: %q", DirEntryFileTypeName(entries[1].FileType))
	}
}

// writeRawDirectoryEntry lays down an entry structure at an arbitrary offset,
// bypassing block framing, to simulate a stale record inside reclaimed space.
func writeRawDirectoryEntry(block []byte, offset int, entry fixtureEntry, hasFileType bool) {
	recordLength := fixtureEntryLength(len(entry.name), hasFileType)
	binary.BigEndian.PutUint64(block[offset:offset+8], entry.inodeNumber)
	block[offset+8] = byte(len(entry.name))
	copy(block[offset+9:], entry.name)
	if hasFileType {
		block[offset+9+len(entry.name)] = entry.fileType
	}
	binary.BigEndian.PutUint16(block[offset+recordLength-2:offset+recordLength], uint16(offset))
}

func hasReason(reasons []string, want string) bool {
	for _, reason := range reasons {
		if reason == want {
			return true
		}
	}
	return false
}

func hasAnomaly(anomalies []ReportAnomaly, code string) bool {
	for _, anomaly := range anomalies {
		if anomaly.Code == code {
			return true
		}
	}
	return false
}
