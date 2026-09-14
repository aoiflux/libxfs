package libxfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"testing"
)

func TestLogRegionRejectsExternalLog(t *testing.T) {
	image := newFixtureImage(5, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)
	// sb_logstart of zero means the log is on another device.
	binary.BigEndian.PutUint64(image.data[48:56], 0)

	volume := image.open(t)
	defer volume.Close()

	_, err := volume.LogRecords(context.Background())
	if !errors.Is(err, ErrLogNotPresent) {
		t.Fatalf("err = %v, want ErrLogNotPresent", err)
	}
}

func TestLogRefusesUnknownLogFeature(t *testing.T) {
	image, _ := newLogFixture(t)
	image.setLogFeaturesIncompat(1 << 7)

	volume := image.open(t)
	defer volume.Close()

	_, err := volume.LogRecords(context.Background())
	if !errors.Is(err, ErrUnsupportedFeatureFlag) {
		t.Fatalf("err = %v, want ErrUnsupportedFeatureFlag", err)
	}
}

func TestLogRecordsFindsAndOrdersRecords(t *testing.T) {
	image, logOffset := newLogFixture(t)

	// Written in the order they sit on disk, but with cycles that put the
	// second one first: this is what a wrapped log looks like.
	next := image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 4, lsnBlock: 10, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 0x11, clientID: fixtureClientTransaction, payload: []byte("second")},
		},
	})
	image.writeLogRecord(t, next, fixtureLogRecord{
		cycle: 3, lsnBlock: 20, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 0x22, clientID: fixtureClientTransaction, payload: []byte("first")},
		},
	})

	volume := image.open(t)
	defer volume.Close()

	records, err := volume.LogRecords(context.Background())
	if err != nil {
		t.Fatalf("LogRecords failed: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("found %d records, want 2", len(records))
	}

	// Ordered by log sequence number, which is the order they were written in,
	// not the order they lie in.
	if records[0].LSN.Cycle != 3 || records[0].LSN.Block != 20 {
		t.Errorf("first record LSN = %s, want 3:20", records[0].LSN)
	}
	if records[1].LSN.Cycle != 4 || records[1].LSN.Block != 10 {
		t.Errorf("second record LSN = %s, want 4:10", records[1].LSN)
	}
	if records[0].StartOffset <= records[1].StartOffset {
		t.Error("the test did not exercise a wrap: the LSN order matches the disk order")
	}
	for i, record := range records {
		if record.OperationCount != 1 {
			t.Errorf("record %d operation count = %d, want 1", i, record.OperationCount)
		}
		if len(record.Operations) != 1 {
			t.Errorf("record %d decoded %d operations, want 1", i, len(record.Operations))
		}
	}
}

// TestLogRecordCycleDataIsUnpacked is the check that matters most in this whole
// subsystem. XFS overwrites the first four bytes of every basic block of a
// record's payload with the cycle number; a reader that does not put the
// originals back decodes the second and later operation headers as garbage.
func TestLogRecordCycleDataIsUnpacked(t *testing.T) {
	image, logOffset := newLogFixture(t)

	// Three operations, sized so that operation headers land at the start of
	// the second and third basic blocks, exactly where the stuffing bites.
	// 12 + 500 = 512, so the next header begins at offset 512.
	first := bytes.Repeat([]byte{0xa1}, 500)
	second := bytes.Repeat([]byte{0xb2}, 500)
	third := []byte("tail")

	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 7, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 0xaaaa1111, clientID: fixtureClientTransaction, payload: first},
			{transactionID: 0xbbbb2222, clientID: fixtureClientTransaction, payload: second},
			{transactionID: 0xcccc3333, clientID: fixtureClientTransaction, payload: third},
		},
	})

	volume := image.open(t)
	defer volume.Close()

	scan, err := volume.LogRecordsWithOptions(context.Background(), LogOptions{RetainPayloads: true})
	if err != nil {
		t.Fatalf("LogRecordsWithOptions failed: %v", err)
	}
	if len(scan.Records) != 1 {
		t.Fatalf("found %d records, want 1", len(scan.Records))
	}

	operations := scan.Records[0].Operations
	if len(operations) != 3 {
		t.Fatalf("decoded %d operations, want 3: the cycle data was not put back", len(operations))
	}

	wantIDs := []uint32{0xaaaa1111, 0xbbbb2222, 0xcccc3333}
	for i, want := range wantIDs {
		if operations[i].TransactionID != want {
			t.Errorf("operation %d transaction id = %#x, want %#x",
				i, operations[i].TransactionID, want)
		}
	}

	// The payload bytes must also come back whole, including the first four of
	// each block, which is where the cycle number was written over them.
	if !bytes.Equal(operations[0].Payload, first) {
		t.Error("the first operation's payload did not survive unstuffing")
	}
	if !bytes.Equal(operations[1].Payload, second) {
		t.Error("the second operation's payload did not survive unstuffing")
	}
}

