package libxfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"testing"
)

// startOperation builds the zero-length marker that opens a transaction. The
// format carries no payload on it; the transaction header comes in the region
// after.
func startOperation(transactionID uint32) fixtureLogOperation {
	return fixtureLogOperation{
		transactionID: transactionID,
		clientID:      fixtureClientTransaction,
		flags:         fixtureOpStart,
	}
}

func commitOperation(transactionID uint32) fixtureLogOperation {
	return fixtureLogOperation{
		transactionID: transactionID,
		clientID:      fixtureClientTransaction,
		flags:         fixtureOpCommit,
	}
}

func regionOperation(transactionID uint32, payload []byte) fixtureLogOperation {
	return fixtureLogOperation{
		transactionID: transactionID,
		clientID:      fixtureClientTransaction,
		payload:       payload,
	}
}

func TestLogTransactionsReassembleItems(t *testing.T) {
	image, logOffset := newLogFixture(t)
	order := binary.LittleEndian
	const tid = 0x1234abcd

	bufferData := bytes.Repeat([]byte{0x77}, 96)

	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 2, lsnBlock: 3, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			startOperation(tid),
			regionOperation(tid, fixtureTransactionHeader(order, 0x21, tid, 2)),
			// A buffer item spanning two regions: the format, then its data.
			regionOperation(tid, fixtureBufferItem(order, 200, 8, 2)),
			regionOperation(tid, bufferData),
			// An inode item that stands alone.
			regionOperation(tid, fixtureInodeItem(order, 4242, 512, 16, 256, 1)),
			commitOperation(tid),
		},
	})

	volume := image.open(t)
	defer volume.Close()

	transactions, err := volume.LogTransactions(context.Background())
	if err != nil {
		t.Fatalf("LogTransactions failed: %v", err)
	}
	if len(transactions) != 1 {
		t.Fatalf("recovered %d transactions, want 1", len(transactions))
	}

	transaction := transactions[0]
	if transaction.TransactionID != tid {
		t.Errorf("transaction id = %#x, want %#x", transaction.TransactionID, tid)
	}
	if !transaction.Committed {
		t.Error("a transaction with a commit region was not marked committed")
	}
	if transaction.Type != 0x21 {
		t.Errorf("th_type = %#x, want 0x21", transaction.Type)
	}
	if transaction.ItemCount != 2 {
		t.Errorf("th_num_items = %d, want 2", transaction.ItemCount)
	}
	if len(transaction.Items) != 2 {
		t.Fatalf("recovered %d items, want 2: %+v", len(transaction.Items), transaction.Items)
	}

	buffer := transaction.Items[0]
	if buffer.Type != LogItemBuffer || buffer.TypeName != "buffer" {
		t.Fatalf("first item = %s (%#x), want a buffer", buffer.TypeName, buffer.Type)
	}
	if buffer.Buffer == nil {
		t.Fatal("the buffer item was not decoded")
	}
	if buffer.Buffer.BlockNumber != 200 || buffer.Buffer.BlockCount != 8 {
		t.Errorf("buffer names block %d count %d, want 200 and 8",
			buffer.Buffer.BlockNumber, buffer.Buffer.BlockCount)
	}
	// blf_blkno is an absolute 512-byte address, so it scales directly.
	if buffer.Buffer.StartOffset != 200*512 || buffer.Buffer.EndOffset != 208*512 {
		t.Errorf("buffer spans [%d,%d), want [%d,%d)",
			buffer.Buffer.StartOffset, buffer.Buffer.EndOffset, 200*512, 208*512)
	}
	if buffer.DataBytes != len(bufferData) {
		t.Errorf("buffer item carried %d data bytes, want %d", buffer.DataBytes, len(bufferData))
	}

	inode := transaction.Items[1]
	if inode.Inode == nil {
		t.Fatalf("second item = %s, want an inode", inode.TypeName)
	}
	if inode.Inode.InodeNumber != 4242 {
		t.Errorf("inode item names inode %d, want 4242", inode.Inode.InodeNumber)
	}
	if inode.Inode.InodeLocation != 512*512+256 {
		t.Errorf("inode location = %d, want %d", inode.Inode.InodeLocation, 512*512+256)
	}
}

