// Command log reads the XFS journal.
//
// The log is the filesystem's own record of what it changed, which makes it the
// fast path to "what moved since the last capture" — no directory walk needed.
// It is read here, never replayed.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"

	"github.com/aoiflux/libxfs"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Printf("Usage: %s <xfs_volume_or_image> [records|transactions|changes]\n", os.Args[0])
		fmt.Println("\nExamples:")
		fmt.Println("  ./log disk.img")
		fmt.Println("  ./log disk.img transactions")
		fmt.Println("  ./log disk.img changes")
		os.Exit(1)
	}

	volume, err := libxfs.OpenVolumeFromPath(os.Args[1])
	if err != nil {
		log.Fatalf("Failed to open XFS volume: %v", err)
	}
	defer volume.Close()

	superblock := volume.Superblock()
	if !superblock.HasInternalLog() {
		log.Fatal("This filesystem keeps its log on a separate device, " +
			"so the image does not contain it.")
	}

	fmt.Printf("Log: block %d, %d blocks, sector size %d\n\n",
		superblock.JournalBlockNumber, superblock.JournalBlockCount, superblock.LogSectorSize())

	mode := "records"
	if len(os.Args) >= 3 {
		mode = os.Args[2]
	}

	ctx := context.Background()
	switch mode {
	case "records":
		err = showRecords(ctx, volume)
	case "transactions":
		err = showTransactions(ctx, volume)
	case "changes":
		err = showChanges(ctx, volume)
	default:
		log.Fatalf("Unknown mode %q; use records, transactions or changes", mode)
	}

	if errors.Is(err, libxfs.ErrLogNotPresent) {
		log.Fatal("The log is not present in this image.")
	}
	if err != nil {
		log.Fatalf("Failed to read the log: %v", err)
	}
}

func showRecords(ctx context.Context, volume *libxfs.Volume) error {
	scan, err := volume.LogRecordsWithOptions(ctx, libxfs.LogOptions{})
	if err != nil {
		return err
	}

	fmt.Printf("=== %d log records ===\n\n", len(scan.Records))
	for _, record := range scan.Records {
		checksum := "not checked"
		if record.ChecksumChecked {
			checksum = "valid"
			if !record.ChecksumValid {
				checksum = "MISMATCH"
			}
		}
		fmt.Printf("lsn=%-12s tail=%-12s ops=%-5d bytes=%-8d offset=%-12d crc=%s\n",
			record.LSN, record.TailLSN, record.OperationCount, record.LengthBytes,
			record.StartOffset, checksum)
	}

	if scan.HasUnmountRecord() {
		fmt.Println("\nAn unmount record is present: this filesystem was unmounted cleanly,")
		fmt.Println("so the image was not captured from a running or crashed system.")
	}
	reportAnomalies(scan.Anomalies)
	return nil
}

func showTransactions(ctx context.Context, volume *libxfs.Volume) error {
	scan, err := volume.LogTransactionsWithOptions(ctx, libxfs.LogOptions{})
	if err != nil {
		return err
	}

	fmt.Printf("=== %d transactions from %d records ===\n\n",
		len(scan.Transactions), scan.RecordCount)

	for _, transaction := range scan.Transactions {
		state := "committed"
		if !transaction.Committed {
			// Intent, not change: this never took effect.
			state = "UNCOMMITTED"
		}
		fmt.Printf("tid=%#-10x lsn=%-12s %-12s items=%d\n",
			transaction.TransactionID, transaction.LSN, state, len(transaction.Items))

		for _, item := range transaction.Items {
			switch {
			case item.Buffer != nil:
				fmt.Printf("    buffer      %d..%d (%d basic blocks)\n",
					item.Buffer.StartOffset, item.Buffer.EndOffset, item.Buffer.BlockCount)
			case item.Inode != nil:
				fmt.Printf("    inode       %d at offset %d\n",
					item.Inode.InodeNumber, item.Inode.InodeLocation)
			case item.InodeChunk != nil:
				fmt.Printf("    new inodes  ag=%d block=%d count=%d generation=%d\n",
					item.InodeChunk.AllocationGroup, item.InodeChunk.GroupBlock,
					item.InodeChunk.InodeCount, item.InodeChunk.Generation)
			case item.ExtentFree != nil:
				fmt.Printf("    free        %d extents (id %#x)\n",
					len(item.ExtentFree.Extents), item.ExtentFree.ID)
				for _, extent := range item.ExtentFree.Extents {
					fmt.Printf("                  %d..%d\n", extent.StartOffset, extent.EndOffset)
				}
			default:
				fmt.Printf("    %s\n", item.TypeName)
			}
		}
	}

	reportAnomalies(scan.Anomalies)
	return nil
}

func showChanges(ctx context.Context, volume *libxfs.Volume) error {
	ranges, err := volume.ChangedByteRanges(ctx)
	if err != nil {
		return err
	}
	inodes, err := volume.ChangedInodes(ctx)
	if err != nil {
		return err
	}

	total := uint64(0)
	fmt.Printf("=== %d changed byte ranges ===\n\n", len(ranges))
	for _, byteRange := range ranges {
		total += byteRange.LengthBytes
		fmt.Printf("%d..%d (%d bytes)\n",
			byteRange.StartOffset, byteRange.EndOffset, byteRange.LengthBytes)
	}
	fmt.Printf("\nTotal: %d bytes across %d ranges\n", total, len(ranges))

	fmt.Printf("\n=== %d changed inodes ===\n", len(inodes))
	for _, inode := range inodes {
		fmt.Printf("%d\n", inode)
	}

	fmt.Println("\nThe log holds recent history only, so this is what changed lately,")
	fmt.Println("never proof that anything else did not.")
	return nil
}

func reportAnomalies(anomalies []libxfs.ReportAnomaly) {
	if len(anomalies) == 0 {
		return
	}
	fmt.Printf("\n%d anomalies:\n", len(anomalies))
	for _, anomaly := range anomalies {
		fmt.Printf("  [%s] %s %s\n", anomaly.Severity, anomaly.Code, anomaly.Message)
	}
}
