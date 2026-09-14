#!/usr/bin/env bash
#
# mkoracle.sh - produce ground truth for each corpus image.
#
# Two independent oracles are produced per image:
#
#   Oracle A (oracle-mount.ndjson)
#       The kernel's own XFS implementation, read through a read-only loop
#       mount. Authoritative, but needs root and XFS support in the kernel.
#
#   Oracle B (ncheck.txt, dirinfo.txt, sb.txt, agi.txt)
#       xfs_db reading the image directly. Needs neither a mount nor kernel
#       XFS support, and is a genuinely separate implementation, so agreement
#       between A and B is real evidence rather than one program agreeing with
#       itself.
#
# Both describe what a directory walk should find. The inode accounting in
# sb.txt and agi.txt answers a different question -- how many inodes exist at
# all, whether or not any directory names them -- which is what makes it
# possible to say a walk was complete rather than merely plausible. Where the
# kernel offers bulkstat, that set is captured too.
#
# Raw tool output is stored verbatim and parsed in Go. Reformatting it here
# would mean quoting arbitrary filenames in shell, and the corpus deliberately
# contains names with spaces and tabs.
#
#	sudo ./mkoracle.sh              # all cases present in the corpus
#	sudo ./mkoracle.sh leaf node    # named cases only

set -euo pipefail

CORPUS_ROOT="${CORPUS_ROOT:-/var/tmp/libxfs-corpus}"
MOUNTPOINT="${MOUNTPOINT:-/mnt/libxfs-corpus}"
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ORACLE_BIN="${ORACLE_BIN:-/var/tmp/libxfs-oracle}"

log() { printf '  %s\n' "$*" >&2; }
die() { printf 'mkoracle: %s\n' "$*" >&2; exit 1; }

require_root() {
	[ "$(id -u)" -eq 0 ] || die "must run as root (loop mount is required)"
}

build_oracle() {
	# sudo replaces PATH with secure_path, which does not include a toolchain
	# installed under /usr/local/go, /snap or a CI tool cache. Naming the cause
	# saves the next person the same diagnosis.
	command -v go >/dev/null 2>&1 || die \
		"go toolchain not found on PATH ($PATH); if running under sudo, invoke as: sudo -E env \"PATH=\$PATH\" bash $0"
	# GOCACHE is pinned so that running under sudo does not write into the
	# invoking user's cache with root ownership. buildvcs is off because the
	# build runs as root against a repository owned by someone else, and
	# stamping it would mean invoking git purely as a side effect of a build.
	env HOME=/var/tmp GOCACHE=/var/tmp/libxfs-gocache \
		go build -buildvcs=false -o "$ORACLE_BIN" "$HERE/oracle" \
		|| die "failed to build the mount oracle"
	log "built mount oracle at $ORACLE_BIN"
}

# oracle_a mounts read-only and walks with the kernel.
oracle_a() {
	local dir="$1"
	local image="$dir/image.img"

	if mountpoint -q "$MOUNTPOINT" 2>/dev/null; then
		umount "$MOUNTPOINT"
	fi
	mkdir -p "$MOUNTPOINT"

	# norecovery matches how a forensic tool must treat evidence: never write,
	# never replay the log. nouuid allows mounting images that share a UUID.
	if ! mount -o ro,norecovery,nouuid,loop "$image" "$MOUNTPOINT" 2>"$dir/mount.err"; then
		log "$(basename "$dir"): read-only mount failed, Oracle A unavailable"
		cat "$dir/mount.err" >&2
		rm -f "$dir/oracle-mount.ndjson"
		return 1
	fi

	"$ORACLE_BIN" -root "$MOUNTPOINT" > "$dir/oracle-mount.ndjson"
	oracle_bulkstat "$dir"
	umount "$MOUNTPOINT"
	log "$(basename "$dir"): Oracle A wrote $(wc -l < "$dir/oracle-mount.ndjson") records"
}

