#!/bin/sh
# Build Tentmaker release archives for every supported OS and arch.
#
#   scripts/build.sh [--host-only] VERSION [OUTDIR]
#
# VERSION is X.Y.Z or X.Y.Z-dev.<stamp>.<sha7> (no leading v). OUTDIR
# defaults to dist/. Writes tentmaker_<os>_<arch>.tar.gz (.zip on Windows),
# each holding the binary, LICENSE and README.md, plus SHA256SUMS.
# --host-only builds the single fixture a local installer consumes. The
# default builds all six archives for releases and cross-platform checks.
# Needs only the Go toolchain, tar, gzip and zip.
set -eu

main() {
	host_only=false
	gzip_level=-9n
	zip_level=-6
	if [ "${1:-}" = --host-only ]; then
		host_only=true
		# Fixtures travel over loopback. Spend less CPU on compression.
		gzip_level=-1n
		zip_level=-1
		shift
	fi
	if [ $# -lt 1 ] || [ -z "$1" ]; then
		echo "usage: scripts/build.sh [--host-only] VERSION [OUTDIR]" >&2
		exit 2
	fi
	version=$1
	case $version in
		v*) echo "build.sh: give the version without a leading v (got $version)" >&2; exit 2 ;;
	esac
	if ! printf '%s\n' "$version" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$'; then
		echo "build.sh: $version is not a version like 1.2.3 or 1.2.3-dev.202611210400.abc1234" >&2
		exit 2
	fi

	root=$(cd "$(dirname "$0")/.." && pwd)
	out=${2:-$root/dist}
	mkdir -p "$out"
	out=$(cd "$out" && pwd)
	for tool in go tar gzip zip; do
		command -v "$tool" >/dev/null 2>&1 || { echo "build.sh: $tool is required" >&2; exit 1; }
	done

	# Git Bash can get CRLF output from the Windows Go toolchain.
	host=""
	if [ "$host_only" = true ]; then
		host_os=$(go env GOHOSTOS)
		host_arch=$(go env GOHOSTARCH)
		host_os=$(printf '%s' "$host_os" | tr -d '\r')
		host_arch=$(printf '%s' "$host_arch" | tr -d '\r')
		host="$host_os/$host_arch"
		case $host in
			linux/amd64 | linux/arm64 | darwin/amd64 | darwin/arm64) asset="tentmaker_${host_os}_${host_arch}.tar.gz" ;;
			windows/amd64 | windows/arm64) asset="tentmaker_windows_${host_arch}.zip" ;;
			*) echo "build.sh: unsupported host $host" >&2; exit 2 ;;
		esac
	fi

	stage=$(mktemp -d "${TMPDIR:-/tmp}/tentmaker-build.XXXXXX")
	trap 'rm -rf "$stage"' EXIT INT TERM

	cd "$root"
	ldflags="-s -w -X github.com/Students-of-Local/tentmaker/internal/cli.Version=$version"
	rm -f "$out"/tentmaker_*.tar.gz "$out"/tentmaker_*.zip "$out/SHA256SUMS"
	pids=""
	for os in linux darwin windows; do
		for arch in amd64 arm64; do
			if [ -n "$host" ] && [ "$os/$arch" != "$host" ]; then
				continue
			fi
			build_target "$os" "$arch" "$stage" "$out" "$ldflags" &
			pids="$pids $!"
		done
	done
	rc=0
	# shellcheck disable=SC2086 # $pids is a whitespace-separated list of PIDs
	for pid in $pids; do
		wait "$pid" || rc=1
	done
	if [ "$rc" -ne 0 ]; then
		exit "$rc"
	fi

	cd "$out"
	if [ -n "$host" ]; then
		set -- "$asset"
	else
		set -- tentmaker_*.tar.gz tentmaker_*.zip
	fi
	if command -v sha256sum >/dev/null 2>&1; then
		sha256sum "$@" > SHA256SUMS
	else
		shasum -a 256 "$@" > SHA256SUMS
	fi
	echo "wrote $(wc -l < SHA256SUMS | tr -d ' ') archives and SHA256SUMS to $out" >&2
}

build_target() {
	os=$1
	arch=$2
	stage=$3
	out=$4
	ldflags=$5
	name=tentmaker_${os}_${arch}
	dir=$stage/$name
	mkdir -p "$dir"
	bin=tentmaker
	[ "$os" = windows ] && bin=tentmaker.exe
	echo "building $name" >&2
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags "$ldflags" -o "$dir/$bin" ./cmd/tentmaker
	cp LICENSE "$dir/"
	files="$bin LICENSE"
	if [ -f README.md ]; then
		cp README.md "$dir/"
		files="$files README.md"
	fi
	# Files sit at the archive's top level, owned by root. Write each archive
	# by relative filename inside its own staging dir so parallel zip processes
	# never collide in $out and MSYS2 zip on Windows never sees a Git Bash /tmp path.
	# shellcheck disable=SC2086 # $files is a fixed list of plain names
	if [ "$os" = windows ]; then
		(cd "$dir" && zip -q -X "$zip_level" "$name.zip" $files)
		mv "$dir/$name.zip" "$out/$name.zip"
	else
		(cd "$dir" && tar_create "$name.tar.gz" $files)
		mv "$dir/$name.tar.gz" "$out/$name.tar.gz"
	fi
}

# tar_create OUT FILES...: a gzip tar with numeric root ownership. GNU and
# BSD tar spell the owner flags differently.
tar_create() {
	dst=$1
	shift
	# COPYFILE_DISABLE stops macOS tar from adding ._ metadata files.
	if tar --version 2>/dev/null | grep -q 'GNU tar'; then
		tar --owner=0 --group=0 --numeric-owner -cf - "$@" | gzip "$gzip_level" > "$dst"
	else
		COPYFILE_DISABLE=1 tar --uid 0 --gid 0 --uname root --gname root -cf - "$@" | gzip "$gzip_level" > "$dst"
	fi
}

main "$@"
