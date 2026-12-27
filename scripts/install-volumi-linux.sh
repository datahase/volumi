#!/bin/sh
# Fresh user-owned synthetic root only. No service, workspace initialization,
# networking or execution. Supply a trusted digest for the *uncompressed*
# binary independently of the stream. Do not trust a checksum sent with it.
#   sh install-volumi-linux.sh LABEL SHA256 < volumi-server
#   sh install-volumi-linux.sh --check-file amd64 SHA256 ./volumi-server
# If interrupted, leave the private fixture untouched and choose another label.
set -eu
umask 077
PATH=/usr/bin:/bin:/usr/sbin:/sbin
export PATH
unset CDPATH
LC_ALL=C
export LC_ALL

fail() { printf '%s\n' "$1" >&2; exit 1; }
usage() { fail 'Expected LABEL TRUSTED_RAW_SHA256 on Linux or --check-file ARCH TRUSTED_RAW_SHA256 FILE'; }
validate_pin() {
    case "$1" in *[!0-9a-f]*) usage ;; esac
    [ "${#1}" = 64 ] || usage
}
machine() {
    case "$1" in
        x86_64|amd64) arch=amd64; elf_machine=3e00 ;;
        aarch64|arm64) arch=arm64; elf_machine=b700 ;;
        *) fail 'Unsupported CPU' ;;
    esac
}

verify() {
    file=$1
    [ -f "$file" ] && [ ! -L "$file" ] || fail 'Expected a regular binary'
    size=$(wc -c < "$file")
    [ "$size" -ge 64 ] && [ "$size" -le 67108864 ] || fail 'Invalid binary size'
    if command -v sha256sum >/dev/null 2>&1; then
        sum=$(sha256sum < "$file")
    else
        sum=$(shasum -a 256 < "$file")
    fi
    [ "${sum%% *}" = "$pin" ] || fail 'Binary checksum mismatch'
    # ELF64, little endian, current version, SYSV/Linux ABI, ET_EXEC/ET_DYN.
    header=$(od -An -v -N 24 -t x1 < "$file")
    header=$(printf '%s' "$header" | tr -d ' \n')
    case "$header" in
        7f454c460201010[03]????????????????0[23]00"${elf_machine}"01000000) ;;
        *) fail "Expected a Linux ELF64 executable for $arch" ;;
    esac
}

if [ "${1:-}" = --check-file ]; then
    [ "$#" -eq 4 ] || usage
    machine "$2"
    pin=$3
    validate_pin "$pin"
    verify "$4"
    printf 'Verified %s checksum and ELF header only\n' "$arch"
    exit 0
fi
[ "$#" -eq 2 ] || usage
label=$1
case "$label" in ''|*[!A-Za-z0-9_-]*) usage ;; esac
[ "${#label}" -le 48 ] || usage
pin=$2
validate_pin "$pin"
[ "$(uname -s)" = Linux ] || fail 'Installation requires Linux'
machine "$(uname -m)"
uid=$(id -u)
[ "$uid" != 0 ] && [ "$uid" = "$(id -ru)" ] || fail 'Run as an unprivileged user'
case "${HOME:-}" in /|//*) usage ;; /*) ;; *) usage ;; esac
cd -P "$HOME" || fail 'Home unavailable'
[ "$(pwd -P)" = "$HOME" ] && [ "$(stat -c %u .)" = "$uid" ] || fail 'Expected canonical user-owned home'
case "$(stat -c %a .)" in *[2367]?|*[2367]) fail 'Home must not be group or world writable' ;; esac

root=volumi-test-$label
mkdir -m 700 "$root" || fail 'Cannot create fresh fixture'
cd -P "$root"
[ "$(stat -c %u:%a .)" = "$uid:700" ] || fail 'Fixture ownership or mode mismatch'
# Head reads one extra byte to distinguish truncation from oversize. Never
# write to a destination selected by the stream. No cleanup on a failed run.
set -C
head -c 67108865 > .incoming
verify .incoming
chmod 700 .incoming
mv -nT .incoming volumi-server
[ ! -e .incoming ] && [ ! -L .incoming ] || fail 'Destination already exists'
printf 'Installed %s synthetic binary at %s/%s/volumi-server (not started)\n' "$arch" "$HOME" "$root"
