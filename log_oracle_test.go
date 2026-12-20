package libxfs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Corpus-backed checks on the log, the volume UUID and inode generations.
//
// Nothing here derives a fact with libxfs. Every expectation comes from xfs_db
// or xfs_logprint reading the same image, which are separate implementations of
// the same format, so agreement is evidence rather than this package agreeing
// with its own fixtures.
//
// Build the corpus with tools/corpus/mkcorpus.sh and its oracles with
// tools/corpus/mkoracle.sh, then point LIBXFS_CORPUS at the result.

// oracleStringField reads a textual field out of an xfs_db "p" dump, such as
// "uuid = 4f1b...". parseOracleSuperblock keeps only numbers, and a UUID is
// neither a number nor safe to treat as one.
func oracleStringField(path, key string) (string, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(data), "\n") {
		name, raw, found := strings.Cut(line, "=")
		if !found || strings.TrimSpace(name) != key {
			continue
		}
		value := strings.TrimSpace(raw)
		if value == "" {
			return "", false
		}
		return value, true
	}
	return "", false
}

// TestCorpusSuperblockUUIDMatchesOracle checks the identity field against
// xfs_db's reading of the same superblock.
func TestCorpusSuperblockUUIDMatchesOracle(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			want, ok := oracleStringField(filepath.Join(testCase.Dir, "sb.txt"), "uuid")
			if !ok {
				t.Skip("the oracle recorded no uuid for this image")
			}

			volume, err := OpenVolumeFromPath(testCase.ImagePath)
			if err != nil {
				t.Fatalf("OpenVolumeFromPath failed: %v", err)
			}
			defer volume.Close()

			got := volume.Superblock().UUIDString()
			if !strings.EqualFold(got, want) {
				t.Errorf("UUID = %q, xfs_db says %q", got, want)
			}

			// meta_uuid is v5 only. Where the oracle has it, the UUID metadata
			// headers actually carry must agree.
			metaWant, hasMeta := oracleStringField(filepath.Join(testCase.Dir, "sb.txt"), "meta_uuid")
			if !hasMeta {
				return
			}
			superblock := volume.Superblock()
			expected := want
			if superblock.HasMetaUUID() {
				expected = metaWant
			}
			if got := superblock.MetadataUUIDString(); !strings.EqualFold(got, expected) {
				t.Errorf("MetadataUUID = %q, want %q", got, expected)
			}
		})
	}
}

// TestCorpusLogGeometryMatchesOracle checks where the library thinks the log is
// against where xfs_db says it is.
func TestCorpusLogGeometryMatchesOracle(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			values, err := parseOracleSuperblock(filepath.Join(testCase.Dir, "sb.txt"))
			if err != nil {
				t.Skipf("no superblock oracle: %v", err)
			}

			wantStart, hasStart := values["logstart"]
			wantBlocks, hasBlocks := values["logblocks"]
			if !hasStart || !hasBlocks {
				t.Skip("the oracle recorded no log geometry for this image")
			}

			volume, err := OpenVolumeFromPath(testCase.ImagePath)
			if err != nil {
				t.Fatalf("OpenVolumeFromPath failed: %v", err)
			}
			defer volume.Close()

			superblock := volume.Superblock()
			if superblock.JournalBlockNumber != wantStart {
				t.Errorf("sb_logstart = %d, xfs_db says %d",
					superblock.JournalBlockNumber, wantStart)
			}
			if uint64(superblock.JournalBlockCount) != wantBlocks {
				t.Errorf("sb_logblocks = %d, xfs_db says %d",
					superblock.JournalBlockCount, wantBlocks)
			}
			if superblock.HasInternalLog() != (wantStart != 0 && wantBlocks != 0) {
				t.Errorf("HasInternalLog = %v for logstart=%d logblocks=%d",
					superblock.HasInternalLog(), wantStart, wantBlocks)
			}
		})
	}
}

// logprintLSN matches the "cycle: N	version: M	lsn: A,B" line xfs_logprint
// writes for each record header.
//
// Both halves are decimal: xfs_logprint prints them with %d, and prints the hex
// form only in its "LOG REC AT LSN cycle N block M (0x..., 0x...)" line, where
// it is parenthesised and prefixed. Reading them as hex costs nothing on the
// small numbers and silently moves the large ones, so block 58 becomes 88 and
// block 101 becomes 257 - values that look like plausible log blocks and are
// simply not the ones the oracle named. The prefix is still accepted so that a
// future xfsprogs switching to hex fails to match nothing rather than matching
// wrongly.
var logprintLSN = regexp.MustCompile(`lsn:\s*(0x[0-9a-fA-F]+|[0-9]+)\s*,\s*(0x[0-9a-fA-F]+|[0-9]+)`)

