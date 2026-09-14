package libxfs

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// Walking the directory tree.
//
// Discovery is sequential by necessity: a directory has to be read before its
// children are known. It is also the only part of a tree traversal that must be
// ordered, since everything downstream — reports, diffs between two captures —
// depends on two runs over the same image producing the same sequence.
//
// One traversal serves both the exported walk and the report's own inode
// discovery, so the two cannot disagree about what a volume contains.

// ErrSkipDirectory tells [Volume.Walk] not to descend into the directory just
// visited. Returning it for anything other than a directory does nothing.
//
// It is the only error a [WalkFunc] can return without ending the walk.
var ErrSkipDirectory = errors.New("libxfs: skip directory")

// WalkFunc is called once for each entry a walk discovers.
//
// path is the entry's full path from the walk root. parentInode is the
// directory that named it, which for a hard-linked file is the one reached
// first rather than the only one. entry carries the name, inode number and file
// type from the directory itself, plus the target inode's Generation, which the
// walk fills because it has to open the inode anyway.
//
// Returning [ErrSkipDirectory] prunes the subtree. Any other error ends the
// walk and is returned to the caller.
type WalkFunc func(path string, parentInode uint64, entry DirectoryEntry) error

// WalkOptions configures [Volume.WalkWithOptions].
//
// The zero value walks the whole tree, keeping going past anything it cannot
// read and reporting it afterwards.
type WalkOptions struct {
	// RootPath is the path the walk root is reported as. It defaults to "/".
	RootPath string

	// MaxEntries bounds how many inodes are visited, counting the walk root,
	// which is visited but not passed to the callback. A cap of n therefore
	// yields at most n-1 calls. Zero means no bound.
	//
	// The count is the same one ReportOptions.MaxEntries applies, so a walk and
	// a report given the same cap stop at the same place.
	//
	// A walk that stops at the cap reports a MAX_ENTRIES_REACHED anomaly, so a
	// truncated walk is never mistaken for a complete one.
	MaxEntries int

	// Strict ends the walk with an error at the first inode that cannot be
	// opened or directory that cannot be listed, instead of recording an
	// anomaly and carrying on.
	//
	// Leave it false to recover as much of a damaged image as possible. Set it
	// when a missing subtree would be read as evidence of absence — comparing
	// two captures, for instance, where an unreadable directory would otherwise
	// look like every file under it had been deleted.
	Strict bool
}

// Walk visits every entry reachable from rootInode, depth first, in a
// deterministic order.
//
// The root itself is not visited: the caller already has it. Siblings are
// visited in name order, and an inode reachable by more than one path is
// visited once, under whichever path the walk reached first. Two walks of the
// same image therefore produce the same sequence, which is what lets one
// capture be compared against another.
//
// Unreadable inodes and directories are skipped rather than fatal; use
// [Volume.WalkWithOptions] to learn about them or to refuse them outright.
func (v *Volume) Walk(ctx context.Context, rootInode uint64, fn WalkFunc) error {
	_, err := v.WalkWithOptions(ctx, rootInode, WalkOptions{}, fn)
	return err
}

// WalkRoot walks from the filesystem's root directory.
func (v *Volume) WalkRoot(ctx context.Context, fn WalkFunc) error {
	if v.sb == nil {
		return wrapParseError(0, "superblock", ErrInvalidSuperblock)
	}
	return v.Walk(ctx, v.sb.RootDirectoryInodeNumber, fn)
}

// WalkWithOptions walks the tree and reports what it could not read.
//
// The returned anomalies describe inodes that would not open, directories that
// would not list, and a cap that was reached — the places where the walk is
// incomplete. An empty slice is the only evidence that it is not.
func (v *Volume) WalkWithOptions(ctx context.Context, rootInode uint64, options WalkOptions,
	fn WalkFunc) ([]ReportAnomaly, error) {

	if v.IsClosed() {
		return nil, ErrVolumeClosed
	}
	if fn == nil {
		return nil, fmt.Errorf("%w: walk function is nil", ErrInvalidPath)
	}

	rootPath := options.RootPath
	if rootPath == "" {
		rootPath = "/"
	}

	return v.walkTree(ctx, rootInode, rootPath, options.MaxEntries, options.Strict,
		func(visit *walkVisit) error {
			if visit.isRoot {
				return nil
			}
			return fn(visit.path, visit.parentInode, visit.entry)
		})
}

