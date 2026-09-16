package libxfs

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"sort"
)

// Reading the XFS log.
//
// The log is what the filesystem wrote down before it wrote anything else, so
// it is the one place that says what changed rather than only what is. Two
// captures of a volume can be diffed by walking both trees; the log says which
// blocks and inodes moved between them, without walking anything.
//
// # What this does not give you
//
// Wall-clock time. An XFS log record is stamped with a log sequence number — a
// cycle and a block — and nothing else. Records can be ordered exactly, and
// related to each other, but not dated. A journal that carries timestamps, such
// as ext4's, supports questions this one cannot answer.
//
// # Reading, not replaying
//
// Nothing here applies a log record to anything. The package never modifies its
// input, and a recovered filesystem is a different artefact from the one that
// was seized.

// LSN is a log sequence number: the cycle the log was on and the basic block
// within it. Together they order every record the log holds, including records
// left over from a previous trip around it.
type LSN struct {
	Cycle uint32 `json:"cycle"`
	Block uint32 `json:"block"`
}

// newLSN splits a packed h_lsn.
func newLSN(packed uint64) LSN {
	return LSN{Cycle: uint32(packed >> 32), Block: uint32(packed)}
}

// Packed returns the LSN as the single 64-bit value the format stores.
func (l LSN) Packed() uint64 {
	return uint64(l.Cycle)<<32 | uint64(l.Block)
}

// Before reports whether l orders before other.
func (l LSN) Before(other LSN) bool {
	return l.Packed() < other.Packed()
}

// String renders an LSN the way xfs_logprint does, as cycle:block.
func (l LSN) String() string {
	return fmt.Sprintf("%d:%d", l.Cycle, l.Block)
}

// LogOperation is one region of one transaction, as framed by an
// xlog_op_header.
type LogOperation struct {
	// TransactionID is oh_tid, which groups regions belonging to the same
	// transaction. It is reused over the life of the log, so it identifies a
	// transaction only among records near each other.
	TransactionID uint32 `json:"transaction_id"`
	// ClientID is oh_clientid: LogClientTransaction for ordinary filesystem
	// work, LogClientLog for the log's own records.
	ClientID uint8 `json:"client_id"`
	// Flags is oh_flags, the LogOp* set.
	Flags       uint8  `json:"flags"`
	LengthBytes uint32 `json:"length_bytes"`
	// Payload is the region's bytes, present only when the scan was asked to
	// retain them. It aliases no other buffer and is safe to keep.
	Payload []byte `json:"-"`
}

// StartsTransaction reports whether this region carries a transaction header.
func (o LogOperation) StartsTransaction() bool { return o.Flags&LogOpStartTransaction != 0 }

// CommitsTransaction reports whether this region commits its transaction.
func (o LogOperation) CommitsTransaction() bool { return o.Flags&LogOpCommitTransaction != 0 }

// ContinuesIntoNextRecord reports whether this region is cut off at the end of
// its record and resumes in the next one.
func (o LogOperation) ContinuesIntoNextRecord() bool {
	return o.Flags&LogOpContinueTransaction != 0
}

// IsUnmountRecord reports whether this region is the record the kernel writes
// when a filesystem is unmounted cleanly.
func (o LogOperation) IsUnmountRecord() bool { return o.Flags&LogOpUnmountTransaction != 0 }

