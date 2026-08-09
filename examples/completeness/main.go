// Command completeness reconciles a directory walk against every inode an XFS
// volume has allocated, and lists the ones no directory reaches.
//
// A file listing on its own cannot be told apart from an incomplete one. This
// checks the walk against the filesystem's own inode accounting, from three
// places that are maintained separately, and reports both the verdict and the
// inodes the walk could not reach: files deleted while still open, and files
// whose directory entry was lost.
//
//	./completeness disk.img            # summary and orphans
//	./completeness disk.img -json      # the full report
//	./completeness disk.img -read out  # also extract each orphan's contents
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"github.com/aoiflux/libxfs"
)

func main() {
	emitJSON := flag.Bool("json", false, "write the full report as JSON to stdout")
	extractDir := flag.String("read", "", "extract each unreachable file's contents into this directory")
	maxOrphans := flag.Int("max-orphans", 0, "describe at most this many unreachable inodes (0 for all)")
	bestEffort := flag.Bool("best-effort", false,
		"fall back to scanning an allocation group whose inode b-tree cannot be walked")
	flag.Parse()

	if flag.NArg() < 1 {
		fmt.Fprintf(os.Stderr, "Usage: %s [flags] <xfs_volume_or_image>\n", os.Args[0])
		flag.PrintDefaults()
		os.Exit(1)
	}

	volume, err := libxfs.OpenVolumeFromPath(flag.Arg(0))
	if err != nil {
		log.Fatalf("failed to open the volume: %v", err)
	}
	defer volume.Close()

	report, err := volume.InodeCompletenessReport(context.Background(), libxfs.InodeCompletenessOptions{
		MaxOrphans:  *maxOrphans,
		Enumeration: libxfs.InodeEnumerationOptions{BestEffort: *bestEffort, VerifyFreeInodeBtree: true},
	})
	if err != nil {
		log.Fatalf("failed to reconcile the volume: %v", err)
	}

	if *emitJSON {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		if err := encoder.Encode(report); err != nil {
			log.Fatalf("failed to encode the report: %v", err)
		}
		return
	}

	fmt.Print(report.Summary())

	if len(report.Anomalies) > 0 {
		fmt.Println("\nAnomalies:")
		for _, anomaly := range report.Anomalies {
			fmt.Printf("  [%s] %s: %s\n", anomaly.Severity, anomaly.Code, anomaly.Message)
		}
	}

	if len(report.Orphans) == 0 {
		fmt.Println("\nNo unreachable inodes: every allocated inode is named by a directory.")
		return
	}

	fmt.Printf("\nUnreachable inodes (%d):\n", len(report.Orphans))
	for _, orphan := range report.Orphans {
		fmt.Printf("  inode %-10d %-13s %-10s %10d bytes  links=%d%s\n",
			orphan.InodeNumber,
			orphan.Class,
			orphan.Type,
			orphan.Size,
			orphan.NumberOfLinks,
			orphanLocation(orphan),
		)
	}

	if *extractDir != "" {
		extractOrphans(volume, report.Orphans, *extractDir)
	}
}

// orphanLocation describes whatever is known about where an unreachable inode
// belonged, which is often nothing.
func orphanLocation(orphan libxfs.RecoverableInode) string {
	switch {
	case orphan.RecoveredPath != "":
		return fmt.Sprintf("  in orphaned directory %d at %s", orphan.RecoveredPathRoot, orphan.RecoveredPath)
	case orphan.ParentPath != "":
		return fmt.Sprintf("  parent %s", orphan.ParentPath)
	case orphan.Class == libxfs.InodeClassUnlinked:
		return fmt.Sprintf("  unlinked chain %d", orphan.UnlinkedBucket)
	default:
		return ""
	}
}

// extractOrphans writes each unreachable regular file's contents out.
//
// An unlinked inode keeps its extents until the last reference to it goes away,
// so on an image captured while the file was open the data is entirely intact.
func extractOrphans(volume *libxfs.Volume, orphans []libxfs.RecoverableInode, directory string) {
	if err := os.MkdirAll(directory, 0o755); err != nil {
		log.Fatalf("failed to create %s: %v", directory, err)
	}

	written := 0
	for _, orphan := range orphans {
		if orphan.Type != "file" || orphan.Size == 0 {
			continue
		}
		data, err := volume.ReadFileData(orphan.InodeNumber)
		if err != nil {
			fmt.Fprintf(os.Stderr, "inode %d: %v\n", orphan.InodeNumber, err)
			continue
		}
		name := filepath.Join(directory, fmt.Sprintf("inode-%d.bin", orphan.InodeNumber))
		if err := os.WriteFile(name, data, 0o644); err != nil {
			fmt.Fprintf(os.Stderr, "inode %d: %v\n", orphan.InodeNumber, err)
			continue
		}
		written++
	}
	fmt.Printf("\nExtracted %d unreachable files into %s\n", written, directory)
}
