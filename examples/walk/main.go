// Command walk enumerates every file and directory under a starting point,
// printing the full path, inode number and generation of each.
//
// The generation is what makes a later capture comparable: an inode number that
// comes back with a different generation is a different file that inherited the
// slot, not the same file modified.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"strconv"

	"github.com/aoiflux/libxfs"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Printf("Usage: %s <xfs_volume_or_image> [start_inode_or_path] [max_entries]\n", os.Args[0])
		fmt.Println("\nExamples:")
		fmt.Println("  ./walk disk.img")
		fmt.Println("  ./walk disk.img /home")
		fmt.Println("  ./walk disk.img 128 1000")
		os.Exit(1)
	}

	volume, err := libxfs.OpenVolumeFromPath(os.Args[1])
	if err != nil {
		log.Fatalf("Failed to open XFS volume: %v", err)
	}
	defer volume.Close()

	start := volume.Superblock().RootDirectoryInodeNumber
	if len(os.Args) >= 3 {
		if start, err = resolveStart(volume, os.Args[2]); err != nil {
			log.Fatalf("Failed to resolve %q: %v", os.Args[2], err)
		}
	}

	maxEntries := 0
	if len(os.Args) >= 4 {
		if maxEntries, err = strconv.Atoi(os.Args[3]); err != nil || maxEntries < 0 {
			log.Fatalf("Invalid max_entries %q", os.Args[3])
		}
	}

	fmt.Printf("=== XFS Walk (inode %d) ===\n\n", start)

	directories, files := 0, 0
	anomalies, err := volume.WalkWithOptions(context.Background(), start,
		libxfs.WalkOptions{MaxEntries: maxEntries},
		func(path string, parentInode uint64, entry libxfs.DirectoryEntry) error {
			kind := libxfs.DirEntryFileTypeName(entry.FileType)
			if entry.FileType == libxfs.DirEntryFileTypeDirectory {
				directories++
			} else {
				files++
			}
			fmt.Printf("%-60s inode=%-10d gen=%-10d parent=%-10d %s\n",
				path, entry.InodeNumber, entry.Generation, parentInode, kind)
			return nil
		})
	if err != nil {
		log.Fatalf("Walk failed: %v", err)
	}

	fmt.Printf("\nDirectories: %d\nFiles: %d\n", directories, files)

	// An empty anomaly list is the only evidence the listing is complete.
	if len(anomalies) == 0 {
		fmt.Println("No anomalies: every reachable inode was read.")
		return
	}
	fmt.Printf("\n%d anomalies — the listing is incomplete:\n", len(anomalies))
	for _, anomaly := range anomalies {
		fmt.Printf("  [%s] %s %s\n", anomaly.Severity, anomaly.Code, anomaly.Message)
	}
}

func resolveStart(volume *libxfs.Volume, selector string) (uint64, error) {
	if inode, err := strconv.ParseUint(selector, 10, 64); err == nil {
		return inode, nil
	}
	return volume.ResolveInodeByPath(selector)
}