// TestLogTransactionSpansRecords exercises the reassembly that record
// boundaries force: a region cut in half is rejoined before it is decoded.
func TestLogTransactionSpansRecords(t *testing.T) {
	image, logOffset := newLogFixture(t)
	order := binary.LittleEndian
	const tid = 0x55aa55aa

	// Split the buffer item's format region across two records. Decoded
	// separately, neither half is a valid item.
	item := fixtureBufferItem(order, 300, 4, 1)
	head, tail := item[:10], item[10:]

	next := image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			startOperation(tid),
			regionOperation(tid, fixtureTransactionHeader(order, 0x30, tid, 1)),
			{transactionID: tid, clientID: fixtureClientTransaction,
				flags: fixtureOpContinue, payload: head},
		},
	})
	image.writeLogRecord(t, next, fixtureLogRecord{
		cycle: 1, lsnBlock: 2, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			{transactionID: tid, clientID: fixtureClientTransaction,
				flags: fixtureOpWasCont, payload: tail},
			commitOperation(tid),
		},
	})

	volume := image.open(t)
	defer volume.Close()

	transactions, err := volume.LogTransactions(context.Background())
	if err != nil {
		t.Fatalf("LogTransactions failed: %v", err)
	}
	if len(transactions) != 1 {
		t.Fatalf("recovered %d transactions, want 1", len(transactions))
	}
	if len(transactions[0].Items) != 1 {
		t.Fatalf("recovered %d items, want 1: the split region was not rejoined",
			len(transactions[0].Items))
	}

	buffer := transactions[0].Items[0].Buffer
	if buffer == nil {
		t.Fatalf("the rejoined region did not decode as a buffer item: %+v",
			transactions[0].Items[0])
	}
	if buffer.BlockNumber != 300 || buffer.BlockCount != 4 {
		t.Errorf("rejoined buffer names block %d count %d, want 300 and 4",
			buffer.BlockNumber, buffer.BlockCount)
	}
	if transactions[0].EndLSN.Block != 2 {
		t.Errorf("EndLSN = %s, want the record the transaction finished in", transactions[0].EndLSN)
	}
}

// TestLogUncommittedTransactionIsMarked checks that an intent the filesystem
// never carried out is not reported as a change that happened.
func TestLogUncommittedTransactionIsMarked(t *testing.T) {
	image, logOffset := newLogFixture(t)
	order := binary.LittleEndian
	const tid = 0x99

	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			startOperation(tid),
			regionOperation(tid, fixtureTransactionHeader(order, 1, tid, 1)),
			regionOperation(tid, fixtureBufferItem(order, 900, 2, 1)),
			// No commit region: the image was captured mid-transaction.
		},
	})

	volume := image.open(t)
	defer volume.Close()

	transactions, err := volume.LogTransactions(context.Background())
	if err != nil {
		t.Fatalf("LogTransactions failed: %v", err)
	}
	if len(transactions) != 1 {
		t.Fatalf("recovered %d transactions, want 1", len(transactions))
	}
	if transactions[0].Committed {
		t.Fatal("a transaction with no commit region was reported as committed")
	}

	found := false
	for _, anomaly := range transactions[0].Anomalies {
		if anomaly.Code == "LOG_TRANSACTION_UNCOMMITTED" {
			found = true
		}
	}
	if !found {
		t.Errorf("no LOG_TRANSACTION_UNCOMMITTED anomaly: %+v", transactions[0].Anomalies)
	}

	// And it must not show up as a change to the volume.
	ranges, err := volume.ChangedByteRanges(context.Background())
	if err != nil {
		t.Fatalf("ChangedByteRanges failed: %v", err)
	}
	if len(ranges) != 0 {
		t.Errorf("an uncommitted transaction contributed %d changed ranges: %+v", len(ranges), ranges)
	}
}

func TestChangedByteRangesMergesOverlaps(t *testing.T) {
	image, logOffset := newLogFixture(t)
	order := binary.LittleEndian

	// Two committed transactions touching adjacent and overlapping buffers,
	// which a caller wants back as the spans they cover rather than as five
	// separate claims.
	next := image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			startOperation(1),
			regionOperation(1, fixtureTransactionHeader(order, 1, 1, 2)),
			regionOperation(1, fixtureBufferItem(order, 100, 8, 1)),
			regionOperation(1, fixtureBufferItem(order, 104, 8, 1)), // overlaps
			commitOperation(1),
		},
	})
	image.writeLogRecord(t, next, fixtureLogRecord{
		cycle: 1, lsnBlock: 2, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			startOperation(2),
			regionOperation(2, fixtureTransactionHeader(order, 1, 2, 2)),
			regionOperation(2, fixtureBufferItem(order, 112, 4, 1)), // abuts 100..112
			regionOperation(2, fixtureBufferItem(order, 500, 2, 1)), // separate
			commitOperation(2),
		},
	})

	volume := image.open(t)
	defer volume.Close()

	ranges, err := volume.ChangedByteRanges(context.Background())
	if err != nil {
		t.Fatalf("ChangedByteRanges failed: %v", err)
	}
	if len(ranges) != 2 {
		t.Fatalf("got %d merged ranges, want 2: %+v", len(ranges), ranges)
	}

	if ranges[0].StartOffset != 100*512 || ranges[0].EndOffset != 116*512 {
		t.Errorf("first range = [%d,%d), want [%d,%d)",
			ranges[0].StartOffset, ranges[0].EndOffset, 100*512, 116*512)
	}
	if ranges[0].LengthBytes != 16*512 {
		t.Errorf("first range length = %d, want %d", ranges[0].LengthBytes, 16*512)
	}
	if ranges[1].StartOffset != 500*512 || ranges[1].EndOffset != 502*512 {
		t.Errorf("second range = [%d,%d), want [%d,%d)",
			ranges[1].StartOffset, ranges[1].EndOffset, 500*512, 502*512)
	}
}

