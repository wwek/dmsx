#!/bin/sh
# Build dmsx with two official tools from their GitHub releases embedded in the
# executable: gh-ost from https://github.com/github/gh-ost and restic from
# https://github.com/restic/restic. dist/ also contains both files.
#
# A release therefore needs no gh-ost and no restic installed. Both are
# downloaded once into dist/.cache, checked against the release's SHA256SUMS,
# and left out of version control.
set -eu

root=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd)
ghost_version=${GHOST_VERSION:-v1.1.11}
restic_version=${RESTIC_VERSION:-0.20.0}
os=$(go env GOOS)
arch=$(go env GOARCH)
ghost_asset="gh-ost-${os}-${arch}.tar.gz"
restic_asset="restic_${restic_version}_${os}_${arch}.bz2"

case "$os-$arch" in
linux-amd64 | linux-arm64 | darwin-amd64 | darwin-arm64) ;;
*)
	echo "gh-ost and restic publish no binary for ${os}/${arch}" >&2
	exit 1
	;;
esac

cache="$root/dist/.cache"
# Package scratch space belongs under .local/, like every other temporary file
# this repository creates: the checkout is on an external disk.
work="$root/.local/package-tmp"
mkdir -p "$cache" "$work"
cleanup() {
	rm -rf "$work"
	rm -f "$root/internal/onlineddl/gh-ost" "$root/internal/filebackup/restic"
}
trap cleanup EXIT

if [ ! -s "$cache/$ghost_asset" ] || [ ! -s "$cache/gh-ost-SHA256SUMS" ]; then
	echo "downloading gh-ost $ghost_version $ghost_asset"
	gh release download "$ghost_version" --repo github/gh-ost --pattern "$ghost_asset" --pattern SHA256SUMS --dir "$cache" --clobber
	mv "$cache/SHA256SUMS" "$cache/gh-ost-SHA256SUMS"
fi
cp "$cache/$ghost_asset" "$cache/gh-ost-SHA256SUMS" "$work/"
want=$(awk -v file="$ghost_asset" '$2 == file { print $1 }' "$work/gh-ost-SHA256SUMS")
got=$(shasum -a 256 "$work/$ghost_asset" | awk '{ print $1 }')
if [ -z "$want" ] || [ "$want" != "$got" ]; then
	echo "checksum mismatch for $ghost_asset" >&2
	exit 1
fi
tar -xzf "$work/$ghost_asset" -C "$work"
ghost_bin=$(find "$work" -type f -name gh-ost | head -n 1)
if [ -z "$ghost_bin" ]; then
	echo "gh-ost binary missing from $ghost_asset" >&2
	exit 1
fi

if [ ! -s "$cache/$restic_asset" ] || [ ! -s "$cache/restic-SHA256SUMS" ]; then
	echo "downloading restic $restic_version $restic_asset"
	gh release download "v${restic_version}" --repo restic/restic --pattern "$restic_asset" --pattern SHA256SUMS --dir "$cache" --clobber
	mv "$cache/SHA256SUMS" "$cache/restic-SHA256SUMS"
fi
cp "$cache/$restic_asset" "$cache/restic-SHA256SUMS" "$work/"
want=$(awk -v file="$restic_asset" '$2 == file { print $1 }' "$work/restic-SHA256SUMS")
got=$(shasum -a 256 "$work/$restic_asset" | awk '{ print $1 }')
if [ -z "$want" ] || [ "$want" != "$got" ]; then
	echo "checksum mismatch for $restic_asset" >&2
	exit 1
fi
bunzip2 -f "$work/$restic_asset"
restic_bin="$work/restic_${restic_version}_${os}_${arch}"
if [ ! -s "$restic_bin" ]; then
	echo "restic binary missing from $restic_asset" >&2
	exit 1
fi

cp "$ghost_bin" "$root/internal/onlineddl/gh-ost"
cp "$restic_bin" "$root/internal/filebackup/restic"
mkdir -p "$root/dist"

# The console is built from web/src, so the release carries the bundle of the
# current source and not the one that happened to be committed.
if ! command -v npm >/dev/null 2>&1; then
	echo "npm is required to build the console" >&2
	exit 1
fi
(
	cd "$root/web"
	npm ci --cache "$root/.local/npm-cache"
	npm run build
)

(
	cd "$root"
	release=$(git -C "$root" describe --tags --always --dirty 2>/dev/null || echo dev)
	go build -tags ghostembed,resticembed -trimpath -ldflags "-X dmsx/internal/version.Version=${release}" -o "$root/dist/dmsx" ./cmd/dmsx
)
cp "$ghost_bin" "$root/dist/gh-ost"
cp "$restic_bin" "$root/dist/restic"
chmod 755 "$root/dist/dmsx" "$root/dist/gh-ost" "$root/dist/restic"
echo "dist/dmsx includes gh-ost $ghost_version and restic $restic_version ($os/$arch)"
echo "dist/gh-ost and dist/restic are the same official binaries"
