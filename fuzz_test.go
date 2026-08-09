package libxfs

import (
	"context"
	"testing"
)

// Fuzz targets for the parsers that consume attacker-controlled bytes.
//
// A forensic parser ingests hostile images by definition. The invariant for
// every target below is the same: never panic, never allocate without bound,
// always terminate. Correctness of the parse is asserted by the unit tests;
// these targets exist to prove the failure modes are graceful.

func FuzzParseDirectoryBlockRecords(f *testing.F) {
	image := newFixtureImage(5, 0)
	entries := append(dotEntries(fixtureFirstInode, fixtureRootInode),
		fixtureEntry{name: "alpha", inodeNumber: 40, fileType: DirEntryFileTypeRegularFile},
		fixtureEntry{name: "beta", inodeNumber: 41, fileType: DirEntryFileTypeDirectory},
	)
	f.Add(image.buildDirectoryBlock(image.directoryBlockMagic(), entries))
	f.Add(image.buildDirectoryBlock(image.directoryDataMagic(), entries))

	v4 := newFixtureImage(4, 0)
	f.Add(v4.buildDirectoryBlock(v4.directoryBlockMagic(), entries))
	f.Add(v4.buildDirectoryBlock(v4.directoryDataMagic(), entries))
	f.Add([]byte("XDD3"))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, block []byte) {
		for _, hasFileType := range []bool{true, false} {
			for _, bestEffort := range []bool{true, false} {
				records, anomalies, err := parseDirectoryBlockRecords(block, directoryParseContext{
					hasFileType:    hasFileType,
					includeDeleted: true,
					bestEffort:     bestEffort,
				})
				if err != nil {
					continue
				}
				for _, record := range records {
					// Every record must be self-describing: a caller has to be
					// able to tell fact from candidate without guessing.
					if record.Kind == "" {
						t.Fatalf("record without a kind: %+v", record)
					}
					if record.Kind == RecordKindCarved && !record.IsCarved {
						t.Fatalf("carved record not flagged: %+v", record)
					}
					if record.IsVerified() && record.IsProbabilistic() {
						t.Fatalf("record is both verified and probabilistic: %+v", record)
					}
					if int(record.Offset) > len(block) {
						t.Fatalf("record offset outside block: %+v", record)
					}
				}
				if !bestEffort && len(anomalies) != 0 {
					t.Fatalf("strict mode must not emit anomalies: %+v", anomalies)
				}
			}
		}
	})
}

func FuzzParseShortFormDirectoryEntries(f *testing.F) {
	f.Add([]byte{1, 0, 0, 0, 0, 32, 3, 0, 0, 'd', 'i', 'r', 2, 0, 0, 0, 33})
	f.Add([]byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 32})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, inlineData []byte) {
		inode := &Inode{
			ForkType:   ForkTypeInlineData,
			InlineData: inlineData,
		}
		for _, formatVersion := range []uint8{4, 5} {
			entries, err := parseShortFormDirectoryEntries(inode, formatVersion, 0)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if len(entry.Name) > maxDirectoryNameBytes {
					t.Fatalf("name longer than the format allows: %d", len(entry.Name))
				}
			}
			// The header is also parsed on its own by DirectoryParentInode.
			if _, err := parseShortFormDirectoryHeader(inlineData); err != nil {
				t.Fatalf("header rejected but entries parsed: %v", err)
			}
		}
	})
}