// LogRecord is one xlog record: a header and the operations it frames.
type LogRecord struct {
	LSN     LSN `json:"lsn"`
	TailLSN LSN `json:"tail_lsn"`
	// Cycle is h_cycle. It matches LSN.Cycle on an intact record, and is what
	// separates a live record from one left behind by an earlier pass over the
	// circular log.
	Cycle          uint32 `json:"cycle"`
	Version        uint32 `json:"version"`
	LengthBytes    uint32 `json:"length_bytes"`
	OperationCount uint32 `json:"operation_count"`
	PreviousBlock  uint32 `json:"previous_block"`
	// Format is h_fmt, which says what kind of machine wrote the log. It and
	// FilesystemUUID exist only on version 2 records.
	Format         uint32   `json:"format,omitempty"`
	FilesystemUUID [16]byte `json:"-"`
	// SizeBytes is h_size, the in-core log buffer size this record came out
	// of. It is what decides how many extension headers the record carries.
	SizeBytes uint32 `json:"size_bytes,omitempty"`

	// StartOffset and EndOffset locate the whole record, header included. They
	// include [Options.BaseOffset], so they are volume-absolute on a volume
	// opened at the default base and image-absolute on one opened with a base.
	StartOffset uint64 `json:"start_offset"`
	EndOffset   uint64 `json:"end_offset"`

	// ChecksumChecked is false on a filesystem whose log carries no checksum,
	// which is every v4 image. ChecksumValid is only meaningful when it is
	// true.
	ChecksumChecked bool   `json:"checksum_checked"`
	ChecksumValid   bool   `json:"checksum_valid"`
	Checksum        uint32 `json:"checksum"`

	Operations []LogOperation  `json:"operations,omitempty"`
	Anomalies  []ReportAnomaly `json:"anomalies,omitempty"`
}

// IsUnmountRecord reports whether this record is an unmount record. One at the
// head of the log means the filesystem was unmounted cleanly, which in turn
// means the image was not captured from a running or crashed system.
func (r LogRecord) IsUnmountRecord() bool {
	for _, operation := range r.Operations {
		if operation.IsUnmountRecord() {
			return true
		}
	}
	return false
}

// LogOptions configures a log scan.
//
// The zero value reads every record in the log, decodes the operation framing
// inside each, verifies checksums where the format has them, and keeps no
// payloads.
type LogOptions struct {
	// MaxRecords bounds how many records are returned. Zero means no bound.
	MaxRecords int
	// SkipOperations stops after the record headers. It avoids reading each
	// record's payload at all, which is much cheaper over a large log when only
	// the sequence is wanted.
	SkipOperations bool
	// RetainPayloads keeps each operation's bytes in LogOperation.Payload.
	// Without it the payload is decoded and dropped, because a full log holds
	// far more than a caller usually wants in memory at once.
	RetainPayloads bool
	// SkipChecksums leaves ChecksumChecked false rather than verifying each
	// record. Verification costs a CRC32c over the whole record.
	SkipChecksums bool
}

// LogScan is the result of reading the log, with what could not be read.
type LogScan struct {
	Records []LogRecord `json:"records"`
	// StartOffset and EndOffset bound the log region itself. They include
	// [Options.BaseOffset], like every other offset this package reports.
	StartOffset uint64 `json:"start_offset"`
	EndOffset   uint64 `json:"end_offset"`
	// Truncated says the scan stopped at MaxRecords rather than at the end of
	// the log, so Records is not the whole of it.
	Truncated bool `json:"truncated"`
	// ClearedBlocks counts the basic blocks holding a cleared record stamp:
	// a well-formed header with cycle zero, which mkfs.xfs writes across the
	// whole log so that the kernel's head-and-tail search has something to
	// read. They are not records and are not returned as any, but their number
	// says how much of the log has never been written to, which is the
	// difference between a log that was quiet and one whose records were
	// overwritten.
	ClearedBlocks uint64          `json:"cleared_blocks"`
	Anomalies     []ReportAnomaly `json:"anomalies,omitempty"`
}

// HasUnmountRecord reports whether the scan found a clean-unmount record.
func (s LogScan) HasUnmountRecord() bool {
	for _, record := range s.Records {
		if record.IsUnmountRecord() {
			return true
		}
	}
	return false
}

// LogRecords returns every log record in the volume, ordered by log sequence
// number.
//
// The log is circular, so the records it holds are not all from the same pass:
// a record whose cycle is lower than its neighbours' is a survivor from an
// earlier trip around and was overwritten in part. They are returned anyway,
// because a stale record is still something the filesystem wrote, and ordering
// by LSN puts every record in the sequence it was written in regardless.
//
// This does not recover the log. Nothing here is applied to the filesystem.
func (v *Volume) LogRecords(ctx context.Context) ([]LogRecord, error) {
	scan, err := v.LogRecordsWithOptions(ctx, LogOptions{})
	if err != nil {
		return nil, err
	}
	return scan.Records, nil
}