# oracle_b reads the image directly with xfs_db.
oracle_b() {
	local dir="$1"
	local image="$dir/image.img"

	# icount and ifree are the filesystem's own count of how many inodes it
	# holds. features2 says whether they are lazily maintained, and therefore
	# whether a disagreement with the allocation groups is expected on an image
	# that was not cleanly unmounted. The inode numbers the filesystem reserves
	# for itself are read too: they are allocated but no directory names them,
	# so anything reconciling a directory walk against the inode count has to
	# account for them or report them as orphans.
	xfs_db -r -c "sb 0" \
		-c "p rootino blocksize dirblklog inodesize versionnum agcount agblklog inopblog icount ifree features2 rbmino rsumino uquotino gquotino" \
		"$image" > "$dir/sb.txt" 2>&1

	# sb_pquotino exists only on v5. Asking a v4 superblock for it is an error,
	# and its absence means exactly what the reconciliation needs to know: there
	# is no project quota inode to account for. Kept in its own invocation so
	# that error cannot take the fields above down with it.
	xfs_db -r -c "sb 0" -c "p pquotino" "$image" >> "$dir/sb.txt" 2>/dev/null || true

	# The volume identity and the log's geometry. uuid is what says two captures
	# describe the same filesystem; meta_uuid is what v5 metadata headers are
	# stamped with, and differs from uuid only where the filesystem was given a
	# new one after it was made. logstart and logblocks bound the log region.
	xfs_db -r -c "sb 0" \
		-c "p uuid logstart logblocks logsunit logsectsize" \
		"$image" >> "$dir/sb.txt" 2>&1
	xfs_db -r -c "sb 0" -c "p meta_uuid" "$image" >> "$dir/sb.txt" 2>/dev/null || true

	oracle_log "$dir" "$image"

	# blockget walks the whole filesystem and gives up part way through when it
	# meets something it considers wrong, which an inode no directory references
	# is. On the orphan case it stops after a handful of names, so the table it
	# leaves behind is not a partial view of the truth but a truncated one, and
	# treating it as ground truth would report most of that image as missing.
	#
	# The failure is recorded rather than fatal, because the kernel still
	# describes these images correctly and the rest of what xfs_db produces --
	# the superblock fields and the allocation group headers, which come from
	# different code paths -- is unaffected. Tests that need a complete name
	# table check for this marker.
	rm -f "$dir/ncheck.partial"
	if ! xfs_db -r -c "blockget -n" -c "ncheck" "$image" > "$dir/ncheck.txt" 2>"$dir/ncheck.err"; then
		: > "$dir/ncheck.partial"
		log "$(basename "$dir"): xfs_db stopped part way through this image (see ncheck.err); its name table is truncated and only the kernel describes this case"
	fi

	oracle_agi "$dir" "$image"

	# Directory inodes are exactly those ncheck names with a trailing "/.",
	# plus the root, which ncheck never lists because it has no parent entry.
	local rootino
	rootino="$(awk -F'= *' '/rootino/ {print $2}' "$dir/sb.txt" | tr -d ' ')"

	{
		printf '## ino %s path /\n' "$rootino"
		dump_inode "$image" "$rootino"
		awk '
			{
				ino = $1
				line = $0
				sub(/^[ \t]*[0-9]+[ \t]+/, "", line)
				if (line ~ /\/\.$/) {
					sub(/\/\.$/, "", line)
					print ino "\t" line
				}
			}
		' "$dir/ncheck.txt" \
		| while IFS=$'\t' read -r ino relpath; do
			printf '## ino %s path /%s\n' "$ino" "$relpath"
			dump_inode "$image" "$ino"
		done
	} > "$dir/dirinfo.txt"

	log "$(basename "$dir"): Oracle B wrote $(grep -c '^## ino' "$dir/dirinfo.txt") directories, $(wc -l < "$dir/ncheck.txt") named inodes"
}

