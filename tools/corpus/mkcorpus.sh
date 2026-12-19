#!/usr/bin/env bash
#
# mkcorpus.sh - build a corpus of real XFS images spanning every directory
# format, so that libxfs's directory walk can be diffed against ground truth.
#
# Synthetic fixtures only prove the parser agrees with the author's reading of
# the format. These images come from mkfs.xfs, which is the only way to catch a
# misunderstanding shared by both the parser and its fixtures.
#
# Must run as root on Linux with xfsprogs and loop-mount support:
#
#	sudo ./mkcorpus.sh              # build every case
#	sudo ./mkcorpus.sh sf node      # build named cases only
#
# Output, one directory per case under $CORPUS_ROOT:
#
#	<case>/image.img      the filesystem
#	<case>/geometry.txt   xfs_info + mkfs version, for provenance
#	<case>/mkfs.args      the exact mkfs.xfs arguments used
#
# Oracles are produced separately by oracle_mount.sh and oracle_xfsdb.sh, so
# that image construction and ground-truth extraction stay independent.

set -euo pipefail

CORPUS_ROOT="${CORPUS_ROOT:-/var/tmp/libxfs-corpus}"
MOUNTPOINT="${MOUNTPOINT:-/mnt/libxfs-corpus}"
IMAGE_SIZE="${IMAGE_SIZE:-320M}"

# Every timestamp in the corpus is pinned so that images are reproducible and
# the oracle's mtimes are stable across rebuilds.
FIXED_TIME="2023-11-14 22:13:20 UTC"

CASE_NAME=""
IMAGE_PATH=""

# EXPECT_REPAIR_FINDINGS marks a case whose image is deliberately not something
# xfs_repair would call clean. Only the orphan case sets it: an inode that was
# deleted while still open is exactly what xfs_repair exists to reclaim, so it
# reports one, and requiring a clean report would make the case impossible to
# build.
EXPECT_REPAIR_FINDINGS=0

log() { printf '  %s\n' "$*" >&2; }
die() { printf 'mkcorpus: %s\n' "$*" >&2; exit 1; }

require_root() {
	[ "$(id -u)" -eq 0 ] || die "must run as root (loop mount is required)"
}

