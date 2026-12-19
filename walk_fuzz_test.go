package libxfs

import (
	"context"
	"errors"
	"testing"
)

// Fuzz targets for the walk's account of what it left out.
//
// The parser targets in fuzz_test.go prove that hostile bytes fail gracefully.
// These prove what the walk built on those parsers promises: whatever the
// damage, it is delivered around, refused or reported, and never stepped over
// in silence. Both start from newSkipWalkFixture, which holds a directory of
// each on-disk shape the walk lists.

// Damage operations for FuzzWalkStrictNeverLosesEntries: a kind byte followed
// by a big-endian unit index.
const (
	walkFuzzOpSize           = 3
	walkFuzzMaxOps           = 4
	walkFuzzZeroBlock        = 0
	walkFuzzZeroSector       = 1
	walkFuzzZeroExtentRecord = 2
	walkFuzzOpKinds          = 3
)

// directoryExtentRecords returns the image offset of every extent record in
// the fixture's two extent-format directories, blockdir's first.
func directoryExtentRecords(fixture *skipWalkFixture) []uint64 {
	var offsets []uint64
	for _, directory := range []struct {
		inode   uint64
		records int
	}{
		{skipWalkBlockDir, 1},
		{skipWalkDataDir, len(fixture.dataDirBlocks)},
	} {
		forkOffset := directory.inode*fixtureInodeSize + uint64(fixture.image.inodeHeaderSize())
		for record := 0; record < directory.records; record++ {
			offsets = append(offsets, forkOffset+uint64(record)*extentRecordSize)
		}
	}
	return offsets
}

func walkFuzzZeroOp(kind byte, unit uint64) []byte {
	return []byte{kind, byte(unit >> 8), byte(unit)}
}

// namesAccountedFor is every path a walk delivered or reported as a further
// name of an inode it had already delivered.
func namesAccountedFor(recording walkRecording) map[string]bool {
	names := make(map[string]bool, len(recording.visits)+len(recording.skips))
	for _, path := range recording.visits {
		names[path] = true
	}
	for _, skip := range recording.skips {
		if skip.reason == SkipRevisit {
			names[skip.path] = true
		}
	}
	return names
}

// FuzzWalkStrictNeverLosesEntries checks the guarantee Strict exists for: a
// strict walk that returns nil has accounted for every name the undamaged tree
// holds.
//
// The input is up to four operations, each zeroing one aligned 4 KiB block,
// one 512-byte sector, or one extent record of a directory. Arbitrary bytes
// would make the oracle unsound: they can turn the tree into a different valid
// one with fewer names - a lower short-form count, an entry marked free - and a
// walk that lists that tree faithfully would be reported as losing entries. A
// zeroed unit cannot do that in this fixture. It either destroys something a
// reader has to refuse - a magic number, a whole inode, the framing between
// directory entries - or it lands where no name is stored. A zeroed extent
// record removes a mapping the directory cannot do without: its first block, a
// block its hash index names, or the index itself while a hole relies on it.
// A name can therefore only go missing through a path that steps over damage,
// which is the bug this target looks for.
//
// A zeroed sector or block never reaches an extent record without taking the
// inode's magic with it, so on those alone this target could not see a lost
// mapping. That is why a record is a unit of its own.
func FuzzWalkStrictNeverLosesEntries(f *testing.F) {
	pristine := newSkipWalkFixture(f, 5, 0)

	volume, err := Open(&mockReaderAt{data: pristine.image.data})
	if err != nil {
		f.Fatalf("the undamaged fixture would not open: %v", err)
	}
	reference := recordWalk(volume, WalkOptions{})
	volume.Close()
	if reference.err != nil || len(reference.anomalies) != 0 {
		f.Fatalf("the undamaged fixture walked with err %v and anomalies %+v", reference.err, reference.anomalies)
	}
	referenceNames := namesAccountedFor(reference)

	sectorsPerBlock := uint64(fixtureBlockSize / fixtureBasicBlock)
	f.Add([]byte{})
	f.Add(walkFuzzZeroOp(walkFuzzZeroBlock, pristine.blockDirBlock))
	f.Add(walkFuzzZeroOp(walkFuzzZeroBlock, pristine.dataDirBlocks[2]))
	f.Add(walkFuzzZeroOp(walkFuzzZeroSector, pristine.dataDirBlocks[0]*sectorsPerBlock))
	f.Add(walkFuzzZeroOp(walkFuzzZeroSector, skipWalkDataDir*fixtureInodeSize/fixtureBasicBlock))
	// blockdir's only record, then the one mapping datadir's second block.
	f.Add(walkFuzzZeroOp(walkFuzzZeroExtentRecord, 0))
	f.Add(walkFuzzZeroOp(walkFuzzZeroExtentRecord, 2))

	extentRecords := directoryExtentRecords(pristine)

	f.Fuzz(func(t *testing.T, ops []byte) {
		disk := append([]byte(nil), pristine.image.data...)
		for at := 0; at+walkFuzzOpSize <= len(ops) && at < walkFuzzMaxOps*walkFuzzOpSize; at += walkFuzzOpSize {
			unit := uint64(ops[at+1])<<8 | uint64(ops[at+2])
			var start, unitSize uint64
			switch ops[at] % walkFuzzOpKinds {
			case walkFuzzZeroBlock:
				unitSize = fixtureBlockSize
				start = unit % (uint64(len(disk)) / unitSize) * unitSize
			case walkFuzzZeroSector:
				unitSize = fixtureBasicBlock
				start = unit % (uint64(len(disk)) / unitSize) * unitSize
			case walkFuzzZeroExtentRecord:
				unitSize = extentRecordSize
				start = extentRecords[unit%uint64(len(extentRecords))]
			}
			clear(disk[start : start+unitSize])
		}

		volume, err := Open(&mockReaderAt{data: disk})
		if err != nil {
			return
		}
		defer volume.Close()

		strict := recordWalk(volume, WalkOptions{Strict: true})
		if strict.err != nil {
			return
		}
		got := namesAccountedFor(strict)
		for name := range referenceNames {
			if !got[name] {
				t.Fatalf("a strict walk returned nil without accounting for %s; it delivered %q and reported %q",
					name, strict.visits, skipStrings(strict.skips))
			}
		}
	})
}

