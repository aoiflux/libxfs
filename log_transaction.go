package libxfs

import (
	"context"
	"encoding/binary"
	"fmt"
	"sort"
)

// Reassembling transactions out of log records.
//
// A transaction is not stored in one place. It is a run of regions, each with
// its own operation header, sharing a transaction id, and it can be cut in half
// by the end of a record and resume in the next one. Reassembly is therefore a
// pass over the whole log rather than a per-record decode.
//
// The regions of a reassembled transaction group into items: the first region
// of each item is a format structure whose size field says how many regions the
// item spans. That is the only thing that says where one item ends and the next
// begins.

// LogTransaction is one reassembled transaction.
type LogTransaction struct {
	// TransactionID is oh_tid. The kernel reuses these over the life of the
	// log, so it identifies a transaction only among nearby records.
	TransactionID uint32 `json:"transaction_id"`
	// LSN is the sequence number of the record the transaction started in,
	// which is what orders it against every other transaction.
	LSN LSN `json:"lsn"`
	// EndLSN is the record the transaction finished in. It differs from LSN
	// for a transaction large enough to span records.
	EndLSN LSN `json:"end_lsn"`

	// Type is th_type. The set of values is a kernel-internal enumeration that
	// has changed across releases, so it is reported as the number it is.
	Type uint32 `json:"type"`
	// ItemCount is th_num_items, what the transaction header claims. Compare it
	// against len(Items), which is what was actually recovered.
	ItemCount uint32 `json:"item_count"`

	// Committed reports that a commit region was found. A transaction without
	// one was in flight when the image was captured and never reached the
	// filesystem, which makes it evidence of intent rather than of change.
	Committed bool `json:"committed"`
	// Unmount marks the record the kernel writes when a filesystem is
	// unmounted cleanly.
	Unmount bool `json:"unmount"`

	Items     []LogItem       `json:"items,omitempty"`
	Anomalies []ReportAnomaly `json:"anomalies,omitempty"`
}

// LogTransactionScan is the result of reassembling the whole log.
type LogTransactionScan struct {
	Transactions []LogTransaction `json:"transactions"`
	// RecordCount is how many records the transactions were recovered from.
	RecordCount int `json:"record_count"`
	// HasUnmountRecord reports a clean unmount, which means the image was not
	// captured from a running or crashed system.
	HasUnmountRecord bool            `json:"has_unmount_record"`
	Truncated        bool            `json:"truncated"`
	Anomalies        []ReportAnomaly `json:"anomalies,omitempty"`
}

// LogTransactions reassembles every transaction in the log, in the order the
// filesystem wrote them.
//
// A transaction that never committed is included and marked: it says what the
// filesystem was about to do when the image was taken, which is not the same
// claim as what it did, and conflating the two would misreport a change that
// never happened.
func (v *Volume) LogTransactions(ctx context.Context) ([]LogTransaction, error) {
	scan, err := v.LogTransactionsWithOptions(ctx, LogOptions{})
	if err != nil {
		return nil, err
	}
	return scan.Transactions, nil
}