func FuzzParseExtentList(f *testing.F) {
	extent := encodeExtent(0, 6, 4, false)
	f.Add(extent[:], uint32(1), uint64(4))
	f.Add(extent[:], uint32(64), uint64(4))
	f.Add([]byte{}, uint32(0), uint64(0))

	f.Fuzz(func(t *testing.T, data []byte, numberOfExtents uint32, numberOfBlocks uint64) {
		// Bound the declared count so the fuzzer spends its time on parsing
		// rather than on allocating a huge slice from a random uint32.
		if numberOfExtents > 4096 {
			numberOfExtents = 4096
		}
		extents, err := parseExtentList(numberOfExtents, data)
		if err != nil {
			return
		}
		if len(extents) > 0 && numberOfExtents == 0 {
			t.Fatalf("extents produced from a zero count: %d", len(extents))
		}
		if len(extents) != int(numberOfExtents) {
			t.Fatalf("parsed %d extents from a declared count of %d", len(extents), numberOfExtents)
		}

		// findExtentForBlock binary searches, so it is only correct on a list
		// that is sorted and free of overlaps. Those are invariants of the
		// assembly path, and they have to hold for arbitrary on-disk bytes,
		// not just for the ones a healthy filesystem produces.
		extents = normalizeExtents(extents)
		filled := fillSparseExtents(extents, numberOfBlocks)

		previousEnd := uint64(0)
		for i, extent := range filled {
			if extent.LogicalBlockNumber < previousEnd {
				t.Fatalf("extent[%d] starts at logical block %d, inside the previous extent ending at %d",
					i, extent.LogicalBlockNumber, previousEnd)
			}
			previousEnd = extent.LogicalBlockNumber + uint64(extent.NumberOfBlocks)
		}

		// Every block the search is asked about must resolve consistently with
		// a plain scan of the same list.
		for _, probe := range []uint64{0, 1, numberOfBlocks, numberOfBlocks + 1} {
			found, _ := findExtentForBlock(filled, probe)
			var scanned *Extent
			for i := range filled {
				start := filled[i].LogicalBlockNumber
				if probe >= start && probe < start+uint64(filled[i].NumberOfBlocks) {
					scanned = &filled[i]
					break
				}
			}
			if (found == nil) != (scanned == nil) {
				t.Fatalf("block %d: binary search and linear scan disagree (%v vs %v)", probe, found, scanned)
			}
			if found != nil && scanned != nil && *found != *scanned {
				t.Fatalf("block %d: binary search found %+v, linear scan found %+v", probe, *found, *scanned)
			}
		}
	})
}

// FuzzParseInodeChunkRecord fuzzes the inode b-tree record decoder in both of
// its layouts.
//
// The invariant it pins is the one the enumeration depends on: whatever bytes
// come in, a slot is never reported as allocated unless it is backed by disk,
// and the derived counts stay inside the range a chunk can hold. Both matter
// because the decoded record decides which inode numbers the library claims
// exist.
func FuzzParseInodeChunkRecord(f *testing.F) {
	for _, seed := range [][fixtureInobtRecordSize]byte{
		classicInobtRecord(0, 0, 0),
		classicInobtRecord(64, 3, 0b111),
		sparseInobtRecord(128, 0x00f0, 48, 3, 0x07),
	} {
		f.Add(append([]byte(nil), seed[:]...))
	}
	f.Add(make([]byte, fixtureInobtRecordSize))
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, data []byte) {
		for _, sparse := range []bool{true, false} {
			chunk, ok := parseInodeChunkRecord(data, 0, sparse)
			if !ok {
				continue
			}

			if !sparse && chunk.HoleMask != 0 {
				t.Fatalf("classic decode produced a hole mask: 0x%04x", chunk.HoleMask)
			}
			if allocated := chunk.AllocatedCount(); allocated < 0 || allocated > inobtInodesPerChunk {
				t.Fatalf("allocated count %d is outside a chunk", allocated)
			}

			for slot := 0; slot < inobtInodesPerChunk; slot++ {
				if chunk.IsAllocated(slot) && chunk.IsHole(slot) {
					t.Fatalf("slot %d is reported as both allocated and unbacked", slot)
				}
				if chunk.IsFree(slot) && chunk.IsHole(slot) {
					t.Fatalf("slot %d is reported as both free and unbacked", slot)
				}
			}

			// Out-of-range slots must never look like real inodes.
			for _, slot := range []int{-1, inobtInodesPerChunk, inobtInodesPerChunk + 1} {
				if chunk.IsAllocated(slot) {
					t.Fatalf("slot %d is outside the chunk but reported as allocated", slot)
				}
			}

			// checkInodeChunkRecord must terminate and never panic; whether it
			// complains is the caller's business.
			_ = checkInodeChunkRecord(chunk)
		}
	})
}

