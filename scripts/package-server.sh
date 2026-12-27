#!/bin/sh
set -eu
umask 077
cd "$(dirname "$0")/.."
. scripts/go-env.sh
cd server
output="$PWD/.local-tests"
mkdir -p "$output/tmp" "$output/cache" "$output/gopath" "$output/bin"
export GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off GOWORK=off GOENV=off GONOPROXY=none GOVCS='*:off'
export TMPDIR="$output/tmp" GOCACHE="$output/cache" GOPATH="$output/gopath"
# The whole suite takes minutes. Set VOLUMI_TESTED=1 only after running it on this exact source.
[ "${VOLUMI_TESTED:-}" = 1 ] || go test -mod=readonly -short -timeout=300s ./cmd/volumi-server ./drive
go build -trimpath -buildvcs=false -mod=readonly -o "$output/bin/volumi-server" ./cmd/volumi-server
release=$(mktemp -d "$output/package.XXXXXXXX")
version=$("$output/bin/volumi-server" version | sed -n 's/^{"sha256":"[0-9a-f]*","version":"\([a-zA-Z0-9.-]*\)"}$/\1/p')
test -n "$version"
cp ../packaging/THIRD_PARTY_NOTICES.txt ../packaging/server-cli/LICENSE ../scripts/install-volumi-linux.sh "$release/"
cp ../scripts/install-server.sh "$release/install.sh"
chmod 644 "$release/THIRD_PARTY_NOTICES.txt" "$release/LICENSE"
python3 -I ../scripts/package-source.py "$version" "$(go env GOVERSION)" "$release/volumi-server-$version-source.tar.gz"
for arch in arm64 amd64; do
    archive="volumi-server-$version-linux-$arch.tar.gz"
    mkdir "$release/$arch"
    GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath -buildvcs=false -mod=readonly -o "$release/$arch/volumi-server" ./cmd/volumi-server
    chmod 755 "$release/$arch/volumi-server" # generate.py and the system-wide install need it
    (
        cd "$release"
        # No account name, date or host detail, so the same build gives the same archive.
        python3 -I - "$arch/volumi-server" "$archive" <<'PY'
import gzip, sys, tarfile
source, archive = sys.argv[1:]
with open(archive, "xb") as out, gzip.GzipFile("", "wb", 9, out, 0) as packed, tarfile.open(fileobj=packed, mode="w", format=tarfile.USTAR_FORMAT) as tar:
    for path, mode in ((source, 0o755), ("LICENSE", 0o644), ("THIRD_PARTY_NOTICES.txt", 0o644)):
        with open(path, "rb") as body:
            member = tarfile.TarInfo(path.rpartition("/")[2])
            member.mode, member.size = mode, body.seek(0, 2)
            body.seek(0)
            tar.addfile(member, body)
PY
        shasum -a 256 "$archive" > "$archive.sha256"
        shasum -a 256 -c "$archive.sha256"
        file "$arch/volumi-server"
        cat "$archive.sha256" >> SHA256SUMS
        shasum -a 256 "$arch/volumi-server" >> RAW_SHA256SUMS
    )
done
(cd "$release" && shasum -a 256 "volumi-server-$version-source.tar.gz" >> SHA256SUMS)
LC_ALL=C sort -k2 -o "$release/RAW_SHA256SUMS" "$release/RAW_SHA256SUMS"
printf 'Native binary %s\nLinux packages %s\n' "$output/bin/volumi-server" "$release"