# oracle_log dumps the log with xfs_logprint.
#
# This is the only independent reading of the log available: xfs_logprint is a
# separate implementation of the same framing, including the cycle-data
# unstuffing and the record checksum, so agreement with it is evidence rather
# than a parser agreeing with its own fixtures.
#
# Its absence is recorded rather than fatal. An image with an external log has
# nothing to print, and older xfsprogs lack some of these options; neither is a
# reason to fail the whole oracle.
oracle_log() {
	local dir="$1"
	local image="$2"

	rm -f "$dir/logprint.missing"

	# -t prints the transactions, which is the level that names changed
	# buffers and inodes.
	if ! xfs_logprint -t "$image" > "$dir/logprint.txt" 2>"$dir/logprint.err"; then
		: > "$dir/logprint.missing"
		log "$(basename "$dir"): xfs_logprint could not read this log (see logprint.err)"
		return
	fi

	# The record headers on their own, which is what the record-level parse is
	# compared against.
	xfs_logprint -n "$image" > "$dir/logprint-headers.txt" 2>/dev/null || true

	log "$(basename "$dir"): Oracle B wrote $(wc -l < "$dir/logprint.txt") lines of log"
}

# oracle_agi dumps every allocation group's inode header.
#
# agi_count and agi_freecount are the authoritative inode accounting: unlike the
# superblock's icount and ifree they are updated with every allocation, so they
# stay correct on an image taken from a running system. Their sum is what a
# walk of the inode b-trees has to reproduce.
#
# agi_unlinked is dumped separately because it is the only place the filesystem
# records that a file was deleted while still open.
oracle_agi() {
	local dir="$1" image="$2"
	local agcount ag

	# Matched the same way the rootino lookup above does, rather than anchored:
	# xfs_db's field output is not guaranteed to start at column zero.
	agcount="$(awk -F'= *' '/agcount/ {print $2}' "$dir/sb.txt" | tr -d ' ')"
	[ -n "$agcount" ] || die "could not read agcount from $dir/sb.txt"

	{
		for ((ag = 0; ag < agcount; ag++)); do
			printf '## ag %s\n' "$ag"
			xfs_db -r -c "agi $ag" \
				-c "p seqno length count root level freecount newino" \
				"$image" 2>&1
			xfs_db -r -c "agi $ag" -c "p unlinked" "$image" 2>&1
		done
	} > "$dir/agi.txt"

	log "$(basename "$dir"): Oracle B wrote inode headers for $agcount allocation groups"
}

# oracle_bulkstat asks the kernel to enumerate every inode in use.
#
# This is the one oracle that answers the question a directory walk cannot:
# bulkstat iterates the inode b-trees inside the kernel, so it returns inodes
# no directory refers to, including files deleted while still open. It needs a
# mount, and the command has not always existed, so its absence is recorded
# rather than treated as a failure.
oracle_bulkstat() {
	local dir="$1"

	if ! command -v xfs_io >/dev/null 2>&1; then
		log "$(basename "$dir"): xfs_io not installed, allocated-inode set left to xfs_db"
		return 0
	fi
	if ! xfs_io -r -c "bulkstat" "$MOUNTPOINT" > "$dir/bulkstat.txt" 2>"$dir/bulkstat.err"; then
		log "$(basename "$dir"): bulkstat unavailable, allocated-inode set left to xfs_db"
		rm -f "$dir/bulkstat.txt"
		return 0
	fi
	log "$(basename "$dir"): bulkstat wrote $(wc -l < "$dir/bulkstat.txt") lines"
}

# dump_inode prints the mapping format and the full logical block map of one
# inode. The block map is what separates a leaf-indexed directory from a
# node-indexed one: index blocks live above the 32 GiB data-space boundary.
dump_inode() {
	local image="$1" ino="$2"
	printf 'inode %s\np core.format core.size core.nextents core.nblocks core.mode core.naextents core.forkoff core.gen\nbmap -d\n' "$ino" \
		| xfs_db -r "$image" 2>&1
}

main() {
	require_root
	build_oracle

	local names=("$@")
	if [ ${#names[@]} -eq 0 ]; then
		mapfile -t names < <(find "$CORPUS_ROOT" -mindepth 1 -maxdepth 1 -type d -printf '%f\n' | sort)
	fi

	local name dir
	for name in "${names[@]}"; do
		dir="$CORPUS_ROOT/$name"
		[ -f "$dir/image.img" ] || die "no image for case $name"
		oracle_b "$dir"
		oracle_a "$dir" || true
	done

	printf 'oracles written under %s\n' "$CORPUS_ROOT" >&2
}

main "$@"