// FuzzWalkSkipsAgreeWithStrict checks that the three accounts a walk gives of
// one image agree with each other whatever bytes it is fed: Strict refuses
// exactly what a lenient walk reports as a failure, every failure OnSkip hears
// of is also an anomaly, and an error from OnSkip ends the walk as itself.
//
// Unlike FuzzWalkStrictNeverLosesEntries it patches arbitrary bytes. That is
// sound here because nothing is compared with the undamaged tree.
func FuzzWalkSkipsAgreeWithStrict(f *testing.F) {
	pristine := newSkipWalkFixture(f, 5, 0)
	blockSize := uint64(fixtureBlockSize)

	f.Add(uint32(0), []byte{}, uint8(0))
	f.Add(uint32(skipWalkDataDir*fixtureInodeSize), []byte("XX"), uint8(0))
	f.Add(uint32(pristine.dataDirBlocks[2]*blockSize), []byte("JUNK"), uint8(1))
	f.Add(uint32(pristine.blockDirBlock*blockSize), make([]byte, fixtureBlockSize), uint8(2))

	f.Fuzz(func(t *testing.T, offset uint32, patch []byte, stopAt uint8) {
		disk := append([]byte(nil), pristine.image.data...)
		copy(disk[int(offset)%len(disk):], patch)

		volume, err := Open(&mockReaderAt{data: disk})
		if err != nil {
			return
		}
		defer volume.Close()

		lenient := recordWalk(volume, WalkOptions{})
		if lenient.err != nil {
			t.Fatalf("a lenient walk failed: %v", lenient.err)
		}

		var failures []skipRecord
		for _, skip := range lenient.skips {
			switch skip.reason {
			case SkipInodeUnreadable, SkipReadError:
				if skip.err == nil {
					t.Fatalf("%s carried no error", skip)
				}
				failures = append(failures, skip)
			case SkipRevisit:
				if skip.err != nil {
					t.Fatalf("%s carried an error: %v", skip, skip.err)
				}
			default:
				// No cap is set, so SkipEntryLimit is as wrong here as an
				// unknown reason.
				t.Fatalf("%s: unexpected reason", skip)
			}
		}

		if len(lenient.anomalies) != len(failures) {
			t.Fatalf("OnSkip heard of %q but the walk recorded %+v", skipStrings(failures), lenient.anomalies)
		}
		for i, failure := range failures {
			wantCode := WalkAnomalyDirectoryListFailed
			if failure.reason == SkipInodeUnreadable {
				wantCode = WalkAnomalyInodeOpenFailed
			}
			anomaly := lenient.anomalies[i]
			if anomaly.Code != wantCode || anomaly.Path != failure.path || anomaly.Inode != failure.inode {
				t.Fatalf("OnSkip heard of %s but anomaly %d is %+v", failure, i, anomaly)
			}
		}

		strict := recordWalk(volume, WalkOptions{Strict: true})
		if len(failures) == 0 {
			if strict.err != nil {
				t.Fatalf("a strict walk failed with %v where a lenient one reported nothing", strict.err)
			}
			assertSameStrings(t, "strict and lenient deliveries", strict.visits, lenient.visits)
			assertSameStrings(t, "strict and lenient skips", skipStrings(strict.skips), skipStrings(lenient.skips))
		} else {
			first := failures[0]
			if strict.err == nil || strict.err.Error() != first.path+": "+first.err.Error() {
				t.Fatalf("strict err = %v, want the first failure, %s: %v", strict.err, first.path, first.err)
			}
		}

		if len(lenient.skips) == 0 {
			return
		}
		stopCall := int(stopAt)%len(lenient.skips) + 1
		sentinel := errors.New("the caller has seen enough")
		calls, visitsAfterStop := 0, 0
		_, err = volume.WalkWithOptions(context.Background(), fixtureRootInode, WalkOptions{
			OnSkip: func(string, DirectoryEntry, SkipReason, error) error {
				calls++
				if calls == stopCall {
					return sentinel
				}
				return nil
			},
		}, func(string, uint64, DirectoryEntry) error {
			if calls >= stopCall {
				visitsAfterStop++
			}
			return nil
		})
		if err != sentinel || calls != stopCall || visitsAfterStop != 0 {
			t.Fatalf("stopping at OnSkip call %d: err = %v after %d calls and %d later visits",
				stopCall, err, calls, visitsAfterStop)
		}
	})
}
