#!/usr/bin/env bash
#
# mkfixtures.sh - turn corpus images into committed regression fixtures.
#
# The oracle tests need Linux, root, xfsprogs and a freshly built corpus. These
# fixtures carry their conclusions to every other machine: a metadata-only copy
# of each image plus a manifest of what the oracle determined it contains, both
# small enough to commit and usable by a plain `go test` anywhere.
#
#	sudo tools/corpus/mkcorpus.sh
#	sudo tools/corpus/mkoracle.sh
#	tools/corpus/runtests.sh          # the fixtures must be built from images
#	sudo tools/corpus/mkfixtures.sh   # that already passed the oracle tests
#	sudo tools/corpus/mkfixtures.sh sf node   # named cases only
#
# xfs_metadump keeps metadata and zeroes file data, so a restored image is
# structurally identical to the original and carries no file contents. That is
# why the fixtures assert structure only; contents are checked against the
# kernel by the oracle tests.

set -euo pipefail

CORPUS_ROOT="${CORPUS_ROOT:-/var/tmp/libxfs-corpus}"
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
FIXTURE_ROOT="$REPO/testdata/corpus"
WORK="${WORK:-/var/tmp/libxfs-fixture-build}"

# The deliberately corrupted case has no committed fixture: xfs_metadump reads
# an image through the same structures the corruption breaks, so the result
# would not reproduce the damage the case exists to test.
SKIP_CASES="damaged"

# Cases whose restored image is not expected to satisfy xfs_repair. The orphan
# case holds inodes that were deleted while still open, which is precisely what
# xfs_repair reclaims, so it reports them; requiring a clean run would mean
# having no committed fixture for the one structure that records a deletion.
EXPECT_REPAIR_FINDINGS_CASES="orphan"

# Cases whose image carries a log with records still in it. xfs_repair -n
# refuses to vouch for a filesystem whose log it has not replayed and exits
# non-zero saying so, which is the state these cases exist to capture rather
# than a fault in the restore. xfs_metadump copies the log across, so the
# fixture keeps the records; what is required below is that specific alert,
# so that a restore which broke something else still fails here.
EXPECT_DIRTY_LOG_CASES="dirtylog logbuf256k"

log() { printf '  %s\n' "$*" >&2; }
die() { printf 'mkfixtures: %s\n' "$*" >&2; exit 1; }

# in_list reports whether a case name appears in a space-separated list.
in_list() {
	case " $2 " in *" $1 "*) return 0 ;; esac
	return 1
}

command -v xfs_metadump >/dev/null 2>&1 || die "xfs_metadump not found (apt install xfsprogs)"
command -v xfs_mdrestore >/dev/null 2>&1 || die "xfs_mdrestore not found"
# sudo replaces PATH with secure_path, which does not include a toolchain
# installed under /usr/local/go, /snap or a CI tool cache.
command -v go >/dev/null 2>&1 || die \
	"go toolchain not found on PATH ($PATH); if running under sudo, invoke as: sudo -E env \"PATH=\$PATH\" bash $0"
[ -d "$CORPUS_ROOT" ] || die "no corpus at $CORPUS_ROOT"

rm -rf "$WORK"
mkdir -p "$WORK" "$FIXTURE_ROOT"

names=("$@")
named_cases=${#names[@]}
if [ "$named_cases" -eq 0 ]; then
	mapfile -t names < <(find "$CORPUS_ROOT" -mindepth 1 -maxdepth 1 -type d -printf '%f\n' | sort)
fi

# Checked before anything is built, so that a bad name stops the run with no
# case half done.
for name in "${names[@]}"; do
	# Each name becomes part of a go test -run pattern below, where any other
	# character could select a different case or none.
	case "$name" in
	"" | *[!A-Za-z0-9_-]*) die "case name '$name' may hold only letters, digits, '-' and '_'" ;;
	esac
	# A case named on the command line and then left out would go unnoticed
	# among the ones that were built.
	if [ "$named_cases" -gt 0 ] && [ ! -f "$CORPUS_ROOT/$name/image.img" ]; then
		die "$name: no image at $CORPUS_ROOT/$name/image.img"
	fi
