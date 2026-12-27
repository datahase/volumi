#!/bin/sh
# Install or update Volumi Server for the current Linux user from this kit folder.
#   sh install.sh [--check] [--sha256 HASH]
# --check verifies without installing. --sha256 requires a hash you got from a
# separate trusted place. Without it, the kit's own list only finds damage.
# Drives, services and earlier versions are never changed or removed.
set -eu
umask 077
PATH=/usr/bin:/bin:/usr/sbin:/sbin
export PATH
unset CDPATH
fail() { printf 'Volumi Server was not installed: %s\n' "$1" >&2; exit 1; }

check='' trusted=''
while [ "$#" -gt 0 ]; do
    case "$1" in
        --check) check=1 ;;
        --sha256) [ "$#" -ge 2 ] || fail 'add the hash after --sha256'; trusted=$2; shift ;;
        *) fail 'use sh install.sh [--check] [--sha256 HASH]' ;;
    esac
    shift
done
kit=$(cd -P "$(dirname "$0")" && pwd)
[ "$(uname -s)" = Linux ] || fail 'it needs a Linux computer'
uid=$(id -u)
[ "$uid" != 0 ] || fail 'use your normal account, without sudo'
case "$(uname -m)" in
    x86_64|amd64) arch=amd64 ;;
    aarch64|arm64) arch=arm64 ;;
    *) fail 'it needs a 64-bit Intel, AMD or ARM processor' ;;
esac
source=$kit/$arch/volumi-server
for file in "$kit/RAW_SHA256SUMS" "$kit/install-volumi-linux.sh" "$source"; do
    [ -f "$file" ] && [ ! -L "$file" ] || fail "the kit is incomplete, $file is missing"
done
pin=$(awk -v file="$arch/volumi-server" 'NF==2 && $2==file {print $1}' "$kit/RAW_SHA256SUMS")
[ -z "$trusted" ] || [ "$trusted" = "$pin" ] || fail 'the kit does not contain the program with that hash'
verify() { sh "$kit/install-volumi-linux.sh" --check-file "$arch" "$pin" "$1" >/dev/null || fail "$1 is damaged or was changed"; }
verify "$source"
printf 'Checked %s program\nSHA-256 %s\n' "$arch" "$pin"
[ -z "$check" ] || exit 0

case "${HOME:-}" in /?*) ;; *) fail 'no home folder' ;; esac
# A folder others can write would let them swap the program.
own() {
    [ -d "$1" ] && [ ! -L "$1" ] && [ "$(stat -c %u "$1")" = "$uid" ] || fail "$1 is not a folder of this account"
    case "$(stat -c %a "$1")" in
        *[2367]) fail "other accounts can write to $1" ;;
        # Ubuntu and others give each account a group of its own.
        *[2367]?) [ "$(stat -c %G "$1")" = "$(id -un)" ] || fail "other accounts can write to $1" ;;
    esac
}
own "$HOME"
for folder in "$HOME/.local" "$HOME/.local/bin" "$HOME/.local/share" "$HOME/.local/share/volumi-server"; do
    mkdir "$folder" 2>/dev/null || :
    own "$folder"
done
link=$HOME/.local/bin/volumi-server
versions=$HOME/.local/share/volumi-server
previous=
if [ -L "$link" ]; then
    previous=$(readlink "$link")
    case "$previous" in "$versions"/*) ;; *) fail "$link points to another program" ;; esac
elif [ -e "$link" ]; then
    fail "$link is another program"
fi
target=$versions/$pin
program=$target/volumi-server
if [ ! -e "$program" ]; then
    stage=$(mktemp -d "$versions/.incoming.XXXXXXXX") # kept after a failure, never reused
    cp "$source" "$stage/volumi-server"
    chmod 755 "$stage/volumi-server"
    sync "$stage/volumi-server"
    mv -T "$stage" "$target" || fail "$target exists without the program. Look at it first"
fi
own "$target"
verify "$program"
"$program" version | grep -q "$pin" || fail 'the program does not run on this computer'
if [ "$previous" = "$program" ]; then
    echo 'This version is already installed.'
else
    new=$HOME/.local/bin/.volumi-server.$$
    ln -s "$program" "$new"
    mv -fT "$new" "$link"
    printf 'Installed %s\n' "$link"
    if [ -n "$previous" ]; then
        printf 'The earlier version stays at %s\nA server that is running keeps using it. A background service keeps it until you install the service again.\n' "$previous"
    fi
fi
found=$(PATH=$HOME/.local/bin:$PATH command -v volumi-server || :)
[ "$found" = "$link" ] || fail "another volumi-server comes first: $found"
printf '\nNext, create a drive and pair your Mac:\n  %s setup\n' "$link"
