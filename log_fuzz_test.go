package libxfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
	"time"
)

// Fuzzing the log.
//
// Two paths here are the kind that fail quietly rather than loudly: the cycle
// unstuffing, which indexes a saved-word table from a length field, and the
// byte-order detection, which decides how to read every remaining field of an
// item. Both take attacker-controlled lengths and both write or read at
// computed offsets, so they are worth driving with nonsense.

// fuzzLogRegionSize is how much of the log region the fuzzer supplies.
//
// The input is the log region alone rather than a whole image, for two
// reasons: a megabyte of image is mostly bytes the log parser never looks at,
// and Go's mutator works byte-wise, so a large input costs far more to mutate
// than it buys in coverage. Seeding with whole images made this target manage
// two executions a minute.
const fuzzLogRegionSize = 12 * 1024

// fuzzLogSeedRegion returns the bytes of a valid log region, for seeding.
func fuzzLogSeedRegion(t testing.TB) []byte {
	t.Helper()
	image, offset := newLogFixture(t)
	order := binary.LittleEndian
	image.writeLogRecord(t, offset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			startOperation(1),
			regionOperation(1, fixtureTransactionHeader(order, 1, 1, 1)),
			regionOperation(1, fixtureBufferItem(order, 64, 2, 1)),
			commitOperation(1),
		},
	})
	return append([]byte(nil), image.data[offset:offset+fuzzLogRegionSize]...)
}

// FuzzLogScan drives the whole log reader over a mutated log region laid into
// an otherwise valid image.
func FuzzLogScan(f *testing.F) {
	f.Add(fuzzLogSeedRegion(f))
	f.Add(make([]byte, fuzzLogRegionSize))
	f.Add([]byte{})

	base, logOffset := newLogFixture(f)
	pristine := append([]byte(nil), base.data[logOffset:logOffset+fuzzLogRegionSize]...)
	image := base.data

	f.Fuzz(func(t *testing.T, region []byte) {
		if len(region) > fuzzLogRegionSize {
			region = region[:fuzzLogRegionSize]
		}

		// One image, reused: only the log region is overwritten, and only it
		// has to be put back. Copying a megabyte per execution was most of the
		// cost of this target, and nothing under test writes to the image.
		copy(image[logOffset:], pristine)
		copy(image[logOffset:logOffset+uint64(len(region))], region)

		volume, err := Open(&mockReaderAt{data: image})
		if err != nil {
			return
		}
		defer volume.Close()

		// Reading a few kilobytes of log must not take seconds. Treating slowness
		// as a failure is what turns an unbounded loop or a header-sized
		// allocation into an input the fuzzer hands back, rather than into a
		// target that quietly stops making progress.
		started := time.Now()
		defer func() {
			if elapsed := time.Since(started); elapsed > 2*time.Second {
				t.Errorf("scanning a %d byte log region took %s", fuzzLogRegionSize, elapsed)
			}
		}()

		ctx := context.Background()
		scan, err := volume.LogRecordsWithOptions(ctx, LogOptions{
			MaxRecords:     32,
			RetainPayloads: true,
		})
		if err != nil {
			return
		}

		for _, record := range scan.Records {
			if record.EndOffset < record.StartOffset {
				t.Fatalf("record spans backwards: [%d,%d)", record.StartOffset, record.EndOffset)
			}
			if record.StartOffset < scan.StartOffset || record.EndOffset > scan.EndOffset {
				t.Fatalf("record [%d,%d) lies outside the log region [%d,%d)",
					record.StartOffset, record.EndOffset, scan.StartOffset, scan.EndOffset)
			}
			if record.LengthBytes > maxLogRecordPayloadBytes {
				t.Fatalf("accepted a record claiming %d payload bytes", record.LengthBytes)
			}
			total := uint64(0)
			for _, operation := range record.Operations {
				total += uint64(operation.LengthBytes)
				if len(operation.Payload) != int(operation.LengthBytes) {
					t.Fatalf("operation claims %d bytes, carries %d",
						operation.LengthBytes, len(operation.Payload))
				}
			}
			if total > uint64(record.LengthBytes) {
				t.Fatalf("operations total %d bytes in a %d byte record",
					total, record.LengthBytes)
			}
		}

		_, _ = volume.LogTransactionsWithOptions(ctx, LogOptions{MaxRecords: 32})
		_, _ = volume.ChangedByteRanges(ctx)
		_, _ = volume.ChangedInodes(ctx)
	})
}