// LogTransactionsWithOptions reassembles the log and reports what it could not
// read.
func (v *Volume) LogTransactionsWithOptions(ctx context.Context, options LogOptions) (
	LogTransactionScan, error) {

	// Reassembly needs the region bytes, whatever the caller asked for.
	options.SkipOperations = false
	options.RetainPayloads = true

	recordScan, err := v.LogRecordsWithOptions(ctx, options)
	if err != nil {
		return LogTransactionScan{}, err
	}

	scan := LogTransactionScan{
		RecordCount:      len(recordScan.Records),
		Truncated:        recordScan.Truncated,
		HasUnmountRecord: recordScan.HasUnmountRecord(),
		Anomalies:        recordScan.Anomalies,
	}

	builders := make(map[uint32]*logTransactionBuilder)
	var completed []LogTransaction

	for _, record := range recordScan.Records {
		if err := ctx.Err(); err != nil {
			return scan, err
		}
		scan.Anomalies = append(scan.Anomalies, record.Anomalies...)

		for _, operation := range record.Operations {
			// The log's own bookkeeping is not a filesystem transaction. An
			// unmount record is the one worth reporting.
			if operation.ClientID == LogClientLog {
				if operation.IsUnmountRecord() {
					scan.HasUnmountRecord = true
				}
				continue
			}
			if operation.ClientID != LogClientTransaction && operation.ClientID != LogClientVolume {
				continue
			}

			builder := builders[operation.TransactionID]

			if operation.StartsTransaction() {
				// A second start for a live id means the first transaction was
				// abandoned; the id has been recycled.
				if builder != nil {
					scan.Anomalies = append(scan.Anomalies, ReportAnomaly{
						Code: "LOG_TRANSACTION_RESTARTED", Severity: SeverityLow,
						Message: fmt.Sprintf("transaction %#x restarted at %s before it committed",
							operation.TransactionID, record.LSN),
					})
				}
				builder = newLogTransactionBuilder(operation.TransactionID, record.LSN)
				builders[operation.TransactionID] = builder

				if len(builders) > maxOpenLogTransactions {
					scan.Anomalies = append(scan.Anomalies, ReportAnomaly{
						Code: "LOG_TRANSACTION_LIMIT", Severity: SeverityHigh,
						Message: fmt.Sprintf("more than %d transactions were open at once, which "+
							"no real log produces", maxOpenLogTransactions),
					})
					scan.Truncated = true
					return scan, nil
				}
				continue
			}

			if builder == nil {
				// A region whose start was overwritten by a later trip around
				// the log. The bytes are real, but nothing says what they
				// belong to.
				continue
			}
			builder.endLSN = record.LSN

			if operation.IsUnmountRecord() {
				builder.unmount = true
				scan.HasUnmountRecord = true
				continue
			}

			if operation.CommitsTransaction() {
				builder.committed = true
				completed = append(completed, builder.finish(v))
				delete(builders, operation.TransactionID)
				continue
			}

			if operation.Flags&LogOpWasContinued != 0 {
				builder.appendToLastRegion(operation.Payload)
				continue
			}
			builder.addRegion(operation.Payload)
		}
	}

	// Whatever is still open never committed. It is reported rather than
	// dropped: an uncommitted transaction says what the filesystem was about to
	// do when the image was taken.
	for _, builder := range builders {
		transaction := builder.finish(v)
		transaction.Anomalies = append(transaction.Anomalies, ReportAnomaly{
			Code: "LOG_TRANSACTION_UNCOMMITTED", Severity: SeverityLow,
			Message: fmt.Sprintf("transaction %#x has no commit record, so it never took effect",
				builder.transactionID),
		})
		completed = append(completed, transaction)
	}

	sort.SliceStable(completed, func(i, j int) bool {
		if completed[i].LSN.Packed() == completed[j].LSN.Packed() {
			return completed[i].TransactionID < completed[j].TransactionID
		}
		return completed[i].LSN.Before(completed[j].LSN)
	})
	scan.Transactions = completed

	return scan, nil
}

// logTransactionBuilder accumulates one transaction's regions across records.
type logTransactionBuilder struct {
	transactionID uint32
	lsn           LSN
	endLSN        LSN
	committed     bool
	unmount       bool

	// header is the xfs_trans_header from the first region after the start.
	header      []byte
	headerTaken bool

	regions   [][]byte
	anomalies []ReportAnomaly
}

func newLogTransactionBuilder(transactionID uint32, lsn LSN) *logTransactionBuilder {
	return &logTransactionBuilder{transactionID: transactionID, lsn: lsn, endLSN: lsn}
}