// LogRecordsWithOptions reads the log and reports what it could not read.
func (v *Volume) LogRecordsWithOptions(ctx context.Context, options LogOptions) (LogScan, error) {
	if v.IsClosed() {
		return LogScan{}, ErrVolumeClosed
	}
	if err := ctx.Err(); err != nil {
		return LogScan{}, err
	}
	if err := v.checkLogFeatures(); err != nil {
		return LogScan{}, err
	}

	start, end, err := v.logRegion()
	if err != nil {
		return LogScan{}, err
	}

	// The scan steps in volume-relative bytes, because that is the space the
	// log region and the volume bound are expressed in. Only what is reported
	// carries the base offset.
	scan := LogScan{
		StartOffset: v.absoluteOffset(uint64(start)),
		EndOffset:   v.absoluteOffset(uint64(end)),
	}

	// Every record begins on a basic block boundary, so a scan can step by
	// basic blocks and resynchronise on the magic after damage. That also finds
	// stale records the kernel's own head-and-tail search would step over,
	// which for forensics is the point.
	//
	// The two counters below bound the walk rather than its result. A crafted
	// log that holds no records at all still costs one step per basic block,
	// and a record cap never fires because nothing is ever found, so the steps
	// themselves have to be limited.
	steps := 0
	readFailures := 0

	for offset := start; offset+xlogHeaderSize <= end; {
		steps++
		if steps > maxLogScanBlocks {
			scan.Truncated = true
			scan.Anomalies = append(scan.Anomalies, ReportAnomaly{
				Code: "LOG_SCAN_LIMIT", Severity: SeverityHigh,
				Message: fmt.Sprintf("stopped after examining %d basic blocks; the log region "+
					"is larger than any real filesystem has", maxLogScanBlocks),
			})
			break
		}
		if err := ctx.Err(); err != nil {
			return scan, err
		}
		if options.MaxRecords > 0 && len(scan.Records) >= options.MaxRecords {
			scan.Truncated = true
			scan.Anomalies = append(scan.Anomalies, ReportAnomaly{
				Code: "LOG_RECORD_CAP_REACHED", Severity: SeverityLow,
				Message: fmt.Sprintf("stopped after %d log records", options.MaxRecords),
			})
			break
		}
		if len(scan.Records) >= maxLogRecords {
			scan.Truncated = true
			scan.Anomalies = append(scan.Anomalies, ReportAnomaly{
				Code: "LOG_RECORD_LIMIT", Severity: SeverityHigh,
				Message: fmt.Sprintf("the log holds more than %d records, which no real "+
					"filesystem produces; it is damaged or crafted", maxLogRecords),
			})
			break
		}

		record, consumed, readable, ok := v.readLogRecord(offset, end, options, &scan)
		if !readable {
			// Real damage is localised. A region that fails every read is one
			// the image does not actually contain, and following it to its
			// claimed end is unbounded work with nothing to find.
			readFailures++
			if readFailures > maxLogScanReadFailures {
				scan.Truncated = true
				scan.Anomalies = append(scan.Anomalies, ReportAnomaly{
					Code: "LOG_REGION_UNREADABLE", Severity: SeverityHigh,
					Message: fmt.Sprintf("%d consecutive unreadable blocks from offset %d; the "+
						"log region is not present in this image", readFailures, offset),
				})
				break
			}
			offset += diskBlockSize
			continue
		}
		readFailures = 0

		if !ok {
			offset += diskBlockSize
			continue
		}
		scan.Records = append(scan.Records, record)
		offset += consumed
	}

	// Ordering by LSN rather than by position puts the log in the sequence it
	// was written in, which is what the wrap makes the position not be.
	sort.SliceStable(scan.Records, func(i, j int) bool {
		if scan.Records[i].LSN.Packed() == scan.Records[j].LSN.Packed() {
			return scan.Records[i].StartOffset < scan.Records[j].StartOffset
		}
		return scan.Records[i].LSN.Before(scan.Records[j].LSN)
	})

	return scan, nil
}

