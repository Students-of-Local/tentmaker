#!/bin/sh
# Exercise real packaging on Linux with a fake compiler for each host.
set -eu
work=$(mktemp -d "${TMPDIR:-/tmp}/tentmaker-test-build.XXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 130' INT TERM
export PATH="$work:$PATH" calls="$work/calls"
cat > "$work/go" <<'GO'
#!/bin/sh
set -eu
case "$1 $2" in
	"env GOHOSTOS") printf '%s\r\n' "$fake_os" ;;
	"env GOHOSTARCH") printf '%s\r\n' "$fake_arch" ;;
	"build -trimpath")
		echo "$GOOS/$GOARCH" >> "$calls"
		while [ "$1" != -o ]; do shift; done
		echo "$GOOS/$GOARCH" > "$2" ;;
	*) exit 1 ;;
esac
GO
chmod +x "$work/go"

out="$work/dist"
export fake_os fake_arch
for fake_os in linux darwin windows; do
	for fake_arch in amd64 arm64; do
		: > "$calls"
		sh scripts/build.sh --host-only 0.0.0-ci "$out"
		test "$(cat "$calls")" = "$fake_os/$fake_arch"
		(
			cd "$out"
			test "$(wc -l < SHA256SUMS)" -eq 1
			sha256sum -c SHA256SUMS
			set -- tentmaker_*
			test "$#" -eq 1
			name=tentmaker_${fake_os}_${fake_arch}
			if [ "$fake_os" = windows ]; then
				test "$1" = "$name.zip"
				target=$(unzip -p "$1" tentmaker.exe)
			else
				test "$1" = "$name.tar.gz"
				target=$(tar -xOzf "$1" tentmaker)
			fi
			test "$target" = "$fake_os/$fake_arch"
		)
	done
done

: > "$calls"
if fake_os=unknown sh scripts/build.sh --host-only 0.0.0-ci "$out"; then
	echo "unexpected success on an unsupported host" >&2
	exit 1
fi
test ! -s "$calls"