// FuzzEnumerateAllocatedInodes fuzzes the whole enumeration path: the inode
// b-tree walk, the fallback chunk scan, the unlinked chains and the
// reconciliation that consumes them.
//
// These read from the volume rather than from one buffer, so their failure
// modes are unbounded reads and non-termination rather than a bad parse. The
// target asserts only that the calls return.
//
// The input is a patch — an offset and a run of bytes — applied to a pristine
// fixture, rather than a whole image. Go's fuzzing engine slows by orders of
// magnitude as the corpus entry grows, and a 32 KiB entry costs more time in
// the engine than in the code under test; a small patch reaches the same
// structures at a useful rate. Both bugs this target found were reached this
// way.
func FuzzEnumerateAllocatedInodes(f *testing.F) {
	pristine := newFixtureImage(5, 0)
	pristine.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "file", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeRegularFile},
		{name: "sub", inodeNumber: fixtureFirstInode + 1, fileType: DirEntryFileTypeDirectory},
	})
	pristine.writeInode(fixtureFirstInode, FileTypeRegularFile|0644, ForkTypeExtents, 16, 0)
	pristine.addShortFormDirectory(fixtureFirstInode+1, fixtureRootInode, nil)

	// The structures worth reaching: the superblock, the allocation group inode
	// header, and the inode b-tree root at block 5.
	f.Add(uint32(0), []byte{0x00})
	f.Add(uint32(88), []byte{0xff, 0xff, 0xff, 0xff})      // sb_agcount
	f.Add(uint32(1024+12), []byte{0x0f, 0xff, 0xff, 0xff}) // agi_length
	f.Add(uint32(1024+20), []byte{0x00, 0x00, 0x00, 0x00}) // agi_root
	f.Add(uint32(5*fixtureBlockSize), []byte("junk"))
	f.Add(uint32(5*fixtureBlockSize+56), []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff})

	f.Fuzz(func(t *testing.T, offset uint32, patch []byte) {
		disk := make([]byte, len(pristine.data))
		copy(disk, pristine.data)

		at := int(offset) % len(disk)
		copy(disk[at:], patch)

		volume, err := Open(&mockReaderAt{data: disk})
		if err != nil {
			return
		}
		defer volume.Close()

		ctx := context.Background()
		options := InodeEnumerationOptions{BestEffort: true, MaxInodes: 4096, VerifyFreeInodeBtree: true}
		if _, err := volume.EnumerateAllocatedInodes(ctx, options); err != nil {
			return
		}
		_, _, _ = volume.UnlinkedInodes(ctx)
		_, _ = volume.InodeCompletenessReport(ctx, InodeCompletenessOptions{
			Enumeration: options,
			MaxOrphans:  64,
		})
	})
}

func FuzzParseSuperblock(f *testing.F) {
	image := newFixtureImage(5, 0)
	f.Add(image.data[:superblockSize])
	f.Add(newFixtureImage(4, 0).data[:superblockSize])
	f.Add(make([]byte, superblockSize))

	f.Fuzz(func(t *testing.T, data []byte) {
		sb, err := parseSuperblock(data)
		if err != nil {
			return
		}
		if sb.BlockSize < minBlockSize || sb.BlockSize > maxBlockSize {
			t.Fatalf("accepted an out-of-range block size: %d", sb.BlockSize)
		}
		if sb.InodeSize < minInodeSize || sb.InodeSize > maxInodeSize {
			t.Fatalf("accepted an out-of-range inode size: %d", sb.InodeSize)
		}
		if sb.RelativeInodeNumberBits == 0 || sb.RelativeInodeNumberBits >= 32 {
			t.Fatalf("accepted unusable inode addressing: %d", sb.RelativeInodeNumberBits)
		}
		if sb.DirectoryBlockSize == 0 {
			t.Fatalf("accepted a zero directory block size")
		}
	})
}

func FuzzParseInode(f *testing.F) {
	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, []fixtureEntry{
		{name: "dir", inodeNumber: fixtureFirstInode, fileType: DirEntryFileTypeDirectory},
	})
	start := fixtureRootInode * fixtureInodeSize
	f.Add(image.data[start:start+fixtureInodeSize], uint32(fixtureBlockSize))
	f.Add(make([]byte, fixtureInodeSize), uint32(fixtureBlockSize))

	f.Fuzz(func(t *testing.T, data []byte, blockSize uint32) {
		if blockSize == 0 {
			blockSize = fixtureBlockSize
		}
		inode, err := parseInode(data, blockSize, inodeFeatures{})
		if err != nil {
			return
		}
		if inode.ForkType == ForkTypeInlineData && uint64(len(inode.InlineData)) != inode.Size {
			t.Fatalf("inline data length %d does not match size %d", len(inode.InlineData), inode.Size)
		}
		if int(inode.DataForkOffset)+int(inode.DataForkSize) > len(data) {
			t.Fatalf("data fork extends past the inode: offset=%d size=%d len=%d",
				inode.DataForkOffset, inode.DataForkSize, len(data))
		}
	})
}

func FuzzParseBlockDirectoryEntriesEnd(f *testing.F) {
	f.Add(make([]byte, 4096), 16)
	f.Add(make([]byte, 64), 64)

	f.Fuzz(func(t *testing.T, block []byte, headerSize int) {
		if headerSize < 0 || headerSize > len(block) {
			return
		}
		end, err := blockDirectoryEntriesEnd(block, headerSize)
		if err != nil {
			return
		}
		if end < headerSize || end > len(block) {
			t.Fatalf("entry region [%d, %d) outside block of %d bytes", headerSize, end, len(block))
		}
	})
}