// checkLogFeatures refuses a log framed in a way this parser does not
// understand, rather than decoding it into plausible nonsense.
func (v *Volume) checkLogFeatures() error {
	if v.sb == nil {
		return wrapParseError(0, "superblock", ErrInvalidSuperblock)
	}
	if unknown := v.sb.FeaturesLogIncompat &^ knownFeaturesLogIncompat; unknown != 0 {
		return fmt.Errorf("%w: unknown incompatible log feature bits 0x%08x",
			ErrUnsupportedFeatureFlag, unknown)
	}
	return nil
}

// logRegion returns the byte range the internal log occupies.
func (v *Volume) logRegion() (int64, int64, error) {
	if v.sb == nil {
		return 0, 0, wrapParseError(0, "superblock", ErrInvalidSuperblock)
	}
	if v.sb.JournalBlockNumber == 0 {
		return 0, 0, fmt.Errorf("%w: sb_logstart is zero, so the log is on a separate "+
			"device and this image does not contain it", ErrLogNotPresent)
	}
	if v.sb.JournalBlockCount == 0 {
		return 0, 0, fmt.Errorf("%w: sb_logblocks is zero, so the log has no length",
			ErrInvalidSuperblock)
	}

	// sb_logstart is a filesystem block number like any other: the allocation
	// group is packed into its high bits and has to be unpacked.
	start, err := v.fileSystemBlockOffset(v.sb.JournalBlockNumber)
	if err != nil {
		return 0, 0, fmt.Errorf("log start block %d: %w", v.sb.JournalBlockNumber, err)
	}

	length := int64(v.sb.JournalBlockCount) * int64(v.sb.BlockSize)
	end := start + length
	if end < start {
		return 0, 0, wrapParseError(start, "log_length", ErrInvalidSuperblock)
	}

	// sb_logblocks is attacker controlled, and a log that claims to run past
	// the end of the volume would otherwise be scanned to its claimed end: a
	// few bytes of superblock can ask for terabytes of stepping. Clamping to
	// the volume costs nothing on an intact image, where the log is inside it
	// by construction.
	if capacity := v.volumeCapacityBytes(); capacity != 0 && uint64(end) > capacity {
		if uint64(start) >= capacity {
			return 0, 0, fmt.Errorf("%w: the log starts past the end of the volume",
				ErrInvalidSuperblock)
		}
		end = int64(capacity)
	}
	return start, end, nil
}