// walkVisit is one inode reached by the traversal.
type walkVisit struct {
	inode       uint64
	path        string
	parentInode uint64
	// entry is the directory entry that named this inode, and is the zero value
	// for the walk root, which no entry names.
	entry       DirectoryEntry
	isDirectory bool
	isRoot      bool
}

// walkTree is the one depth-first traversal in the package.
//
// It is shared by [Volume.Walk] and by the report's inode discovery so that a
// report and a walk can never disagree about which inodes a volume holds, or
// about the order they come in.
//
// visit is called for the root and then for every entry. Returning
// [ErrSkipDirectory] prunes that subtree; any other error stops the walk.
func (v *Volume) walkTree(ctx context.Context, rootInode uint64, rootPath string,
	maxEntries int, strict bool, visit func(*walkVisit) error) ([]ReportAnomaly, error) {

	var anomalies []ReportAnomaly

	// An explicit stack rather than recursion: a crafted image can nest
	// directories as deeply as it likes, and the visited set below is the only
	// thing that has to grow with the tree.
	stack := []walkVisit{{
		inode:       rootInode,
		path:        rootPath,
		parentInode: rootInode,
		isRoot:      true,
	}}
	visited := make(map[uint64]bool, reportInitialCapacity)
	count := 0

	for len(stack) > 0 {
		if err := ctx.Err(); err != nil {
			return anomalies, err
		}
		if maxEntries > 0 && count >= maxEntries {
			anomalies = append(anomalies, ReportAnomaly{
				Code: "MAX_ENTRIES_REACHED", Severity: SeverityLow,
				Message: fmt.Sprintf("report entry cap reached (%d)", maxEntries),
			})
			break
		}

		item := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		// Keyed on inode number, so a file with two names is visited once. It
		// is also what stops a directory loop from running forever.
		if visited[item.inode] {
			continue
		}
		visited[item.inode] = true

		inode, err := v.OpenInode(item.inode)
		if err != nil {
			anomaly := ReportAnomaly{
				Code: "INODE_OPEN_FAILED", Severity: SeverityMedium,
				Message: err.Error(), Path: item.path, Inode: item.inode,
			}
			anomalies = append(anomalies, anomaly)
			if strict {
				return anomalies, fmt.Errorf("%s: %w", item.path, err)
			}
			continue
		}

		item.isDirectory = inode.IsDirectory()
		// The walk has the inode open regardless, so the generation costs
		// nothing here and is unobtainable from the directory entry alone.
		item.entry.Generation = inode.Generation
		count++

		if err := visit(&item); err != nil {
			if errors.Is(err, ErrSkipDirectory) {
				continue
			}
			return anomalies, err
		}

		if !item.isDirectory {
			continue
		}

		// Entries recovered before a failure are deliberately discarded here: a
		// partial listing would put some of a directory's children in the walk
		// and silently omit the rest, which reads as deletion rather than as
		// damage. The anomaly says the subtree is incomplete instead.
		entries, listErr := v.ListDirectoryEntries(item.inode)
		if listErr != nil {
			anomaly := ReportAnomaly{
				Code: "DIRECTORY_LIST_FAILED", Severity: SeverityMedium,
				Message: listErr.Error(), Path: item.path, Inode: item.inode,
			}
			anomalies = append(anomalies, anomaly)
			if strict {
				return anomalies, fmt.Errorf("%s: %w", item.path, listErr)
			}
			continue
		}

		sort.Slice(entries, func(i, j int) bool {
			if entries[i].Name == entries[j].Name {
				return entries[i].InodeNumber < entries[j].InodeNumber
			}
			return entries[i].Name < entries[j].Name
		})

		// Pushed in reverse so the stack pops them in ascending name order.
		// This is what makes the traversal deterministic, and therefore what
		// makes two captures of the same tree comparable.
		for i := len(entries) - 1; i >= 0; i-- {
			entry := entries[i]
			if entry.Name == "." || entry.Name == ".." {
				continue
			}
			stack = append(stack, walkVisit{
				inode:       entry.InodeNumber,
				path:        joinPath(item.path, entry.Name),
				parentInode: item.inode,
				entry:       entry,
			})
		}
	}
	return anomalies, nil
}