func TestChangedInodesFromLog(t *testing.T) {
	image, logOffset := newLogFixture(t)
	order := binary.LittleEndian

	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			startOperation(1),
			regionOperation(1, fixtureTransactionHeader(order, 1, 1, 3)),
			regionOperation(1, fixtureInodeItem(order, 900, 64, 16, 0, 1)),
			regionOperation(1, fixtureInodeItem(order, 100, 64, 16, 256, 1)),
			// The same inode again, which must not be reported twice.
			regionOperation(1, fixtureInodeItem(order, 900, 64, 16, 0, 1)),
			commitOperation(1),
		},
	})

	volume := image.open(t)
	defer volume.Close()

	inodes, err := volume.ChangedInodes(context.Background())
	if err != nil {
		t.Fatalf("ChangedInodes failed: %v", err)
	}
	if len(inodes) != 2 {
		t.Fatalf("got %v, want two distinct inodes", inodes)
	}
	if inodes[0] != 100 || inodes[1] != 900 {
		t.Errorf("got %v, want [100 900] in ascending order", inodes)
	}
}

// TestLogItemByteOrderIsDetected is the other half of the format's awkwardness:
// item structures are written in the creating kernel's own byte order, so a log
// from a big-endian machine has to decode too.
func TestLogItemByteOrderIsDetected(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		order binary.ByteOrder
		want  string
	}{
		{"little endian host", binary.LittleEndian, "little"},
		{"big endian host", binary.BigEndian, "big"},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			image, logOffset := newLogFixture(t)
			image.writeLogRecord(t, logOffset, fixtureLogRecord{
				cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
				operations: []fixtureLogOperation{
					startOperation(7),
					regionOperation(7, fixtureTransactionHeader(testCase.order, 1, 7, 1)),
					regionOperation(7, fixtureBufferItem(testCase.order, 640, 2, 1)),
					commitOperation(7),
				},
			})

			volume := image.open(t)
			defer volume.Close()

			transactions, err := volume.LogTransactions(context.Background())
			if err != nil {
				t.Fatalf("LogTransactions failed: %v", err)
			}
			if len(transactions) != 1 || len(transactions[0].Items) != 1 {
				t.Fatalf("recovered %d transactions", len(transactions))
			}

			item := transactions[0].Items[0]
			if item.HostByteOrder != testCase.want {
				t.Errorf("HostByteOrder = %q, want %q", item.HostByteOrder, testCase.want)
			}
			if item.Buffer == nil || item.Buffer.BlockNumber != 640 {
				t.Fatalf("buffer item decoded as %+v, want block 640", item.Buffer)
			}
		})
	}
}

// TestLogInodeChunkItemIsBigEndian pins the one item whose body is big-endian
// regardless of the host that wrote it.
func TestLogInodeChunkItemIsBigEndian(t *testing.T) {
	image, logOffset := newLogFixture(t)
	order := binary.LittleEndian

	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			startOperation(3),
			regionOperation(3, fixtureTransactionHeader(order, 1, 3, 1)),
			regionOperation(3, fixtureICreateItem(order, 2, 1024, 64, 256, 4, 0xabcd1234)),
			commitOperation(3),
		},
	})

	volume := image.open(t)
	defer volume.Close()

	transactions, err := volume.LogTransactions(context.Background())
	if err != nil {
		t.Fatalf("LogTransactions failed: %v", err)
	}
	if len(transactions) != 1 || len(transactions[0].Items) != 1 {
		t.Fatalf("recovered %d transactions", len(transactions))
	}

	chunk := transactions[0].Items[0].InodeChunk
	if chunk == nil {
		t.Fatalf("the inode chunk item was not decoded: %+v", transactions[0].Items[0])
	}
	if chunk.AllocationGroup != 2 || chunk.GroupBlock != 1024 || chunk.InodeCount != 64 {
		t.Errorf("chunk = %+v, want group 2 block 1024 count 64", chunk)
	}
	// The generation is what makes a reused inode slot detectable.
	if chunk.Generation != 0xabcd1234 {
		t.Errorf("Generation = %#x, want 0xabcd1234", chunk.Generation)
	}
}