// readLogRecord decodes the record beginning at offset.
//
// It returns how many bytes the record occupies so the caller can step past it;
// readable is false when the block could not be read at all, and ok is false
// when it was read but holds no record, in which case the caller resynchronises
// at the next basic block. The two are distinguished because a run of
// unreadable blocks means the log is not here, while a run of readable ones
// that are not records is ordinary slack space.
func (v *Volume) readLogRecord(offset, regionEnd int64, options LogOptions,
	scan *LogScan) (record LogRecord, consumed int64, readable bool, ok bool) {

	header := make([]byte, xlogHeaderSize)
	if err := v.readAt(header, offset); err != nil {
		return LogRecord{}, 0, false, false
	}

	magic, magicOK := readUint32BE(header, xlogOffsetMagic)
	if !magicOK || magic != xlogRecordMagic {
		return LogRecord{}, 0, true, false
	}

	// mkfs.xfs stamps a header into every basic block of a fresh log, carrying
	// cycle zero and no payload, so that the kernel's head-and-tail search
	// reads a well-formed block wherever it looks. The first real cycle is one
	// and cycles only ever climb, so cycle zero says this block has never held
	// a record. Returning these would bury the real records under thousands of
	// empty ones and fail a checksum that was never written; xfs_logprint
	// skips them for the same reason, calling them cleared blocks.
	if cycle, _ := readUint32BE(header, xlogOffsetCycle); cycle == 0 {
		scan.ClearedBlocks++
		return LogRecord{}, 0, true, false
	}

	lengthBytes, _ := readUint32BE(header, xlogOffsetLength)
	if lengthBytes > maxLogRecordPayloadBytes {
		scan.Anomalies = append(scan.Anomalies, ReportAnomaly{
			Code: "LOG_RECORD_LENGTH_IMPLAUSIBLE", Severity: SeverityHigh,
			Message: fmt.Sprintf("record at offset %d claims %d payload bytes", offset, lengthBytes),
		})
		return LogRecord{}, 0, true, false
	}

	packedLSN, _ := readUint64BE(header, xlogOffsetLSN)
	packedTail, _ := readUint64BE(header, xlogOffsetTailLSN)
	cycle, _ := readUint32BE(header, xlogOffsetCycle)
	version, _ := readUint32BE(header, xlogOffsetVersion)
	prevBlock, _ := readUint32BE(header, xlogOffsetPrevBlock)
	operationCount, _ := readUint32BE(header, xlogOffsetNumLogOps)

	record = LogRecord{
		LSN:            newLSN(packedLSN),
		TailLSN:        newLSN(packedTail),
		Cycle:          cycle,
		Version:        version,
		LengthBytes:    lengthBytes,
		OperationCount: operationCount,
		PreviousBlock:  prevBlock,
		StartOffset:    v.absoluteOffset(uint64(offset)),
	}

	// h_fmt, h_fs_uuid and h_size were added with version 2. On a version 1
	// record that space holds cycle data, not these fields.
	if version >= xlogVersion2 {
		record.Format, _ = readUint32BE(header, xlogOffsetFormat)
		copy(record.FilesystemUUID[:], header[xlogOffsetUUID:xlogOffsetUUID+16])
		record.SizeBytes, _ = readUint32BE(header, xlogOffsetSize)
	}

	headerBlocks := logHeaderBlocks(version, record.SizeBytes)
	payloadBlocks := int64(roundUpDiskBlocks(lengthBytes))
	consumed = (int64(headerBlocks) + payloadBlocks) * diskBlockSize

	if offset+consumed > regionEnd {
		scan.Anomalies = append(scan.Anomalies, ReportAnomaly{
			Code: "LOG_RECORD_OVERRUNS_LOG", Severity: SeverityMedium,
			Message: fmt.Sprintf("record at offset %d claims %d bytes, which runs past the "+
				"end of the log", offset, consumed),
		})
		return LogRecord{}, 0, true, false
	}
	record.EndOffset = v.absoluteOffset(uint64(offset + consumed))

	if options.SkipOperations && options.SkipChecksums {
		return record, consumed, true, true
	}

	// The extension headers carry cycle data for the part of the payload the
	// record header itself cannot describe. They are also part of what the
	// checksum covers.
	extensionHeaders := make([][]byte, 0, headerBlocks-1)
	for i := 1; i < headerBlocks; i++ {
		block := make([]byte, diskBlockSize)
		if err := v.readAt(block, offset+int64(i)*diskBlockSize); err != nil {
			record.Anomalies = append(record.Anomalies, ReportAnomaly{
				Code: "LOG_EXTENSION_HEADER_UNREADABLE", Severity: SeverityMedium,
				Message: err.Error(),
			})
			return record, consumed, true, true
		}
		extensionHeaders = append(extensionHeaders, block)
	}

	payloadOffset := offset + int64(headerBlocks)*diskBlockSize
	if capacity := v.volumeCapacityBytes(); capacity != 0 &&
		uint64(payloadOffset)+uint64(payloadBlocks*diskBlockSize) > capacity {
		record.Anomalies = append(record.Anomalies, ReportAnomaly{
			Code: "LOG_PAYLOAD_OUTSIDE_VOLUME", Severity: SeverityMedium,
			Message: fmt.Sprintf("record %s claims a payload running past the end of the volume",
				record.LSN),
		})
		return record, consumed, true, true
	}

	payload := make([]byte, payloadBlocks*diskBlockSize)
	if len(payload) > 0 {
		if err := v.readAt(payload, payloadOffset); err != nil {
			record.Anomalies = append(record.Anomalies, ReportAnomaly{
				Code: "LOG_PAYLOAD_UNREADABLE", Severity: SeverityMedium,
				Message: err.Error(),
			})
			return record, consumed, true, true
		}
	}

	// The checksum covers the payload as it lies on disk, before the cycle
	// stuffing is undone, which is the order the kernel wrote it in.
	if !options.SkipChecksums {
		v.verifyLogRecordChecksum(&record, header, extensionHeaders, payload[:lengthBytes])
	}

	if options.SkipOperations {
		return record, consumed, true, true
	}

	unpackLogCycleData(header, extensionHeaders, payload, lengthBytes)
	record.Operations = parseLogOperations(payload[:lengthBytes], operationCount,
		options.RetainPayloads, &record)

	return record, consumed, true, true
}