func TestLogRecordChecksumIsVerified(t *testing.T) {
	image, logOffset := newLogFixture(t)

	next := image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 1, clientID: fixtureClientTransaction, payload: []byte("intact")},
		},
	})
	// A record whose payload was altered after the checksum was computed, which
	// is what a torn write leaves behind. Byte 20 is inside the region payload,
	// past the operation header, so the framing still parses.
	image.writeLogRecord(t, next, fixtureLogRecord{
		cycle: 1, lsnBlock: 2, corruptPayloadByte: 20,
		operations: []fixtureLogOperation{
			{transactionID: 2, clientID: fixtureClientTransaction,
				payload: bytes.Repeat([]byte{0x5a}, 64)},
		},
	})

	volume := image.open(t)
	defer volume.Close()

	records, err := volume.LogRecords(context.Background())
	if err != nil {
		t.Fatalf("LogRecords failed: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("found %d records, want 2", len(records))
	}

	if !records[0].ChecksumChecked || !records[0].ChecksumValid {
		t.Errorf("intact record: checked=%v valid=%v, want both true",
			records[0].ChecksumChecked, records[0].ChecksumValid)
	}
	if !records[1].ChecksumChecked {
		t.Fatal("the damaged record was not checksummed at all")
	}
	if records[1].ChecksumValid {
		t.Error("a record whose payload was altered passed its checksum")
	}

	found := false
	for _, anomaly := range records[1].Anomalies {
		if anomaly.Code == "LOG_RECORD_CRC_MISMATCH" {
			found = true
		}
	}
	if !found {
		t.Errorf("no LOG_RECORD_CRC_MISMATCH anomaly: %+v", records[1].Anomalies)
	}
}

// TestLogChecksumSkippedOnV4 checks that a v4 log, which has no checksum at
// all, is not reported as one that fails its checksum.
func TestLogChecksumSkippedOnV4(t *testing.T) {
	image := newFixtureImage(4, 0)
	image.addShortFormDirectory(fixtureRootInode, fixtureRootInode, nil)
	logOffset := image.enableLog()
	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 1, clientID: fixtureClientTransaction, payload: []byte("v4")},
		},
	})

	volume := image.open(t)
	defer volume.Close()

	records, err := volume.LogRecords(context.Background())
	if err != nil {
		t.Fatalf("LogRecords failed: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("found %d records, want 1", len(records))
	}
	if records[0].ChecksumChecked {
		t.Error("a v4 log record was checksummed; the format has no checksum to check")
	}
	for _, anomaly := range records[0].Anomalies {
		if anomaly.Code == "LOG_RECORD_CRC_MISMATCH" {
			t.Error("a v4 log record was reported as failing a checksum it does not carry")
		}
	}
}

// TestLogExtensionHeadersCarryCycleData exercises a record large enough that
// its cycle data does not fit in the record header, so extension headers hold
// the rest.
func TestLogExtensionHeadersCarryCycleData(t *testing.T) {
	image, logOffset := newLogFixture(t)

	// One operation with a payload past 32 KiB, so the payload spans more basic
	// blocks than h_cycle_data has entries.
	payload := make([]byte, 40*1024)
	for i := range payload {
		payload[i] = byte(i % 251)
	}

	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 9, lsnBlock: 5, sizeBytes: 64 * 1024, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 0xfeed, clientID: fixtureClientTransaction, payload: payload},
		},
	})

	volume := image.open(t)
	defer volume.Close()

	scan, err := volume.LogRecordsWithOptions(context.Background(), LogOptions{RetainPayloads: true})
	if err != nil {
		t.Fatalf("LogRecordsWithOptions failed: %v", err)
	}
	if len(scan.Records) != 1 {
		t.Fatalf("found %d records, want 1", len(scan.Records))
	}

	record := scan.Records[0]
	if !record.ChecksumChecked || !record.ChecksumValid {
		t.Errorf("checksum over extension headers failed: checked=%v valid=%v",
			record.ChecksumChecked, record.ChecksumValid)
	}
	if len(record.Operations) != 1 {
		t.Fatalf("decoded %d operations, want 1", len(record.Operations))
	}
	if !bytes.Equal(record.Operations[0].Payload, payload) {
		t.Error("the payload beyond the first cycle block did not survive unstuffing, " +
			"so the extension headers were not read")
	}
}