// addRegion records a new region of the transaction.
//
// The first region after the start carries the transaction header rather than
// an item, which is why it is taken aside here.
func (b *logTransactionBuilder) addRegion(payload []byte) {
	if !b.headerTaken {
		b.headerTaken = true
		b.header = payload
		return
	}
	if len(b.regions) >= maxLogItemsPerTransaction {
		return
	}
	b.regions = append(b.regions, payload)
}

// appendToLastRegion joins a region that was cut off at the end of a record to
// the part that continues it.
//
// Without this a large item is decoded twice as two short ones, each starting
// in the middle of a structure, which is exactly the shape of data that
// produces plausible nonsense rather than an obvious failure.
func (b *logTransactionBuilder) appendToLastRegion(payload []byte) {
	if !b.headerTaken {
		b.headerTaken = true
		b.header = payload
		return
	}
	if len(b.regions) == 0 {
		b.regions = append(b.regions, payload)
		return
	}
	last := len(b.regions) - 1
	b.regions[last] = append(b.regions[last], payload...)
}

// finish groups the accumulated regions into items.
func (b *logTransactionBuilder) finish(v *Volume) LogTransaction {
	transaction := LogTransaction{
		TransactionID: b.transactionID,
		LSN:           b.lsn,
		EndLSN:        b.endLSN,
		Committed:     b.committed,
		Unmount:       b.unmount,
		Anomalies:     b.anomalies,
	}

	if len(b.header) >= xlogTransHeaderSize {
		// The transaction header is written in host order like the item
		// formats, and its magic is what says which order that was.
		order := transactionHeaderOrder(b.header)
		if order == nil {
			transaction.Anomalies = append(transaction.Anomalies, ReportAnomaly{
				Code: "LOG_TRANSACTION_HEADER_BAD_MAGIC", Severity: SeverityMedium,
				Message: fmt.Sprintf("transaction %#x does not begin with a transaction header",
					b.transactionID),
			})
		} else {
			transaction.Type = order.Uint32(b.header[xlogTransOffsetType:])
			transaction.ItemCount = order.Uint32(b.header[xlogTransOffsetNumItems:])
		}
	}

	// An item's format region says how many regions the whole item spans, which
	// is the only thing separating one item from the next.
	var current *LogItem
	remaining := 0

	for _, region := range b.regions {
		if current == nil || remaining <= 0 {
			item := v.parseLogItem(region)
			transaction.Items = append(transaction.Items, item)
			current = &transaction.Items[len(transaction.Items)-1]

			remaining = int(current.RegionCount) - 1
			if current.RegionCount == 0 {
				// A zero region count cannot be right: every item counts its
				// own format region. Treat the item as standing alone rather
				// than swallowing the rest of the transaction.
				remaining = 0
			}
			continue
		}

		current.DataBytes += len(region)
		remaining--
	}

	if transaction.ItemCount != 0 && len(transaction.Items) != int(transaction.ItemCount) {
		transaction.Anomalies = append(transaction.Anomalies, ReportAnomaly{
			Code: "LOG_TRANSACTION_ITEM_COUNT_MISMATCH", Severity: SeverityLow,
			Message: fmt.Sprintf("transaction %#x claims %d items, %d were recovered",
				b.transactionID, transaction.ItemCount, len(transaction.Items)),
		})
	}

	return transaction
}

// transactionHeaderOrder returns the byte order th_magic was written in, or nil
// when the region does not begin with a transaction header at all.
func transactionHeaderOrder(header []byte) binary.ByteOrder {
	if len(header) < 4 {
		return nil
	}
	if binary.LittleEndian.Uint32(header) == xlogTransactionMagic {
		return binary.LittleEndian
	}
	if binary.BigEndian.Uint32(header) == xlogTransactionMagic {
		return binary.BigEndian
	}
	return nil
}