// oracleLogLSNs reads the record sequence numbers out of xfs_logprint output.
func oracleLogLSNs(path string) ([]LSN, bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}

	var found []LSN
	for _, line := range strings.Split(string(data), "\n") {
		match := logprintLSN.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		cycle, cycleErr := strconv.ParseUint(match[1], 0, 32)
		block, blockErr := strconv.ParseUint(match[2], 0, 32)
		if cycleErr != nil || blockErr != nil {
			continue
		}
		found = append(found, LSN{Cycle: uint32(cycle), Block: uint32(block)})
	}
	return found, true
}

// TestCorpusLogRecordsMatchOracle compares the records this package finds
// against the ones xfs_logprint reports for the same image.
//
// It checks that every record xfs_logprint saw was also found. The reverse does
// not hold and should not: xfs_logprint stops at the head of the live log,
// while this package scans the whole region and so also returns records left
// behind by an earlier trip around it.
func TestCorpusLogRecordsMatchOracle(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			headers := filepath.Join(testCase.Dir, "logprint-headers.txt")
			if _, err := os.Stat(filepath.Join(testCase.Dir, "logprint.missing")); err == nil {
				t.Skip("xfs_logprint could not read this log")
			}

			wantLSNs, ok := oracleLogLSNs(headers)
			if !ok {
				t.Skip("no log oracle for this image")
			}
			if len(wantLSNs) == 0 {
				t.Skip("the oracle found no log records in this image")
			}

			volume, err := OpenVolumeFromPath(testCase.ImagePath)
			if err != nil {
				t.Fatalf("OpenVolumeFromPath failed: %v", err)
			}
			defer volume.Close()

			records, err := volume.LogRecords(context.Background())
			if errors.Is(err, ErrLogNotPresent) {
				t.Fatalf("xfs_logprint read a log this package says is not present")
			}
			if err != nil {
				t.Fatalf("LogRecords failed: %v", err)
			}

			got := make(map[uint64]bool, len(records))
			for _, record := range records {
				got[record.LSN.Packed()] = true
			}

			missing := 0
			for _, want := range wantLSNs {
				if !got[want.Packed()] {
					missing++
					if missing <= 5 {
						t.Errorf("xfs_logprint reports record %s, which was not found", want)
					}
				}
			}
			if missing > 5 {
				t.Errorf("%d records xfs_logprint reports were not found in total", missing)
			}

			// Every checksum the format defines must also verify. A v5 image
			// whose log records fail their own CRC means the framing was read
			// wrongly, since the checksum covers the bytes as written.
			for _, record := range records {
				if record.ChecksumChecked && !record.ChecksumValid {
					t.Errorf("record %s failed its checksum on an intact image", record.LSN)
				}
			}
		})
	}
}

// TestCorpusLogTransactionsDecode checks that the reassembly survives a real
// log, and that the items it recovers name places inside the volume.
func TestCorpusLogTransactionsDecode(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			volume, err := OpenVolumeFromPath(testCase.ImagePath)
			if err != nil {
				t.Fatalf("OpenVolumeFromPath failed: %v", err)
			}
			defer volume.Close()

			transactions, err := volume.LogTransactions(context.Background())
			if errors.Is(err, ErrLogNotPresent) {
				t.Skip("this image has no internal log")
			}
			if err != nil {
				t.Fatalf("LogTransactions failed: %v", err)
			}
			if len(transactions) == 0 {
				t.Skip("this image's log holds no transactions")
			}

			capacity := uint64(testCase.BlockSize) * volume.Superblock().NumberOfBlocks
			items := 0

			for _, transaction := range transactions {
				for _, item := range transaction.Items {
					items++
					if item.Buffer != nil && item.Buffer.EndOffset > capacity {
						t.Errorf("transaction %#x names a buffer at %d..%d, past the %d byte volume",
							transaction.TransactionID, item.Buffer.StartOffset,
							item.Buffer.EndOffset, capacity)
					}
					if item.Inode != nil && item.Inode.EndOffset > capacity {
						t.Errorf("transaction %#x names an inode buffer at %d..%d, past the volume",
							transaction.TransactionID, item.Inode.StartOffset, item.Inode.EndOffset)
					}
				}
			}

			if items == 0 {
				t.Error("no items were recovered from any transaction, so the reassembly " +
					"produced only empty transactions")
			}

			ranges, err := volume.ChangedByteRanges(context.Background())
			if err != nil {
				t.Fatalf("ChangedByteRanges failed: %v", err)
			}
			for i := range ranges {
				if i > 0 && ranges[i].StartOffset <= ranges[i-1].EndOffset {
					t.Fatalf("changed ranges %d and %d are not disjoint", i-1, i)
				}
				if ranges[i].EndOffset > capacity {
					t.Errorf("changed range %d..%d lies past the end of the volume",
						ranges[i].StartOffset, ranges[i].EndOffset)
				}
			}
		})
	}
}