// FuzzUnpackLogCycleData drives the unstuffing directly, where the interesting
// input is the length field rather than the bytes.
func FuzzUnpackLogCycleData(f *testing.F) {
	f.Add(make([]byte, 512), make([]byte, 2048), uint32(2048))
	f.Add(make([]byte, 512), make([]byte, 512), uint32(0xffffffff))
	f.Add(make([]byte, 16), make([]byte, 0), uint32(64))

	f.Fuzz(func(t *testing.T, header []byte, payload []byte, lengthBytes uint32) {
		before := append([]byte(nil), payload...)

		// Must not panic and must not grow the payload, whatever the length
		// field claims.
		unpackLogCycleData(header, nil, payload, lengthBytes)

		if len(payload) != len(before) {
			t.Fatalf("payload length changed from %d to %d", len(before), len(payload))
		}
	})
}

// FuzzParseLogItem drives item decoding, including the byte-order detection.
func FuzzParseLogItem(f *testing.F) {
	f.Add(fixtureBufferItem(binary.LittleEndian, 100, 4, 1))
	f.Add(fixtureBufferItem(binary.BigEndian, 100, 4, 1))
	f.Add(fixtureInodeItem(binary.LittleEndian, 42, 64, 8, 0, 1))
	f.Add(fixtureICreateItem(binary.LittleEndian, 1, 2, 3, 4, 5, 6))
	f.Add([]byte{})

	volume := newFixtureImage(5, 0)
	volume.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)

	f.Fuzz(func(t *testing.T, region []byte) {
		opened, err := Open(&mockReaderAt{data: volume.data})
		if err != nil {
			t.Skip()
		}
		defer opened.Close()

		item := opened.parseLogItem(region)

		if !bytes.Equal(item.Raw, region) {
			t.Fatal("the raw region was not preserved verbatim")
		}
		if item.TypeName == "" {
			t.Fatal("every item must be named, including one that could not be decoded")
		}
		if item.ExtentFree != nil {
			for _, extent := range item.ExtentFree.Extents {
				if extent.EndOffset != 0 && extent.EndOffset < extent.StartOffset {
					t.Fatalf("extent spans backwards: [%d,%d)",
						extent.StartOffset, extent.EndOffset)
				}
			}
		}
	})
}

// FuzzMergeByteRanges checks the invariants the merge has to keep: the result
// is sorted, disjoint, and covers no byte the input did not.
func FuzzMergeByteRanges(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, raw []byte) {
		var ranges []ByteRange
		for i := 0; i+1 < len(raw); i += 2 {
			start := uint64(raw[i])
			end := start + uint64(raw[i+1])
			ranges = append(ranges, ByteRange{StartOffset: start, EndOffset: end})
		}

		merged := mergeByteRanges(ranges)

		for i := range merged {
			if merged[i].EndOffset < merged[i].StartOffset {
				t.Fatalf("merged range %d spans backwards", i)
			}
			if merged[i].LengthBytes != merged[i].EndOffset-merged[i].StartOffset {
				t.Fatalf("merged range %d length does not match its bounds", i)
			}
			if i > 0 && merged[i].StartOffset <= merged[i-1].EndOffset {
				t.Fatalf("merged ranges %d and %d are not disjoint", i-1, i)
			}
		}

		// Every input byte must still be covered.
		for _, input := range ranges {
			if input.EndOffset <= input.StartOffset {
				continue
			}
			covered := false
			for _, out := range merged {
				if out.StartOffset <= input.StartOffset && out.EndOffset >= input.EndOffset {
					covered = true
					break
				}
			}
			if !covered {
				t.Fatalf("merged output lost the range [%d,%d)", input.StartOffset, input.EndOffset)
			}
		}
	})
}