// ChangedByteRanges returns every region of the volume the log says was
// rewritten, merged and ordered by offset.
//
// This is the fast path a change-tracking caller wants: it answers "what moved"
// from the filesystem's own record of its writes, without walking a single
// directory. Compare it against the same call on a later capture to get the
// blocks that differ.
//
// Only committed transactions contribute. An uncommitted one describes a change
// that never took effect, and reporting it would name blocks that did not
// change.
func (v *Volume) ChangedByteRanges(ctx context.Context) ([]ByteRange, error) {
	transactions, err := v.LogTransactions(ctx)
	if err != nil {
		return nil, err
	}

	var ranges []ByteRange
	for _, transaction := range transactions {
		if !transaction.Committed {
			continue
		}
		for _, item := range transaction.Items {
			if item.Buffer != nil && item.Buffer.EndOffset > item.Buffer.StartOffset {
				ranges = append(ranges, ByteRange{
					StartOffset:    item.Buffer.StartOffset,
					EndOffset:      item.Buffer.EndOffset,
					LengthBytes:    item.Buffer.EndOffset - item.Buffer.StartOffset,
					NumberOfBlocks: uint32(item.Buffer.BlockCount),
				})
			}
			if item.Inode != nil && item.Inode.EndOffset > item.Inode.StartOffset {
				ranges = append(ranges, ByteRange{
					StartOffset: item.Inode.StartOffset,
					EndOffset:   item.Inode.EndOffset,
					LengthBytes: item.Inode.EndOffset - item.Inode.StartOffset,
				})
			}
		}
	}

	return mergeByteRanges(ranges), nil
}

// ChangedInodes returns the inode numbers the log says were modified, in
// ascending order and without repeats.
//
// An inode that appears here changed; one that does not may still have changed
// before the log wrapped past the record that said so. The log is evidence of
// change, never of its absence.
func (v *Volume) ChangedInodes(ctx context.Context) ([]uint64, error) {
	transactions, err := v.LogTransactions(ctx)
	if err != nil {
		return nil, err
	}

	seen := make(map[uint64]bool)
	var inodes []uint64

	for _, transaction := range transactions {
		if !transaction.Committed {
			continue
		}
		for _, item := range transaction.Items {
			if item.Inode == nil || seen[item.Inode.InodeNumber] {
				continue
			}
			seen[item.Inode.InodeNumber] = true
			inodes = append(inodes, item.Inode.InodeNumber)
		}
	}

	sort.Slice(inodes, func(i, j int) bool { return inodes[i] < inodes[j] })
	return inodes, nil
}

// mergeByteRanges sorts ranges by offset and joins the ones that touch or
// overlap, so that a block logged by twenty transactions is reported once.
func mergeByteRanges(ranges []ByteRange) []ByteRange {
	if len(ranges) == 0 {
		return nil
	}

	sort.Slice(ranges, func(i, j int) bool {
		if ranges[i].StartOffset == ranges[j].StartOffset {
			return ranges[i].EndOffset < ranges[j].EndOffset
		}
		return ranges[i].StartOffset < ranges[j].StartOffset
	})

	merged := make([]ByteRange, 0, len(ranges))
	current := ranges[0]

	for _, next := range ranges[1:] {
		if next.StartOffset <= current.EndOffset {
			if next.EndOffset > current.EndOffset {
				current.EndOffset = next.EndOffset
			}
			continue
		}
		current.LengthBytes = current.EndOffset - current.StartOffset
		merged = append(merged, current)
		current = next
	}
	current.LengthBytes = current.EndOffset - current.StartOffset
	merged = append(merged, current)

	// The merged ranges are spans of the volume, not extents of a fork, so the
	// block-number fields and the file-relative offset would all name nothing:
	// there is no fork to be logical within and no file to be offset inside.
	// Only the volume offsets are meaningful.
	for i := range merged {
		merged[i].FileOffset = 0
		merged[i].LogicalBlockNumber = 0
		merged[i].PhysicalBlockNumber = 0
		merged[i].NumberOfBlocks = uint32(merged[i].LengthBytes / diskBlockSize)
	}
	return merged
}