// logHeaderBlocks returns how many basic blocks a record's headers occupy.
//
// A version 2 record whose in-core buffer was larger than one cycle block needs
// extra headers to hold the rest of the cycle data, one per cycle block.
func logHeaderBlocks(version, sizeBytes uint32) int {
	if version < xlogVersion2 || sizeBytes <= xlogHeaderCycleSize {
		return 1
	}
	blocks := int(sizeBytes / xlogHeaderCycleSize)
	if sizeBytes%xlogHeaderCycleSize != 0 {
		blocks++
	}
	return blocks
}

// roundUpDiskBlocks converts a byte count to basic blocks, rounding up.
func roundUpDiskBlocks(bytes uint32) uint32 {
	return (bytes + diskBlockSize - 1) / diskBlockSize
}

// unpackLogCycleData undoes the stuffing the kernel applies before writing a
// record.
//
// On the way out, XFS overwrites the first four bytes of every basic block of
// the payload with the log's cycle number, and saves what was there in
// h_cycle_data. It is a torn-write detector: a block whose first word is not
// the expected cycle was never written. The cost is that the payload on disk is
// not the payload, and putting the saved words back is the first thing any
// reader has to do. Skip it and every operation header in the record decodes as
// nonsense.
func unpackLogCycleData(header []byte, extensionHeaders [][]byte, payload []byte, lengthBytes uint32) {
	blocks := int(roundUpDiskBlocks(lengthBytes))

	for block := 0; block < blocks; block++ {
		at := block * diskBlockSize
		if at+4 > len(payload) {
			return
		}

		var saved []byte
		if block < xlogCycleDataEntries {
			from := xlogOffsetCycleData + block*4
			if from+4 > len(header) {
				return
			}
			saved = header[from : from+4]
		} else {
			// Past the first cycle block the saved words live in the extension
			// headers, one header per cycle block, indexed from the record
			// header rather than from the first extension header.
			which := block/xlogCycleDataEntries - 1
			within := block % xlogCycleDataEntries
			if which < 0 || which >= len(extensionHeaders) {
				return
			}
			from := xlogExtOffsetCycleData + within*4
			if from+4 > len(extensionHeaders[which]) {
				return
			}
			saved = extensionHeaders[which][from : from+4]
		}
		copy(payload[at:at+4], saved)
	}
}