// TestOracleInodeGenerationsReadsXfsDbDump checks the reader for the core.gen
// lines mkoracle.sh writes into dirinfo.txt.
//
// It runs without a corpus because a reader that matches nothing turns
// TestCorpusInodeGenerationMatchesOracle into a pass that compared nothing. The
// dump is xfs_db's own output, copied from the sf corpus image: it prints
// "core.gen = N" with spaces around the equals sign.
func TestOracleInodeGenerationsReadsXfsDbDump(t *testing.T) {
	dump := "## ino 128 path /\n" +
		"core.format = 1 (local)\n" +
		"core.size = 34\n" +
		"core.mode = 040755\n" +
		"core.forkoff = 0\n" +
		"core.gen = 0\n" +
		"## ino 131 path /alpha\n" +
		"core.format = 1 (local)\n" +
		"core.size = 33\n" +
		"core.forkoff = 24\n" +
		"core.gen = 2222759593\n"

	path := filepath.Join(t.TempDir(), "dirinfo.txt")
	if err := os.WriteFile(path, []byte(dump), 0o644); err != nil {
		t.Fatalf("writing the dump: %v", err)
	}

	got, err := oracleInodeGenerations(path)
	if err != nil {
		t.Fatalf("oracleInodeGenerations failed: %v", err)
	}
	want := map[uint64]uint32{128: 0, 131: 2222759593}
	if len(got) != len(want) {
		t.Fatalf("parsed %d generations (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for inodeNumber, wantGeneration := range want {
		if gotGeneration, ok := got[inodeNumber]; !ok || gotGeneration != wantGeneration {
			t.Errorf("inode %d: generation = %d (present %v), want %d",
				inodeNumber, gotGeneration, ok, wantGeneration)
		}
	}
}

// TestOracleInodeGenerationsRejectsIncompleteDumps pins the other half: a dump
// the reader cannot account for in full is an error, never a shorter map that
// the corpus check would then compare as if it were complete.
func TestOracleInodeGenerationsRejectsIncompleteDumps(t *testing.T) {
	cases := []struct {
		name string
		dump string
	}{
		{
			name: "inode block without core.gen",
			dump: "## ino 128 path /\ncore.gen = 0\n## ino 131 path /alpha\ncore.size = 33\n",
		},
		{
			name: "core.gen wider than di_gen",
			dump: "## ino 128 path /\ncore.gen = 4294967296\n",
		},
		{
			name: "unreadable inode marker",
			dump: "## ino root path /\ncore.gen = 0\n",
		},
		{
			name: "core.gen before any marker",
			dump: "core.gen = 0\n## ino 128 path /\ncore.gen = 0\n",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "dirinfo.txt")
			if err := os.WriteFile(path, []byte(testCase.dump), 0o644); err != nil {
				t.Fatalf("writing the dump: %v", err)
			}
			if got, err := oracleInodeGenerations(path); err == nil {
				t.Fatalf("oracleInodeGenerations returned %v and no error", got)
			}
		})
	}
}

