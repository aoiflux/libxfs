# libxfs Examples

This directory contains runnable examples for libxfs, modeled after the libntfs
examples layout.

## Examples

### 1. basic - Volume Information and Root Inode Summary

Opens an XFS volume/image, prints superblock fields, shows root inode metadata,
and attempts to list root inode extended attributes.

```bash
# Linux
cd examples/basic
go run . /dev/sda1

# Disk image
go run . ../../disk.img
```

### 2. traverse - Recursive Traversal From a Selected Folder

Traverses the file system starting at a selected folder (inode number or
absolute path), to a bounded depth. All directory formats are supported:
short-form, block, leaf, node and btree.

For an unbounded traversal with full paths, use the `walk` example instead.

```bash
cd examples/traverse
go run . ../../disk.img /
go run . ../../disk.img 128
go run . ../../disk.img /home 4
```

### 3. xattrs - List Extended Attributes for an Inode

Lists decoded extended attributes (short-form and block-based) for one inode.

```bash
cd examples/xattrs
go run . ../../disk.img 128
```

### 4. inode_read - Read Data From a Specific Inode (Utility)

Opens a specific inode and reads data from offset 0 (default 1024 bytes).

```bash
cd examples/inode_read
go run . ../../disk.img 128
go run . ../../disk.img 128 4096
```

### 5. extract - Extract a File by XFS Path

Reads file content from an absolute path inside the XFS volume and writes it to
an output file on the host.

```bash
cd examples/extract
go run . ../../disk.img /etc/hosts
go run . ../../disk.img /etc/hosts ./hosts.txt
```

### 6. fragmentation - Analyze File Fragmentation

Shows fragmentation metrics for a file inode or absolute path, including logical
holes and physical fragment runs.

```bash
cd examples/fragmentation
go run . ../../disk.img 128
go run . ../../disk.img /carvey/go.mod
```

### 7. forensics - Scan Active and Deleted Directory Records

Scans a directory inode/path and prints active entries, deleted slots, and
carved deleted name candidates with confidence levels.

```bash
cd examples/forensics
go run . ../../disk.img 128
go run . ../../disk.img /carvey
```

### 8. report - Structured Forensic Report

Builds a combined report with volume metadata, per-inode details, and directory
artifact records. The example prints a short human-readable summary to stderr
and emits pretty JSON to stdout.

The document opens with `schema_version`, which says which shape the rest is in,
and carries the producing library release under `provenance.library_version`.
Read the schema version before interpreting anything nested.

```bash
cd examples/report
go run . ../../disk.img
go run . ../../disk.img /carvey 500
go run . ../../disk.img / 500 strict
```


### 9. walk - Recursive Enumeration With Paths and Generations

Walks every entry under a starting point, printing the full path, inode number,
generation and parent inode of each. The generation is what tells a later
capture whether an inode number still names the same file.

```bash
cd examples/walk
go run . ../../disk.img
go run . ../../disk.img /home
go run . ../../disk.img 128 1000
```

### 10. runs - Where a File Lives on the Medium

Prints the byte ranges a file occupies, with holes, unwritten extents and
written data distinguished. The offsets already account for the allocation group
XFS packs into every block number.

Each run is printed with both of its positions: where it sits on the medium and
`FileOffset`, where it sits inside the file. When the image holds a partition
table rather than a bare filesystem, open with `OpenVolumeFromPathWithOptions`
and set `Options.BaseOffset` to the partition start, so the reported medium
offsets are image-absolute.

```bash
cd examples/runs
go run . ../../disk.img /var/log/syslog
```

### 11. log - Reading the XFS Journal

Reads the log at three levels: the record sequence, the reassembled
transactions with their items, and the changed byte ranges and inodes those
imply. Requires an internal log.

```bash
cd examples/log
go run . ../../disk.img
go run . ../../disk.img transactions
go run . ../../disk.img changes
```

## Building Examples

```bash
cd examples/basic
go build

cd ../traverse
go build

cd ../xattrs
go build

cd ../inode_read
go build

cd ../extract
go build

cd ../fragmentation
go build

cd ../forensics
go build

cd ../report
go build

cd ../dirscan
go build

cd ../completeness
go build

cd ../walk
go build

cd ../runs
go build

cd ../log
go build
```

## dirscan

Scans one directory with best-effort recovery enabled, which keeps whatever
parsed when a block is damaged instead of failing the whole scan.

```bash
cd dirscan
go run . disk.img /var/log
go run . disk.img 128 5000
```

Output separates verified active entries from carved deleted candidates, and
prints the evidence behind each candidate's confidence. Carved records are
probabilistic and must never be presented as fact.

## completeness

Reconciles a walk of the directory tree against every inode the filesystem has
allocated, and lists the ones no directory reaches: files deleted while still
open, and files whose directory entry was lost.

```bash
cd completeness
go run . disk.img
go run . disk.img -json
go run . disk.img -read ./recovered
```

The summary ends in a verdict. `balanced` means every allocated inode was
accounted for, from three sources the filesystem maintains independently, and
the file listing can be presented as complete. Anything else means it cannot,
and the anomalies say why.

Unreachable files are readable exactly like any other: an unlinked inode keeps
its extents until the last reference to it goes away, so on an image captured
while the file was open the data is entirely intact. `-read` writes each one out
by inode number.

## Important: Windows Raw Drive Access

On Windows, accessing raw drives requires:

1. Administrator privileges
2. Correct path format (for example: \\.\C:)

Common errors:

- Access is denied: run terminal as Administrator
- The system cannot find the file specified: use \\.\X: format, not X: or X:\
- Failed to parse XFS volume: ensure target is actually XFS