// verifyLogRecordChecksum checks h_crc.
//
// The kernel computes it over the record header with the checksum field
// zeroed, then each extension header, then the payload as written — that is,
// still carrying the stuffed cycle numbers. The stored value is
// little-endian, unlike every other multi-byte field in the record.
func (v *Volume) verifyLogRecordChecksum(record *LogRecord, header []byte,
	extensionHeaders [][]byte, payload []byte) {

	// Log checksums arrived with the v5 on-disk format. On a v4 filesystem the
	// field holds either zero or a debug value, and checking it would report
	// every record as corrupt.
	if v.sb == nil || v.sb.FormatVersion != sbFormatVersion5 {
		return
	}
	if len(header) < xlogHeaderStructSize {
		return
	}

	record.Checksum = binary.LittleEndian.Uint32(header[xlogOffsetChecksum : xlogOffsetChecksum+4])

	// A zero checksum means the record was written without one, not that it
	// failed. mkfs.xfs leaves the field zero on the unmount record it lays down
	// when it formats the log, and the kernel special-cases exactly this: it
	// treats a zero h_crc as valid even on a v5 filesystem. Reporting it as a
	// mismatch would put a corruption anomaly on every freshly made image.
	if record.Checksum == 0 {
		return
	}

	working := make([]byte, xlogHeaderStructSize)
	copy(working, header[:xlogHeaderStructSize])
	for i := 0; i < 4; i++ {
		working[xlogOffsetChecksum+i] = 0
	}

	table := crc32.MakeTable(crc32.Castagnoli)
	sum := crc32.Checksum(working, table)

	// How many extension headers lie on disk follows h_size, the log buffer
	// size, and is the same for every record in the log. How many the checksum
	// covers follows this record's own h_len. The two agree only while the
	// buffer is no larger than one header's worth of cycle data, so on a log
	// mounted with a bigger logbsize every short record would otherwise be
	// summed over extension headers that its checksum does not include.
	covered := (len(payload) + xlogHeaderCycleSize - 1) / xlogHeaderCycleSize
	for i := 1; i < covered && i-1 < len(extensionHeaders); i++ {
		extension := extensionHeaders[i-1]
		if len(extension) < xlogExtHeaderStructSize {
			return
		}
		sum = crc32.Update(sum, table, extension[:xlogExtHeaderStructSize])
	}
	sum = crc32.Update(sum, table, payload)

	record.ChecksumChecked = true
	record.ChecksumValid = sum == record.Checksum
	if !record.ChecksumValid {
		record.Anomalies = append(record.Anomalies, ReportAnomaly{
			Code: "LOG_RECORD_CRC_MISMATCH", Severity: SeverityMedium,
			Message: fmt.Sprintf("log record %s checksum is %#08x, computed %#08x",
				record.LSN, record.Checksum, sum),
		})
	}
}

// parseLogOperations walks the operation headers in an unpacked payload.
//
// operationCount is what the record header claims. It is used as a bound rather
// than trusted: the loop stops at whichever comes first, the claimed count or
// the end of the payload.
func parseLogOperations(payload []byte, operationCount uint32, retainPayloads bool,
	record *LogRecord) []LogOperation {

	limit := int(operationCount)
	if limit > maxLogOperationsPerRecord {
		limit = maxLogOperationsPerRecord
	}
	if limit <= 0 {
		return nil
	}

	// h_num_logops is read off the disk and would otherwise size an allocation
	// directly. Every operation needs at least its own header, so the payload
	// itself is the honest bound: a record claiming a million operations in
	// four kilobytes gets space for the few hundred that can exist.
	possible := len(payload)/xlogOpHeaderSize + 1
	if limit > possible {
		limit = possible
	}

	operations := make([]LogOperation, 0, limit)
	cursor := 0

	for index := 0; index < limit; index++ {
		if cursor+xlogOpHeaderSize > len(payload) {
			if index < int(operationCount) {
				record.Anomalies = append(record.Anomalies, ReportAnomaly{
					Code: "LOG_OPERATIONS_TRUNCATED", Severity: SeverityMedium,
					Message: fmt.Sprintf("record %s claims %d operations but the payload ends "+
						"after %d", record.LSN, operationCount, index),
				})
			}
			break
		}

		transactionID, _ := readUint32BE(payload, cursor+xlogOpOffsetTID)
		regionLength, _ := readUint32BE(payload, cursor+xlogOpOffsetLength)
		clientID := payload[cursor+xlogOpOffsetClientID]
		flags := payload[cursor+xlogOpOffsetFlags]

		cursor += xlogOpHeaderSize

		if int(regionLength) > len(payload)-cursor {
			record.Anomalies = append(record.Anomalies, ReportAnomaly{
				Code: "LOG_OPERATION_OVERRUNS_RECORD", Severity: SeverityMedium,
				Message: fmt.Sprintf("record %s operation %d claims %d bytes with %d left",
					record.LSN, index, regionLength, len(payload)-cursor),
			})
			break
		}

		operation := LogOperation{
			TransactionID: transactionID,
			ClientID:      clientID,
			Flags:         flags,
			LengthBytes:   regionLength,
		}
		if retainPayloads && regionLength > 0 {
			operation.Payload = append([]byte(nil), payload[cursor:cursor+int(regionLength)]...)
		}
		operations = append(operations, operation)

		cursor += int(regionLength)
	}

	return operations
}
