#!/bin/sh
# Check an explicitly selected local development archive without installing or running it.
set -eu
[ "$#" -ge 1 ] && [ "$#" -le 2 ] || {
    echo 'usage: verify-linux-package.sh DIRECTORY [amd64|arm64]' >&2
    exit 2
}
arch=${2:-}
if [ -z "$arch" ]; then
    [ "$(uname -s)" = Linux ] || { echo 'Specify a Linux target on cross-build hosts' >&2; exit 2; }
    arch=$(uname -m)
fi
case "$arch" in
    x86_64|amd64) arch=amd64; machine='x86-64' ;;
    aarch64|arm64) arch=arm64; machine='aarch64' ;;
    *) echo 'Unsupported architecture' >&2; exit 2 ;;
esac
case "$1" in -*) exit 2 ;; esac
cd "$1"
# The one archive for this processor. Two versions in a folder are an error.
set -- volumi-server-*-linux-"$arch".tar.gz
[ "$#" = 1 ] || exit 1
file=$1
[ -f SHA256SUMS ] && [ ! -L SHA256SUMS ] && [ -f "$file" ] && [ ! -L "$file" ] || exit 1
expected=$(awk -v wanted="$file" 'NF==2 && $2==wanted {print $1}' SHA256SUMS)
case "$expected" in *[!0-9a-f]*|'') exit 1 ;; esac
[ "${#expected}" = 64 ] || exit 1
if command -v sha256sum >/dev/null 2>&1; then
    printf '%s  %s\n' "$expected" "$file" | sha256sum -c -
else
    printf '%s  %s\n' "$expected" "$file" | shasum -a 256 -c -
fi
[ "$(tar -tzf "$file" | tr '\n' ' ')" = 'volumi-server LICENSE THIRD_PARTY_NOTICES.txt ' ] || exit 1
# Inspect only the ELF header, without extracting onto the filesystem.
header=$(tar -xOzf "$file" volumi-server | { dd bs=1 count=20 2>/dev/null; cat >/dev/null; } | od -An -v -t x1 | tr -d ' \n')
case "$arch:$header" in
    amd64:7f454c46020101??????????????????????3e00|arm64:7f454c46020101??????????????????????b700) ;;
    *) echo "Expected Linux ELF64 little-endian $machine" >&2; exit 1 ;;
esac
printf 'Verified archive checksum and ELF machine for %s (no execution)\n' "$arch"