func TestLogSkipOperationsReadsHeadersOnly(t *testing.T) {
	image, logOffset := newLogFixture(t)
	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 1, clientID: fixtureClientTransaction, payload: []byte("body")},
		},
	})

	volume := image.open(t)
	defer volume.Close()

	scan, err := volume.LogRecordsWithOptions(context.Background(),
		LogOptions{SkipOperations: true, SkipChecksums: true})
	if err != nil {
		t.Fatalf("LogRecordsWithOptions failed: %v", err)
	}
	if len(scan.Records) != 1 {
		t.Fatalf("found %d records, want 1", len(scan.Records))
	}
	if len(scan.Records[0].Operations) != 0 {
		t.Error("operations were decoded despite SkipOperations")
	}
	if scan.Records[0].OperationCount != 1 {
		t.Error("the record header's own operation count was lost")
	}
	if scan.Records[0].ChecksumChecked {
		t.Error("the checksum was verified despite SkipChecksums")
	}
}

func TestLogRecordsHonoursCapAndContext(t *testing.T) {
	image, logOffset := newLogFixture(t)
	offset := logOffset
	for i := 0; i < 4; i++ {
		offset = image.writeLogRecord(t, offset, fixtureLogRecord{
			cycle: 1, lsnBlock: uint32(i), corruptPayloadByte: -1,
			operations: []fixtureLogOperation{
				{transactionID: uint32(i), clientID: fixtureClientTransaction, payload: []byte("x")},
			},
		})
	}

	volume := image.open(t)
	defer volume.Close()

	scan, err := volume.LogRecordsWithOptions(context.Background(), LogOptions{MaxRecords: 2})
	if err != nil {
		t.Fatalf("LogRecordsWithOptions failed: %v", err)
	}
	if len(scan.Records) != 2 {
		t.Fatalf("found %d records, want the cap of 2", len(scan.Records))
	}
	if !scan.Truncated {
		t.Error("a capped scan did not report itself as truncated")
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := volume.LogRecords(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestLogUnmountRecordIsRecognised(t *testing.T) {
	image, logOffset := newLogFixture(t)
	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 0, clientID: fixtureClientLog, flags: fixtureOpUnmount,
				payload: []byte{0x6e, 0x55, 0, 0, 0, 0, 0, 0}},
		},
	})

	volume := image.open(t)
	defer volume.Close()

	scan, err := volume.LogRecordsWithOptions(context.Background(), LogOptions{})
	if err != nil {
		t.Fatalf("LogRecordsWithOptions failed: %v", err)
	}
	if !scan.HasUnmountRecord() {
		t.Fatal("the unmount record was not recognised, so a clean unmount cannot be reported")
	}
}

func TestLSNOrdering(t *testing.T) {
	earlier := LSN{Cycle: 3, Block: 900}
	later := LSN{Cycle: 4, Block: 1}

	if !earlier.Before(later) {
		t.Error("a lower cycle must order before a higher one whatever the block")
	}
	if later.Before(earlier) {
		t.Error("ordering is not antisymmetric")
	}
	if got := later.String(); got != "4:1" {
		t.Errorf("String = %q, want %q", got, "4:1")
	}
	if got := newLSN(later.Packed()); got != later {
		t.Errorf("round trip through Packed gave %v, want %v", got, later)
	}
}

// TestLogClearedBlocksAreNotRecords checks that the stamp mkfs.xfs writes over
// a fresh log is recognised for what it is.
//
// Every block of a newly made log holds a well-formed record header with cycle
// zero. They outnumber the real records by four or five orders of magnitude, so
// returning them would bury the log's actual contents, and checksumming them
// would report a failure on every one: the field is zero because nothing ever
// wrote a record there. Only a real image shows this - a fixture that writes
// only the records it means to test has nothing in between them.
func TestLogClearedBlocksAreNotRecords(t *testing.T) {
	image, offset := newLogFixture(t)

	next := image.writeLogRecord(t, offset, fixtureLogRecord{
		cycle: 1, lsnBlock: 0, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 1, clientID: fixtureClientTransaction, payload: []byte("real")},
		},
	})
	// The cleared run sits between two real records, so a scan that stops at
	// the first one it meets fails this too.
	next = image.writeClearedLogBlocks(next, 2, 16)
	image.writeLogRecord(t, next, fixtureLogRecord{
		cycle: 1, lsnBlock: 18, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 2, clientID: fixtureClientTransaction, payload: []byte("also real")},
		},
	})

	volume := image.open(t)
	defer volume.Close()

	scan, err := volume.LogRecordsWithOptions(context.Background(), LogOptions{})
	if err != nil {
		t.Fatalf("LogRecordsWithOptions failed: %v", err)
	}

	if len(scan.Records) != 2 {
		for _, record := range scan.Records {
			t.Logf("record %s len=%d", record.LSN, record.LengthBytes)
		}
		t.Fatalf("found %d records, want the 2 real ones", len(scan.Records))
	}
	if scan.ClearedBlocks != 16 {
		t.Errorf("counted %d cleared blocks, want 16", scan.ClearedBlocks)
	}
	for _, record := range scan.Records {
		if record.LSN.Cycle == 0 {
			t.Errorf("record %s came from a cleared block", record.LSN)
		}
		if record.ChecksumChecked && !record.ChecksumValid {
			t.Errorf("record %s failed its checksum", record.LSN)
		}
	}
}