// oracleInodeGenerations reads core.gen out of the dirinfo dump, keyed by inode
// number.
//
// mkoracle.sh asks xfs_db for core.gen in every inode it dumps, so an inode
// block without one means the dump or this reader has drifted. That is an error
// rather than a smaller map: a reader that quietly matched nothing once let the
// corpus check pass for two releases without comparing a single generation.
func oracleInodeGenerations(path string) (map[uint64]uint32, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	generations := map[uint64]uint32{}
	var current uint64
	inBlock := false

	requireGeneration := func() error {
		if _, found := generations[current]; inBlock && !found {
			return fmt.Errorf("%s: inode %d has no core.gen line", path, current)
		}
		return nil
	}

	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimRight(line, "\r")

		if strings.HasPrefix(line, "## ino ") {
			if err := requireGeneration(); err != nil {
				return nil, err
			}
			number, _, _ := strings.Cut(strings.TrimPrefix(line, "## ino "), " path ")
			parsed, err := strconv.ParseUint(strings.TrimSpace(number), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("%s: bad marker %q", path, line)
			}
			current, inBlock = parsed, true
			continue
		}

		// xfs_db prints "core.gen = 2222759593": the name and the value are
		// separate words, so the line is split at its "=", as
		// parseOracleSuperblock does.
		name, raw, found := strings.Cut(line, "=")
		if !found || strings.TrimSpace(name) != "core.gen" {
			continue
		}
		if !inBlock {
			return nil, fmt.Errorf("%s: core.gen before any inode marker", path)
		}
		parsed, err := strconv.ParseUint(strings.TrimSpace(raw), 10, 32)
		if err != nil {
			return nil, fmt.Errorf("%s: inode %d: bad core.gen %q", path, current, strings.TrimSpace(raw))
		}
		generations[current] = uint32(parsed)
	}
	if err := requireGeneration(); err != nil {
		return nil, err
	}
	return generations, nil
}

// TestCorpusInodeGenerationMatchesOracle checks di_gen against xfs_db, which is
// the only independent reading of it available.
func TestCorpusInodeGenerationMatchesOracle(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			want, err := oracleInodeGenerations(filepath.Join(testCase.Dir, "dirinfo.txt"))
			if err != nil {
				t.Fatalf("reading the oracle's generations: %v", err)
			}
			// mkoracle.sh dumps the root of every image, so there is always
			// at least one generation to compare.
			if len(want) == 0 {
				t.Fatal("dirinfo.txt holds no inode blocks")
			}

			volume, err := OpenVolumeFromPath(testCase.ImagePath)
			if err != nil {
				t.Fatalf("OpenVolumeFromPath failed: %v", err)
			}
			defer volume.Close()

			checked := 0
			for inodeNumber, wantGeneration := range want {
				inode, err := volume.OpenInode(inodeNumber)
				if err != nil {
					t.Errorf("OpenInode(%d) failed: %v", inodeNumber, err)
					continue
				}
				checked++
				if inode.Generation != wantGeneration {
					t.Errorf("inode %d generation = %d, xfs_db says %d",
						inodeNumber, inode.Generation, wantGeneration)
				}
			}
			if checked == 0 {
				t.Error("no inode generations were compared")
			}
		})
	}
}

// TestCorpusDataRunsMatchForensicReport is the acceptance criterion on real
// images: the bulk-walk path and the report path must agree everywhere,
// including on the multi-allocation-group cases where the block packing
// actually matters.
func TestCorpusDataRunsMatchForensicReport(t *testing.T) {
	for _, testCase := range loadCorpus(t) {
		t.Run(testCase.Name, func(t *testing.T) {
			volume, err := OpenVolumeFromPath(testCase.ImagePath)
			if err != nil {
				t.Fatalf("OpenVolumeFromPath failed: %v", err)
			}
			defer volume.Close()

			ctx := context.Background()
			capacity := testCase.BlockSize * volume.Superblock().NumberOfBlocks
			compared := 0

			for path, inodeNumber := range testCase.NcheckPaths {
				runs, err := volume.DataRuns(ctx, inodeNumber)
				if err != nil {
					continue
				}
				report, err := volume.InodeForensicReport(inodeNumber)
				if err != nil {
					continue
				}
				compared++

				if len(runs) != len(report.Fragments) {
					t.Fatalf("%s: DataRuns gave %d ranges, the report gave %d",
						path, len(runs), len(report.Fragments))
				}
				for i := range runs {
					if runs[i] != report.Fragments[i] {
						t.Fatalf("%s: range %d differs\n runs   = %+v\n report = %+v",
							path, i, runs[i], report.Fragments[i])
					}
					// A resolved offset must land inside the volume. This is
					// what the allocation group unpacking exists to get right,
					// and a naive conversion overshoots on every group but the
					// first.
					if runs[i].EndOffset > capacity {
						t.Errorf("%s: range %d spans %d..%d, past the %d byte volume",
							path, i, runs[i].StartOffset, runs[i].EndOffset, capacity)
					}
				}
			}

			if compared == 0 {
				t.Skip("no inodes from this case could be compared")
			}
		})
	}
}