require_tools() {
	local missing=()
	for tool in mkfs.xfs xfs_db xfs_info xfs_io xfs_freeze xfs_logprint setfattr truncate mknod; do
		command -v "$tool" >/dev/null 2>&1 || missing+=("$tool")
	done
	[ ${#missing[@]} -eq 0 ] || die "missing tools: ${missing[*]} (apt install xfsprogs attr)"
}

# begin_case creates and mounts a fresh image for a case.
# Usage: begin_case <name> [mkfs args...]
begin_case() {
	CASE_NAME="$1"; shift
	local dir="$CORPUS_ROOT/$CASE_NAME"

	# A previous run that died mid-case leaves the image mounted, and deleting
	# the case directory underneath a live mount would destroy the host's view
	# of it rather than the image's.
	if mountpoint -q "$MOUNTPOINT" 2>/dev/null; then
		umount "$MOUNTPOINT"
	fi

	rm -rf "$dir"
	mkdir -p "$dir"
	IMAGE_PATH="$dir/image.img"
	EXPECT_REPAIR_FINDINGS=0

	truncate -s "$IMAGE_SIZE" "$IMAGE_PATH"
	printf '%s\n' "$*" > "$dir/mkfs.args"

	# v4 images make mkfs emit a deprecation notice on stderr; it is not an
	# error and must not abort the build. Output is captured rather than piped
	# so that mkfs's own exit status survives: filtering it through a pipe hides
	# a real failure behind grep's status, and the next thing to go wrong is
	# then the mount, which reports only "bad superblock" and says nothing about
	# why there is no filesystem there.
	if ! mkfs.xfs -q -f "$@" "$IMAGE_PATH" > "$dir/mkfs.log" 2>&1; then
		grep -v 'deprecated' "$dir/mkfs.log" >&2 || true
		die "case $CASE_NAME: mkfs.xfs rejected these options: $*"
	fi
	grep -v 'deprecated' "$dir/mkfs.log" >&2 || true

	mkdir -p "$MOUNTPOINT"

	# CASE_MOUNT_OPTIONS lets a case ask for mount options that change what
	# reaches the image rather than how it is formatted. It is consumed here and
	# cleared, so it applies to exactly the case that set it and cannot leak
	# into the next one through a shared global.
	local options="loop"
	if [ -n "${CASE_MOUNT_OPTIONS:-}" ]; then
		options="loop,$CASE_MOUNT_OPTIONS"
		printf '%s\n' "$CASE_MOUNT_OPTIONS" > "$dir/mount.options"
	fi
	CASE_MOUNT_OPTIONS=""

	mount -o "$options" "$IMAGE_PATH" "$MOUNTPOINT"
	log "case $CASE_NAME: mounted ($options)"
}

# end_case pins timestamps, unmounts, and records geometry.
end_case() {
	local dir="$CORPUS_ROOT/$CASE_NAME"

	# Pin every timestamp, deepest first, so that setting a child's mtime does
	# not perturb the parent directory afterwards.
	find "$MOUNTPOINT" -depth -exec touch -h -d "$FIXED_TIME" {} + 2>/dev/null || true

	sync
	{
		printf '# mkfs.xfs: '; mkfs.xfs -V
		printf '# case: %s\n' "$CASE_NAME"
		xfs_info "$MOUNTPOINT"
	} > "$dir/geometry.txt" 2>&1

	umount "$MOUNTPOINT"

	# A corpus image that does not pass xfs_repair is not ground truth, except
	# where the case exists precisely to hold something xfs_repair would clean
	# up. The report is kept either way, so what it found stays reviewable.
	if ! xfs_repair -n "$IMAGE_PATH" >"$dir/repair.txt" 2>&1; then
		if [ "$EXPECT_REPAIR_FINDINGS" -eq 0 ]; then
			die "case $CASE_NAME: xfs_repair -n reported problems (see $dir/repair.txt)"
		fi
		log "case $CASE_NAME: xfs_repair -n reported the expected findings (see $dir/repair.txt)"
	fi

	sha256sum "$IMAGE_PATH" | awk '{print $1}' > "$dir/image.sha256"
	log "case $CASE_NAME: done"
}

# ---------------------------------------------------------------------------
# Proto-built cases
#
# mkfs.xfs -p populates a filesystem through userspace libxfs, without ever
# mounting it. That is the only way to build a v4 image on a kernel compiled
# without CONFIG_XFS_SUPPORT_V4, and v4 images are exactly the ones a forensic
# library is most likely to meet in the wild.
#
# Proto format: a boot-file name, a "blocks inodes" line that XFS ignores, then
# the root directory's mode line followed by its entries, each directory
# terminated by "$".
# ---------------------------------------------------------------------------

PROTO_SOURCE_DIR=/var/tmp/libxfs-proto-src

prepare_proto_sources() {
	rm -rf "$PROTO_SOURCE_DIR"
	mkdir -p "$PROTO_SOURCE_DIR"
	: > "$PROTO_SOURCE_DIR/empty"
	repeat_byte 'A' 64 > "$PROTO_SOURCE_DIR/small"
}

# proto_fill_dir emits proto entries for $2 empty files named <prefix>NNN.
proto_fill_dir() {
	local prefix="$1" count="$2"
	seq -w 0 $((count - 1)) | sed "s|^|$prefix|; s|\$| ---644 0 0 $PROTO_SOURCE_DIR/empty|"
}

# begin_proto_case builds and populates an image in one mkfs.xfs invocation.
# The proto description is read from stdin.
begin_proto_case() {
	CASE_NAME="$1"; shift
	local dir="$CORPUS_ROOT/$CASE_NAME"

	rm -rf "$dir"
	mkdir -p "$dir"
	IMAGE_PATH="$dir/image.img"
	prepare_proto_sources

	cat > "$dir/proto.txt"
	truncate -s "$IMAGE_SIZE" "$IMAGE_PATH"
	printf '%s -p proto.txt\n' "$*" > "$dir/mkfs.args"

	if ! mkfs.xfs -q -f "$@" -p "$dir/proto.txt" "$IMAGE_PATH" > "$dir/mkfs.log" 2>&1; then
		grep -v 'deprecated' "$dir/mkfs.log" >&2 || true
		die "case $CASE_NAME: mkfs.xfs rejected these options: $*"
	fi
	grep -v 'deprecated' "$dir/mkfs.log" >&2 || true

	# Geometry comes from xfs_db rather than xfs_info: a v4 image cannot be
	# mounted on this kernel, and xfs_info needs a mount point.
	{
		printf '# mkfs.xfs: '; mkfs.xfs -V
		printf '# case: %s (proto built, never mounted)\n' "$CASE_NAME"
		xfs_db -r -c "sb 0" -c "p" "$IMAGE_PATH"
	} > "$dir/geometry.txt" 2>&1

	if ! xfs_repair -n "$IMAGE_PATH" >"$dir/repair.txt" 2>&1; then
		die "case $CASE_NAME: xfs_repair -n reported problems (see $dir/repair.txt)"
	fi
	sha256sum "$IMAGE_PATH" | awk '{print $1}' > "$dir/image.sha256"
	log "case $CASE_NAME: done (proto)"
}

# fill_dir creates $3 empty entries named <prefix>NNNNNN in directory $1.
# Names are batched through xargs because a shell loop per file is the single
# slowest thing in this script.
fill_dir() {
	local dir="$1" prefix="$2" count="$3" start="${4:-0}"
	mkdir -p "$dir"
	seq -w "$start" $((start + count - 1)) \
		| sed "s|^|$dir/$prefix|" \
		| tr '\n' '\0' \
		| xargs -0 touch
}

# repeat_byte emits $2 copies of character $1.
#
# head must lead the pipeline: if tr is upstream it keeps writing after head has
# taken its quota, takes SIGPIPE, and trips pipefail.
repeat_byte() {
	head -c "$2" /dev/zero | tr '\0' "$1"
}

# write_file writes deterministic content so that per-file digests are stable.
write_file() {
	local path="$1" size="$2"
	mkdir -p "$(dirname "$path")"
	repeat_byte 'A' "$size" > "$path"
}

# ---------------------------------------------------------------------------
# Cases
#
# Each targets one directory format. Thresholds assume the default 4 KiB block
# and directory block size; the extractor records the format actually achieved,
# so a wrong guess here shows up as a failed expectation rather than a silently
# mislabelled fixture.
# ---------------------------------------------------------------------------

# Short-form: entries live inline in the inode's data fork.
case_sf() {
	begin_case sf
	mkdir -p "$MOUNTPOINT/alpha/beta/gamma/delta"
	write_file "$MOUNTPOINT/alpha/one.txt" 100
	write_file "$MOUNTPOINT/alpha/beta/two.txt" 200
	write_file "$MOUNTPOINT/alpha/beta/gamma/three.txt" 300
	write_file "$MOUNTPOINT/alpha/beta/gamma/delta/four.txt" 400
	write_file "$MOUNTPOINT/top.txt" 50
	end_case
}

# Block: too many entries for the inode fork, few enough that data entries, the
# leaf hash array and the tail all fit in a single directory block.
case_block() {
	begin_case block
	fill_dir "$MOUNTPOINT/blockdir" f 40
	write_file "$MOUNTPOINT/blockdir/payload.bin" 1024
	end_case
}

# Leaf: several data blocks plus exactly one leaf index block.
case_leaf() {
	begin_case leaf
	fill_dir "$MOUNTPOINT/leafdir" f 400
	end_case
}

# Node: the leaf index outgrows one directory block, so a da-node is inserted
# above it. A 4 KiB v5 leaf block holds (4096-64)/8 = 504 index entries.
case_node() {
	begin_case node
	fill_dir "$MOUNTPOINT/nodedir" f 3000
	end_case
}

# B+tree-mapped directory: the data fork's extent list overflows the inode
# fork, so the mapping itself becomes a b+tree. Achieved by interleaving growth
# across sibling directories so no directory gets a contiguous run.
case_btree() {
	begin_case btree
	local dirs=8 rounds=24 per=250 d r

	for d in $(seq 0 $((dirs - 1))); do
		mkdir -p "$MOUNTPOINT/frag/d$d"
	done
	for r in $(seq 1 "$rounds"); do
		for d in $(seq 0 $((dirs - 1))); do
			fill_dir "$MOUNTPOINT/frag/d$d" f "$per" $((r * per))
		done
	done
	end_case
}

# Directory block size larger than the filesystem block size.
case_dirblk16k() {
	begin_case dirblk16k -n size=16384
	fill_dir "$MOUNTPOINT/wide" f 3000
	fill_dir "$MOUNTPOINT/narrow" f 20
	end_case
}

# Holes punched into the middle of a directory's data space. Entries occupy
# data blocks in creation order, so deleting a contiguous creation-order range
# empties whole blocks and XFS frees them, leaving a gap below di_size.
case_holes() {
	begin_case holes
	fill_dir "$MOUNTPOINT/holed" f 600
	seq -w 150 400 | sed "s|^|$MOUNTPOINT/holed/f|" | tr '\n' '\0' | xargs -0 rm -f
	end_case
}

# Data blocks XFS freed from the middle of a leaf-format and a node-format
# directory.
#
# Once a data block's last entry is removed, XFS unmaps the block, leaving a
# hole below di_size. A block whose mapping was lost to damage looks exactly the
# same, so libxfs checks every such hole against the directory's hash index,
# which names the block of each live entry. The in-memory fixtures for that
# check were written from the same reading of the format as the check itself;
# only an image the kernel built can show that a hole it really left passes.
# There is one directory per index form because a single leaf block and a
# da-node tree over several leaves are read by different code.
#
# Names of about 240 bytes make every entry 256 bytes, so a 4 KiB data block
# holds about fifteen. Entries fill data blocks in creation order, so deleting
# a run of consecutive names several blocks long empties whole middle blocks,
# and the entries after the run keep the last block, and so di_size, in place.
# The long names also let the leaf-format directory span several data blocks
# while its index still fits in one block.
case_freedblocks() {
	begin_case freedblocks
	local prefix
	prefix="$(repeat_byte e 236)"

	fill_dir "$MOUNTPOINT/leafholes" "$prefix" 120
	remove_run "$MOUNTPOINT/leafholes" "$prefix" 120 30 89

	fill_dir "$MOUNTPOINT/nodeholes" "$prefix" 1500
	remove_run "$MOUNTPOINT/nodeholes" "$prefix" 1500 600 719

	end_case
	require_freed_data_block leafholes leaf
	require_freed_data_block nodeholes node
}

# remove_run deletes the entries numbered $4 to $5 that fill_dir created in $1
# with prefix $2 and count $3, which sets how far fill_dir zero-padded them.
# rm runs without -f, so a name that does not exist stops the build instead of
# quietly deleting nothing.
remove_run() {
	local dir="$1" prefix="$2" count="$3" first="$4" last="$5"
	local highest=$((count - 1))
	seq -f "%0${#highest}g" "$first" "$last" \
		| sed "s|^|$dir/$prefix|" \
		| tr '\n' '\0' \
		| xargs -0 rm --
}

# Where a directory's index spaces begin, in bytes: the leaf index at 32 GiB
# and the free index at 64 GiB (XFS_DIR2_LEAF_OFFSET, XFS_DIR2_FREE_OFFSET).
DIR2_LEAF_OFFSET=$((1 << 35))
DIR2_FREE_OFFSET=$((2 << 35))

# require_freed_data_block stops the build unless directory /$1 of the current
# case, now unmounted, has the index form $2 and a data block XFS freed: fewer
# data blocks mapped than di_size spans. How many entries fit in a block is the
# kernel's business rather than this script's, so a deletion run can fall short
# of a whole block, and the case would still build, still pass, and test
# nothing.
require_freed_data_block() {
	local name="$1" want_form="$2"
	local image="$CORPUS_ROOT/$CASE_NAME/image.img"
	local inode block_size size data leaf free form

	inode="$(xfs_db -r -c "blockget -n" -c "ncheck" "$image" 2>/dev/null \
		| awk -v want="$name/." '$2 == want {print $1}')"
	[ -n "$inode" ] || die "case $CASE_NAME: could not find the inode of /$name"

	block_size="$(xfs_db -r -c "sb 0" -c "p blocksize" "$image" | awk '{print $3}')"
	size="$(printf 'inode %s\np core.size\n' "$inode" | xfs_db -r "$image" \
		| awk '$1 == "core.size" {print $3}')"
	[ -n "$block_size" ] && [ -n "$size" ] \
		|| die "case $CASE_NAME: could not read the geometry of /$name"

	# Fields are found by name, as the oracle parser does, so that a change in
	# xfs_db's columns cannot shift the values silently.
	read -r data leaf free < <(printf 'inode %s\nbmap -d\n' "$inode" | xfs_db -r "$image" \
		| awk -v leaf_start=$((DIR2_LEAF_OFFSET / block_size)) \
		      -v free_start=$((DIR2_FREE_OFFSET / block_size)) '
			/^data offset / {
				for (i = 1; i < NF; i++) {
					if ($i == "offset") offset = $(i + 1)
					if ($i == "count") count = $(i + 1)
				}
				if (offset >= free_start) free += count
				else if (offset >= leaf_start) leaf += count
				else data += count
			}
			END { printf "%d %d %d\n", data, leaf, free }')

	if [ "$free" -gt 0 ]; then
		form=node
	elif [ "$leaf" -gt 0 ]; then
		form=leaf
	else
		form=block
	fi
	[ "$form" = "$want_form" ] \
		|| die "case $CASE_NAME: /$name is in $form form, not $want_form"
	[ $((data * block_size)) -lt "$size" ] \
		|| die "case $CASE_NAME: /$name has no freed data block ($data blocks mapped, di_size $size)"

	log "case $CASE_NAME: /$name is in $form form with $((size / block_size - data)) freed data blocks"
}

# Non-directory inode shapes: sparse, preallocated (unwritten), heavily
# fragmented (b+tree-mapped data fork), hardlinked, symlinked and special.
case_files() {
	begin_case files
	mkdir -p "$MOUNTPOINT/files"

	write_file "$MOUNTPOINT/files/plain.bin" 65536

	# Sparse: a large logical size with only scattered written regions.
	truncate -s $((64 * 1024 * 1024)) "$MOUNTPOINT/files/sparse.bin"
	xfs_io -c "pwrite -S 0x41 0 4096" \
	       -c "pwrite -S 0x42 33554432 4096" \
	       -c "pwrite -S 0x43 67104768 4096" \
	       "$MOUNTPOINT/files/sparse.bin" >/dev/null

	# Unwritten: allocated but never written, so it must read back as zeros
	# while remaining distinguishable from a hole.
	xfs_io -f -c "falloc 0 $((32 * 1024 * 1024))" "$MOUNTPOINT/files/unwritten.bin" >/dev/null

	# Fragmented: punching alternate blocks out of a large file forces the
	# extent list past what the inode fork can hold.
	write_file "$MOUNTPOINT/files/frag.bin" $((16 * 1024 * 1024))
	local off
	for off in $(seq 4096 8192 $((8 * 1024 * 1024))); do
		printf 'fpunch %d 4096\n' "$off"
	done | xfs_io "$MOUNTPOINT/files/frag.bin" >/dev/null

	ln "$MOUNTPOINT/files/plain.bin" "$MOUNTPOINT/files/plain.hardlink"
	ln -s plain.bin "$MOUNTPOINT/files/short.symlink"
	# A symlink target longer than the inode fork forces an extent-form symlink.
	ln -s "$(repeat_byte 'p' 400)" "$MOUNTPOINT/files/long.symlink"

	mkfifo "$MOUNTPOINT/files/pipe"
	mknod "$MOUNTPOINT/files/chardev" c 1 3
	mknod "$MOUNTPOINT/files/blockdev" b 7 0

	setfattr -n user.small -v hello "$MOUNTPOINT/files/plain.bin"
	setfattr -n user.large -v "$(repeat_byte 'x' 800)" "$MOUNTPOINT/files/plain.bin"
	end_case
}

# Name framing edge cases.
case_names() {
	begin_case names
	mkdir -p "$MOUNTPOINT/names"
	write_file "$MOUNTPOINT/names/$(repeat_byte 'n' 255)" 16
	write_file "$MOUNTPOINT/names/with space" 16
	write_file "$MOUNTPOINT/names/with	tab" 16
	write_file "$MOUNTPOINT/names/naïve-café-日本語-🜛" 16
	write_file "$MOUNTPOINT/names/.hidden" 16
	write_file "$MOUNTPOINT/names/trailing." 16
	# A name that is exactly one byte short of an 8-byte framing boundary, on
	# both sides of the boundary, to catch off-by-one padding errors.
	local n
	for n in 1 2 3 4 5 6 7 8 9 15 16 17 23 24 25; do
		write_file "$MOUNTPOINT/names/$(repeat_byte 'z' "$n")" 8
	done
	end_case
}

# v4 (no CRC) headers: smaller data-block and da-block headers throughout.
#
# Built through a proto file because kernels compiled without
# CONFIG_XFS_SUPPORT_V4 refuse to mount v4 at all. Ground truth for these
# images comes from xfs_db alone, which is precisely the case the second oracle
# exists to cover.
case_v4() {
	prepare_proto_sources
	{
		printf 'dummy\n0 0\n'
		printf 'd--755 0 0\n'
		printf 'sfdir d--755 0 0\n'
		printf 'one.txt ---644 0 0 %s/small\n' "$PROTO_SOURCE_DIR"
		printf 'two.txt ---644 0 0 %s/small\n' "$PROTO_SOURCE_DIR"
		printf '$\n'
		printf 'blockdir d--755 0 0\n'
		proto_fill_dir f 40
		printf '$\n'
		printf 'leafdir d--755 0 0\n'
		proto_fill_dir f 400
		printf '$\n'
		printf 'nodedir d--755 0 0\n'
		proto_fill_dir f 3000
		printf '$\n'
		printf 'link.sym l--777 0 0 sfdir/one.txt\n'
		printf '$\n'
	} | begin_proto_case v4 -m crc=0
}

# v4 without the ftype feature: directory entries carry no file-type byte, so
# entry framing is one byte shorter and a walker that classifies entries from
# ftype rather than from the inode will stop recursing here.
case_v4noftype() {
	prepare_proto_sources
	{
		printf 'dummy\n0 0\n'
		printf 'd--755 0 0\n'
		printf 'sfdir d--755 0 0\n'
		printf 'child d--755 0 0\n'
		printf 'deep.txt ---644 0 0 %s/small\n' "$PROTO_SOURCE_DIR"
		printf '$\n'
		printf 'one.txt ---644 0 0 %s/small\n' "$PROTO_SOURCE_DIR"
		printf '$\n'
		printf 'leafdir d--755 0 0\n'
		proto_fill_dir f 400
		printf '$\n'
		printf 'nodedir d--755 0 0\n'
		proto_fill_dir f 3000
		printf '$\n'
		printf '$\n'
	} | begin_proto_case v4noftype -m crc=0 -n ftype=0
}

# 1 KiB filesystem blocks: directory blocks, headers and extent maths all move.
case_geom1k() {
	begin_case geom1k -b size=1024
	fill_dir "$MOUNTPOINT/leafdir" f 400
	fill_dir "$MOUNTPOINT/nodedir" f 3000
	write_file "$MOUNTPOINT/big.bin" $((4 * 1024 * 1024))
	end_case
}

# Entries deleted from a live directory, with the deleted names recorded.
#
# This is the only case that can say anything about what the carver recovers.
# Deletions are contiguous runs in the middle of otherwise busy data blocks,
# because that is the shape that leaves anything to recover: XFS turns a freed
# entry into an unused run whose first four bytes overwrite the start of the
# record, so the first entry of a run loses its inode number, while the entries
# behind it in a coalesced run keep their bytes intact. Deleting scattered
# single entries would destroy each one's header and recover nothing; deleting
# a whole block's worth would free the block and remove it from the directory
# entirely.
case_deleted() {
	begin_case deleted
	local dir="$CORPUS_ROOT/$CASE_NAME"

	fill_dir "$MOUNTPOINT/target" f 600
	mkdir -p "$MOUNTPOINT/keep"
	write_file "$MOUNTPOINT/keep/stays.txt" 32

	# Two runs, in different data blocks, each leaving its block populated.
	{
		seq -w 100 139
		seq -w 300 339
	} | sed 's|^|f|' > "$dir/deleted-names.txt"

	sed "s|^|$MOUNTPOINT/target/|" "$dir/deleted-names.txt" \
		| tr '\n' '\0' | xargs -0 rm -f

	end_case
	log "case $CASE_NAME: deleted $(wc -l < "$dir/deleted-names.txt") entries from /target"
}

# One directory block deliberately destroyed, alongside the intact original.
#
# Every other case asks whether the walk finds everything on a healthy image.
# This one asks what a single unreadable block costs: the whole directory, the
# rest of the directory after it, or just itself. On a forensic tool the answer
# has to be "just itself", and nothing else in the corpus can show that.
case_damaged() {
	begin_case damaged
	# Enough entries for several data blocks, so that block 1 is a middle
	# block. With only two data blocks, damaging block 1 would destroy the last
	# one, and "the walk continued past the damage" would be untestable.
	fill_dir "$MOUNTPOINT/target" f 1200
	mkdir -p "$MOUNTPOINT/intact"
	write_file "$MOUNTPOINT/intact/keep.txt" 32
	end_case

	local dir="$CORPUS_ROOT/$CASE_NAME"
	local clean="$dir/image.img"
	local damaged="$dir/image.damaged.img"
	local inode sector offset

	inode="$(xfs_db -r -c "blockget -n" -c "ncheck" "$clean" 2>/dev/null \
		| awk '$2 == "target/." {print $1}')"
	[ -n "$inode" ] || die "case damaged: could not find the target directory inode"

	# Logical directory block 1, not 0: block 0 holds "." and "..", and losing
	# it would confound "the walk stopped" with "the walk lost its bearings".
	sector="$(printf 'inode %s\ndblock 1\ndaddr\n' "$inode" | xfs_db -r "$clean" 2>&1 \
		| awk '/daddr is/ {print $NF}')"
	[ -n "$sector" ] || die "case damaged: could not locate directory block 1"
	offset=$((sector * 512))

	cp --sparse=always "$clean" "$damaged"
	# A non-zero pattern, so the block reads as an unrecognised one. Zeros would
	# test a different path: a mapped block of zeros is refused as damage in its
	# own right, which the in-memory fixtures already cover, while a punched
	# hole is unmapped and skipped as normal.
	repeat_byte 'Z' "$(xfs_db -r -c "sb 0" -c "p blocksize" "$clean" | awk '{print $3}')" \
		| dd of="$damaged" bs=1 seek="$offset" conv=notrunc status=none

	{
		printf 'inode=%s\n' "$inode"
		printf 'logical_directory_block=1\n'
		printf 'byte_offset=%s\n' "$offset"
		printf 'entries_total=1200\n'
	} > "$dir/damaged.txt"

	log "case $CASE_NAME: damaged directory block 1 of inode $inode at byte $offset"
}

# A deep, mixed tree: the closest analogue to a real image, and the case most
# likely to reproduce a recursive-walk undercount.
case_mixed() {
	begin_case mixed
	local deep="$MOUNTPOINT/a/b/c/d/e/f/g/h"
	mkdir -p "$deep"

	# One directory per format, at different depths.
	write_file "$MOUNTPOINT/a/sf.txt" 32
	fill_dir "$MOUNTPOINT/a/b/blockdir" f 40
	fill_dir "$MOUNTPOINT/a/b/c/leafdir" f 400
	fill_dir "$MOUNTPOINT/a/b/c/d/nodedir" f 3000
	fill_dir "$deep/deepleaf" f 400

	# Sibling breadth alongside depth.
	local i
	for i in $(seq -w 1 30); do
		mkdir -p "$MOUNTPOINT/wide/w$i"
		# 10# forces base ten: seq -w zero-pads, and bash reads a leading zero
		# as octal, so "08" would be a syntax error rather than eight.
		write_file "$MOUNTPOINT/wide/w$i/data.bin" $((1024 * 10#$i))
	done

	write_file "$MOUNTPOINT/a/b/c/d/e/payload.bin" $((2 * 1024 * 1024))
	ln -s ../../../../sf.txt "$MOUNTPOINT/a/b/c/d/up.symlink"
	ln "$MOUNTPOINT/a/sf.txt" "$MOUNTPOINT/wide/sf.hardlink"
	setfattr -n user.tag -v mixed "$MOUNTPOINT/a/b/c/leafdir"
	end_case
}

# Files deleted while a process still holds them open.
#
# This is the only case whose image contains inodes that exist, hold data, and
# are named by no directory at all. Every other kind of deletion leaves either
# nothing or only carvable remains; here the filesystem itself records, in
# agi_unlinked, that the file was deleted and is still live. It is the one
# structure that distinguishes a deletion the filesystem knows about from an
# inode whose directory entry was merely lost.
#
# Building it means never letting the filesystem be unmounted normally, because
# processing the unlinked list is part of unmounting. The image is snapshotted
# while frozen, with the file descriptors still open, and that snapshot is what
# the case keeps.
case_orphan() {
	begin_case orphan
	local dir="$CORPUS_ROOT/$CASE_NAME"

	# Ordinary content, so the case also exercises a normal walk alongside the
	# inodes that walk cannot reach.
	mkdir -p "$MOUNTPOINT/live"
	write_file "$MOUNTPOINT/live/present.txt" 1024
	fill_dir "$MOUNTPOINT/live/many" f 40

	# Three files of different sizes, so the recovered inodes cover inline,
	# single-extent and multi-extent data forks.
	write_file "$MOUNTPOINT/gone-small.txt" 64
	write_file "$MOUNTPOINT/gone-medium.bin" $((256 * 1024))
	write_file "$MOUNTPOINT/gone-large.bin" $((4 * 1024 * 1024))

	{
		stat -c '%i gone-small.txt' "$MOUNTPOINT/gone-small.txt"
		stat -c '%i gone-medium.bin' "$MOUNTPOINT/gone-medium.bin"
		stat -c '%i gone-large.bin' "$MOUNTPOINT/gone-large.bin"
	} > "$dir/unlinked-inodes.txt"

	find "$MOUNTPOINT" -depth -exec touch -h -d "$FIXED_TIME" {} + 2>/dev/null || true

	# The shell holds the descriptors itself. A background process would have to
	# be signalled and reaped at exactly the right moment; this cannot race.
	exec 8<"$MOUNTPOINT/gone-small.txt"
	exec 9<"$MOUNTPOINT/gone-medium.bin"
	exec 7<"$MOUNTPOINT/gone-large.bin"

	rm -f "$MOUNTPOINT/gone-small.txt" "$MOUNTPOINT/gone-medium.bin" "$MOUNTPOINT/gone-large.bin"

	{
		printf '# mkfs.xfs: '; mkfs.xfs -V
		printf '# case: %s\n' "$CASE_NAME"
		xfs_info "$MOUNTPOINT"
	} > "$dir/geometry.txt" 2>&1

	# Freezing pushes the log and writes the allocation group headers out, which
	# is what puts the unlinked chains on disk. Without it the chains would live
	# only in the log and the snapshot would show nothing.
	sync
	xfs_freeze -f "$MOUNTPOINT" || die "case $CASE_NAME: xfs_freeze -f failed"
	cp --sparse=always "$IMAGE_PATH" "$dir/image.frozen.img"
	xfs_freeze -u "$MOUNTPOINT" || die "case $CASE_NAME: xfs_freeze -u failed"

	exec 8<&- 9<&- 7<&-
	umount "$MOUNTPOINT"

	# The snapshot, not the unmounted image: unmounting freed the three inodes.
	mv -f "$dir/image.frozen.img" "$IMAGE_PATH"
	EXPECT_REPAIR_FINDINGS=1

	if ! xfs_repair -n "$IMAGE_PATH" >"$dir/repair.txt" 2>&1; then
		log "case $CASE_NAME: xfs_repair -n reported the expected disconnected inodes"
	fi
	sha256sum "$IMAGE_PATH" | awk '{print $1}' > "$dir/image.sha256"

	log "case $CASE_NAME: $(wc -l < "$dir/unlinked-inodes.txt") files deleted while open"
}

# An image whose log still holds the records of recent work.
#
# mkfs.xfs alone produces an empty log, and a clean unmount leaves only an
# unmount record behind, so neither exercises anything the log parser does. The
# freeze-and-snapshot trick the orphan case uses gives what is wanted here too:
# the filesystem is quiesced, which pushes its transactions out to the log, and
# the image is copied while it is still mounted, so what reaches the snapshot is
# the log as a running system had it.
case_dirtylog() {
	begin_case dirtylog
	journal_workload
	snapshot_dirty_log
}

# A log whose buffer is larger than one header's worth of cycle data.
#
# Everything above runs at the default 32 KiB log buffer, where a record header
# occupies exactly one basic block and its h_cycle_data table describes the
# whole payload. At 256 KiB it does not: the header is followed by extension
# header blocks, the payload starts further into the record than the default
# case ever puts it, and the cycle stuffing past the first 32 KiB is saved in
# those extension blocks rather than in the header. The record checksum also
# stops agreeing with the on-disk header count, because how many extension
# headers lie on disk follows the buffer size while how many the checksum covers
# follows each record's own length.
#
# None of that is reachable at the default size, so without this case the whole
# extension-header path is exercised only by fixtures written from the same
# reading of the format as the parser.
case_logbuf256k() {
	CASE_MOUNT_OPTIONS="logbsize=256k"
	begin_case logbuf256k -l size=64m
	journal_workload

	# Wider work than the default case: a big log buffer only produces big
	# records if there are big transactions to pack into one, and a record has
	# to pass 32 KiB before it covers an extension header at all.
	fill_dir "$MOUNTPOINT/journal/wide" w 4000
	local i
	for i in $(seq 1 8); do
		fill_dir "$MOUNTPOINT/journal/burst$i" b 500
	done

	snapshot_dirty_log
}

# journal_workload puts a spread of work through a mounted filesystem, so that
# its log carries more than one kind of item: inode creation, directory updates,
# data writes, extended attributes, truncation and deletion, which between them
# produce buffer, inode, inode-create and extent-free items.
journal_workload() {
	mkdir -p "$MOUNTPOINT/journal/deep/deeper"
	write_file "$MOUNTPOINT/journal/small.txt" 512
	write_file "$MOUNTPOINT/journal/deep/medium.bin" $((512 * 1024))
	write_file "$MOUNTPOINT/journal/deep/deeper/large.bin" $((8 * 1024 * 1024))
	fill_dir "$MOUNTPOINT/journal/many" entry 64

	setfattr -n user.libxfs -v journalled "$MOUNTPOINT/journal/small.txt"

	# Freeing extents is what produces the extent-free items.
	write_file "$MOUNTPOINT/journal/doomed.bin" $((2 * 1024 * 1024))
	sync
	rm -f "$MOUNTPOINT/journal/doomed.bin"
	truncate -s 4096 "$MOUNTPOINT/journal/deep/medium.bin"
}

# snapshot_dirty_log freezes the mounted filesystem and keeps the image as it
# stands, log and all, rather than as unmounting would leave it.
snapshot_dirty_log() {
	local dir="$CORPUS_ROOT/$CASE_NAME"

	find "$MOUNTPOINT" -depth -exec touch -h -d "$FIXED_TIME" {} + 2>/dev/null || true

	{
		printf '# mkfs.xfs: '; mkfs.xfs -V
		printf '# case: %s\n' "$CASE_NAME"
		xfs_info "$MOUNTPOINT"
	} > "$dir/geometry.txt" 2>&1

	# Freezing pushes the log out and quiesces the filesystem, so the snapshot
	# is internally consistent while still carrying the records. Copying a
	# mounted image without it would give a torn one that is not reproducible.
	sync
	xfs_freeze -f "$MOUNTPOINT" || die "case $CASE_NAME: xfs_freeze -f failed"
	cp --sparse=always "$IMAGE_PATH" "$dir/image.frozen.img"
	xfs_freeze -u "$MOUNTPOINT" || die "case $CASE_NAME: xfs_freeze -u failed"

	umount "$MOUNTPOINT"
	mv -f "$dir/image.frozen.img" "$IMAGE_PATH"

	# xfs_repair -n exits non-zero on this image by design: it refuses to vouch
	# for a filesystem whose log it has not replayed, and an unreplayed log is
	# exactly what the case exists to capture. Accepting that is not the same as
	# accepting any failure, so the alert has to be the reason it failed --
	# anything else is a real problem with the image. A clean exit is a failure
	# too: it would mean the freeze flushed everything and the log holds nothing,
	# leaving the case vacuous rather than merely unbuilt.
	if xfs_repair -n "$IMAGE_PATH" >"$dir/repair.txt" 2>&1; then
		die "case $CASE_NAME: the log carries no unreplayed changes, so this case tests nothing"
	fi
	if ! grep -q "valuable metadata changes in a log" "$dir/repair.txt"; then
		die "case $CASE_NAME: xfs_repair -n reported problems (see $dir/repair.txt)"
	fi
	log "case $CASE_NAME: xfs_repair -n confirms the log carries unreplayed changes"
	sha256sum "$IMAGE_PATH" | awk '{print $1}' > "$dir/image.sha256"

	log "case $CASE_NAME: done"
}

# Sparse and dense inode chunks.
#
# With the sparse-inodes feature the four bytes after ir_startino in an inode
# b-tree record carry a hole mask and two byte-wide counters instead of one
# 32-bit free count. Nothing in the record distinguishes the layouts: only the
# superblock feature bit does. A parser that reads the wrong one still produces
# plausible numbers, which is why both layouts need an image.
#
# The fragmentation below is an attempt to make the kernel allocate a chunk that
# genuinely has holes, by leaving no run of free blocks long enough for a whole
# one. It is not guaranteed to succeed, and nothing asserts that it did; the
# oracle records what the image actually contains either way, and the layout
# coverage is the point.
case_sparse() {
	begin_case sparse -i sparse=1

	fill_dir "$MOUNTPOINT/before" f 200

	# Fill the filesystem with single-block files, then remove every other one,
	# so free space is a sieve rather than a run.
	fill_dir "$MOUNTPOINT/sieve" s 12000
	local i
	for i in $(seq 0 2 11999); do
		printf '%s/sieve/s%06d\0' "$MOUNTPOINT" "$i"
	done | xargs -0 rm -f

	fill_dir "$MOUNTPOINT/after" f 2000
	end_case
}

# The same shape without the feature, so the classic record layout is covered by
# an image rather than only by a unit test.
case_nosparse() {
	begin_case nosparse -i sparse=0
	fill_dir "$MOUNTPOINT/plain" f 2000
	mkdir -p "$MOUNTPOINT/nested"
	write_file "$MOUNTPOINT/nested/data.bin" $((512 * 1024))
	end_case
}

# Several allocation groups.
#
# Inode numbers are composed from an allocation group index and an offset within
# it, so a filesystem with one group never exercises the composition at all, and
# per-group inode accounting has nothing to disagree about. Eight groups make
# both real.
#
# This case needs a larger image than the rest. The internal log lives inside a
# single allocation group and mkfs.xfs requires it to be at least 64 MiB, so
# eight groups carved out of the usual 320 MiB leaves 40 MiB each and mkfs
# refuses outright. A gigabyte gives 128 MiB per group; the file is sparse, so
# it costs almost nothing on disk.
case_manyag() {
	local previous_size="$IMAGE_SIZE"
	IMAGE_SIZE="${MANYAG_IMAGE_SIZE:-1G}"

	begin_case manyag -d agcount=8

	# Spread inodes across groups: XFS places a new directory in the group with
	# the most free space, so top-level directories land in different ones.
	local i
	for i in $(seq -w 1 8); do
		fill_dir "$MOUNTPOINT/g$i" f 300
		write_file "$MOUNTPOINT/g$i/payload.bin" $((256 * 1024))
	done
	end_case

	IMAGE_SIZE="$previous_size"
}

ALL_CASES="sf block leaf node btree dirblk16k holes freedblocks files names v4 v4noftype geom1k mixed damaged deleted orphan sparse nosparse manyag dirtylog logbuf256k"

main() {
	require_root
	require_tools
	mkdir -p "$CORPUS_ROOT"

	local cases="${*:-$ALL_CASES}"
	local name
	for name in $cases; do
		if ! declare -F "case_$name" >/dev/null; then
			die "unknown case: $name (known: $ALL_CASES)"
		fi
		"case_$name"
	done

	printf 'corpus written to %s\n' "$CORPUS_ROOT" >&2
}

main "$@"