// TestLogExtentFreeItemResolvesAllocationGroups checks the one place in the log
// where a block number is a filesystem block rather than an absolute address,
// and so has to have its allocation group unpacked.
func TestLogExtentFreeItemResolvesAllocationGroups(t *testing.T) {
	image, logOffset := newLogFixture(t)
	order := binary.LittleEndian

	const startBlock = 70
	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			startOperation(5),
			regionOperation(5, fixtureTransactionHeader(order, 1, 5, 1)),
			regionOperation(5, fixtureExtentFreeItem(order, 0xdead,
				[][2]uint64{{startBlock, 3}})),
			commitOperation(5),
		},
	})

	volume := image.open(t)
	defer volume.Close()

	transactions, err := volume.LogTransactions(context.Background())
	if err != nil {
		t.Fatalf("LogTransactions failed: %v", err)
	}
	if len(transactions) != 1 || len(transactions[0].Items) != 1 {
		t.Fatalf("recovered %d transactions", len(transactions))
	}

	extentFree := transactions[0].Items[0].ExtentFree
	if extentFree == nil {
		t.Fatalf("the extent-free item was not decoded: %+v", transactions[0].Items[0])
	}
	if !extentFree.Intent {
		t.Error("an EFI was not marked as an intent")
	}
	if extentFree.ID != 0xdead {
		t.Errorf("id = %#x, want 0xdead", extentFree.ID)
	}
	if len(extentFree.Extents) != 1 {
		t.Fatalf("decoded %d extents, want 1", len(extentFree.Extents))
	}

	want, err := volume.FileSystemBlockOffset(startBlock)
	if err != nil {
		t.Fatalf("FileSystemBlockOffset failed: %v", err)
	}
	if extentFree.Extents[0].StartOffset != uint64(want) {
		t.Errorf("extent starts at %d, want %d", extentFree.Extents[0].StartOffset, want)
	}
	if extentFree.Extents[0].NumberOfBlocks != 3 {
		t.Errorf("extent covers %d blocks, want 3", extentFree.Extents[0].NumberOfBlocks)
	}
}

// TestLogUnknownItemTypeIsPreserved checks that an item this package does not
// decode is still reported rather than dropped.
func TestLogUnknownItemTypeIsPreserved(t *testing.T) {
	image, logOffset := newLogFixture(t)
	order := binary.LittleEndian

	// XFS_LI_RUI, which this package frames but does not decode.
	unknown := make([]byte, 24)
	order.PutUint16(unknown[0:2], LogItemRUI)
	order.PutUint16(unknown[2:4], 1)

	image.writeLogRecord(t, logOffset, fixtureLogRecord{
		cycle: 1, lsnBlock: 1, corruptPayloadByte: -1,
		operations: []fixtureLogOperation{
			startOperation(8),
			regionOperation(8, fixtureTransactionHeader(order, 1, 8, 1)),
			regionOperation(8, unknown),
			commitOperation(8),
		},
	})

	volume := image.open(t)
	defer volume.Close()

	transactions, err := volume.LogTransactions(context.Background())
	if err != nil {
		t.Fatalf("LogTransactions failed: %v", err)
	}
	if len(transactions) != 1 || len(transactions[0].Items) != 1 {
		t.Fatalf("recovered %d transactions", len(transactions))
	}

	item := transactions[0].Items[0]
	if item.Type != LogItemRUI {
		t.Errorf("Type = %#x, want %#x", item.Type, LogItemRUI)
	}
	if item.TypeName != "refcount_update_intent" {
		t.Errorf("TypeName = %q", item.TypeName)
	}
	if len(item.Raw) != len(unknown) {
		t.Errorf("Raw holds %d bytes, want the whole %d byte region", len(item.Raw), len(unknown))
	}
}

func TestLogItemTypeNameForUnknownValue(t *testing.T) {
	if got := LogItemTypeName(0x9999); got != "unknown_0x9999" {
		t.Errorf("LogItemTypeName(0x9999) = %q", got)
	}
}