// TestLogZeroChecksumIsNotAMismatch checks that a record written without a
// checksum is not reported as one that failed.
//
// mkfs.xfs leaves h_crc zero on the unmount record it lays down when it formats
// the log, and the kernel special-cases exactly that. Treating zero as a value
// to compare against puts a corruption anomaly on every freshly made image.
func TestLogZeroChecksumIsNotAMismatch(t *testing.T) {
	image, offset := newLogFixture(t)

	next := image.writeLogRecord(t, offset, fixtureLogRecord{
		cycle: 1, lsnBlock: 0, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 1, clientID: fixtureClientTransaction, payload: []byte("unsummed")},
		},
	})
	// Clear the checksum the builder just wrote, which is what mkfs leaves.
	image.writeAt(offset+fixtureLogOffCRC, []byte{0, 0, 0, 0})

	image.writeLogRecord(t, next, fixtureLogRecord{
		cycle: 1, lsnBlock: 2, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 2, clientID: fixtureClientTransaction, payload: []byte("summed")},
		},
	})

	volume := image.open(t)
	defer volume.Close()

	records, err := volume.LogRecords(context.Background())
	if err != nil {
		t.Fatalf("LogRecords failed: %v", err)
	}
	if len(records) != 2 {
		t.Fatalf("found %d records, want 2", len(records))
	}

	if records[0].ChecksumChecked {
		t.Error("a record with no checksum was reported as checksummed")
	}
	for _, anomaly := range records[0].Anomalies {
		if anomaly.Code == "LOG_RECORD_CRC_MISMATCH" {
			t.Error("a record with no checksum was reported as failing one")
		}
	}
	if !records[1].ChecksumChecked || !records[1].ChecksumValid {
		t.Errorf("the record that does carry a checksum: checked=%v valid=%v",
			records[1].ChecksumChecked, records[1].ChecksumValid)
	}
}

// TestLogChecksumIgnoresUncoveredExtensionHeaders checks a record shorter than
// the log buffer it was written into.
//
// h_size decides how many extension header blocks lie between the header and
// the payload, and is the same for every record in the log. h_len decides how
// many of them the checksum covers, and differs per record. The two agree only
// while the buffer is no larger than 32 KiB, which is the default and so the
// only case the rest of these tests reach.
func TestLogChecksumIgnoresUncoveredExtensionHeaders(t *testing.T) {
	image, offset := newLogFixture(t)

	// A 256 KiB buffer puts seven extension header blocks on disk, while a
	// payload this short covers none of them.
	image.writeLogRecord(t, offset, fixtureLogRecord{
		cycle: 1, lsnBlock: 0, sizeBytes: 256 * 1024, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: 1, clientID: fixtureClientTransaction, payload: []byte("short")},
		},
	})

	volume := image.open(t)
	defer volume.Close()

	records, err := volume.LogRecords(context.Background())
	if err != nil {
		t.Fatalf("LogRecords failed: %v", err)
	}
	if len(records) != 1 {
		t.Fatalf("found %d records, want 1", len(records))
	}
	if !records[0].ChecksumChecked || !records[0].ChecksumValid {
		t.Errorf("checked=%v valid=%v: the checksum covered extension headers "+
			"that this record's length does not reach",
			records[0].ChecksumChecked, records[0].ChecksumValid)
	}
	if len(records[0].Operations) != 1 {
		t.Errorf("decoded %d operations, want 1; the payload was not found where "+
			"h_size puts it", len(records[0].Operations))
	}
}