done

built_names=()
for name in "${names[@]}"; do
	image="$CORPUS_ROOT/$name/image.img"
	[ -f "$image" ] || continue
	if in_list "$name" "$SKIP_CASES"; then
		log "$name: skipped (no committed fixture for this case)"
		continue
	fi

	target="$FIXTURE_ROOT/$name"
	mkdir -p "$target"

	# -o keeps names unobfuscated. Without it the corpus's deliberate name
	# edge cases would be replaced by generated ones and the fixture would stop
	# testing what it was built to test.
	#
	# -a copies metadata blocks whole. By default xfs_metadump zeroes the
	# unused parts of them, which is exactly where a deleted directory entry's
	# remains sit: without this the deleted case would restore to an image with
	# nothing left to recover, and its recall test would silently measure the
	# dump tool rather than the carver.
	xfs_metadump -a -o "$image" "$WORK/$name.metadump" 2>/dev/null \
		|| die "$name: xfs_metadump failed"
	xfs_mdrestore "$WORK/$name.metadump" "$WORK/$name.img" 2>/dev/null \
		|| die "$name: xfs_mdrestore failed"

	# The restored image must still be a valid filesystem, or the fixture is
	# testing the restore rather than the parser.
	if ! xfs_repair -n "$WORK/$name.img" >"$WORK/$name.repair" 2>&1; then
		if in_list "$name" "$EXPECT_DIRTY_LOG_CASES"; then
			grep -q "valuable metadata changes in a log" "$WORK/$name.repair" \
				|| die "$name: xfs_repair -n failed for some reason other than the unreplayed log (see $WORK/$name.repair)"
			log "$name: xfs_repair -n confirms the restored image kept the unreplayed log"
		elif in_list "$name" "$EXPECT_REPAIR_FINDINGS_CASES"; then
			log "$name: xfs_repair -n reported the expected findings"
		else
			die "$name: restored image does not pass xfs_repair (see $WORK/$name.repair)"
		fi
	fi

	gzip -9 -c "$WORK/$name.img" > "$target/image.img.gz"
	built_names+=("$name")
	log "$name: $(du -h "$target/image.img.gz" | cut -f1) fixture"

	# Each metadump is tens of megabytes and is of no further use once it has
	# been restored and compressed. Keeping them all would cost about a
	# gigabyte of scratch for no reason.
	rm -f "$WORK/$name.metadump" "$WORK/$name.img"
done

built=${#built_names[@]}
[ "$built" -gt 0 ] || die "no fixtures built"

# Manifests are written by the test binary, which already knows how to read the
# oracle. Deriving them here would mean a second, divergent implementation.
log "writing manifests from the oracle"
cd "$REPO"
# Only for the cases built above, each of which is a subtest of the writer.
# Another case's manifest would be rewritten from the current corpus image
# while its fixture image stayed the one an earlier run made from an older one.
manifest_cases="^TestWriteCorpusFixtureManifests\$/^($(IFS='|'; printf '%s' "${built_names[*]}"))\$"
# Not piped directly into a filter: a pipeline reports the exit status of its
# last command, so a toolchain or test failure would be swallowed and the run
# would report success having written no manifests at all.
if ! env LIBXFS_CORPUS="$CORPUS_ROOT" LIBXFS_WRITE_FIXTURES=1 GOFLAGS=-buildvcs=false \
	go test -count=1 -run "$manifest_cases" -v . > "$WORK/manifests.log" 2>&1
then
	cat "$WORK/manifests.log" >&2
	die "writing the fixture manifests failed"
fi
sed -n 's/^ *//; /wrote /p' "$WORK/manifests.log" >&2

written=$(grep -c 'wrote ' "$WORK/manifests.log" || true)
[ "$written" -eq "$built" ] || die "built $built fixtures but wrote $written manifests"

printf 'built %d fixtures under %s\n' "$built" "$FIXTURE_ROOT" >&2
