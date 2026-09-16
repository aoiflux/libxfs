// Command runs prints where a file's contents actually live on the medium.
//
// The disk offsets are already resolved through the allocation group XFS packs
// into every block number — scaling the raw block number by the block size
// would name a different place entirely on any image with more than one
// allocation group.
//
// They are volume-relative here, because the volume is opened at the default
// base offset. To print offsets into a larger image instead, open it with
// libxfs.OpenVolumeFromPathWithOptions and set Options.BaseOffset to where the
// partition begins.
//
// Alongside each disk offset is the run's file offset, which is where the run
// sits inside the file rather than on the medium.
package main

import (
	"context"
	"fmt"
	"log"
	"os"

	"github.com/aoiflux/libxfs"
)

func main() {
	if len(os.Args) < 3 {
		fmt.Printf("Usage: %s <xfs_volume_or_image> <path>\n", os.Args[0])
		fmt.Println("\nExample:")
		fmt.Println("  ./runs disk.img /var/log/syslog")
		os.Exit(1)
	}

	volume, err := libxfs.OpenVolumeFromPath(os.Args[1])
	if err != nil {
		log.Fatalf("Failed to open XFS volume: %v", err)
	}
	defer volume.Close()

	path := os.Args[2]
	ctx := context.Background()

	inodeNumber, err := volume.ResolveInodeByPath(path)
	if err != nil {
		log.Fatalf("Failed to resolve %q: %v", path, err)
	}
	inode, err := volume.OpenInode(inodeNumber)
	if err != nil {
		log.Fatalf("Failed to open inode %d: %v", inodeNumber, err)
	}

	fmt.Printf("=== %s ===\n", path)
	fmt.Printf("Inode:      %d\n", inodeNumber)
	fmt.Printf("Generation: %d\n", inode.Generation)
	fmt.Printf("Size:       %d bytes\n\n", inode.Size)

	runs, err := volume.DataRuns(ctx, inodeNumber)
	if err != nil {
		log.Fatalf("DataRuns failed: %v", err)
	}

	printRuns("Data fork", runs)

	attributeRuns, err := volume.AttributeRuns(ctx, inodeNumber)
	if err != nil {
		log.Fatalf("AttributeRuns failed: %v", err)
	}
	if len(attributeRuns) > 0 {
		fmt.Println()
		printRuns("Attribute fork", attributeRuns)
	}
}

func printRuns(label string, runs []libxfs.ByteRange) {
	fmt.Printf("%s: %d ranges\n", label, len(runs))
	allocated := uint64(0)

	for _, run := range runs {
		switch {
		case run.IsSparse && !run.IsUnwritten:
			// A hole occupies nothing and has no location to report.
			fmt.Printf("  hole       file=%-10d blocks=%-8d\n",
				run.FileOffset, run.NumberOfBlocks)
		case run.IsUnwritten:
			// Allocated but never written: it reads as zeros, and the blocks it
			// names may still hold whatever was there before.
			allocated += run.LengthBytes
			fmt.Printf("  unwritten  %d..%d (%d bytes) file=%d\n",
				run.StartOffset, run.EndOffset, run.LengthBytes, run.FileOffset)
		case run.EndOffset == 0:
			fmt.Printf("  UNRESOLVED block=%d blocks=%d — outside this volume\n",
				run.PhysicalBlockNumber, run.NumberOfBlocks)
		default:
			allocated += run.LengthBytes
			fmt.Printf("  written    %d..%d (%d bytes) file=%d\n",
				run.StartOffset, run.EndOffset, run.LengthBytes, run.FileOffset)
		}
	}
	fmt.Printf("  allocated on disk: %d bytes\n", allocated)
}
