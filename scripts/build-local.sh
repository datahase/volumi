#!/bin/sh
set -eu
cd "$(dirname "$0")/.."
. scripts/go-env.sh
out="$PWD/.local-build"
mkdir -p "$out"
case "${1:-}" in
    --stage-unsigned)
        umask 077
        bundle="$out/Volumi-Development-$(/usr/bin/uuidgen).app"
        mkdir "$bundle"
        out="$bundle/Contents/Helpers"
        mkdir -p "$out"
        ;;
    --check-only|"") ;;
    *) echo 'Expected --stage-unsigned, --check-only or no flags' >&2; exit 2 ;;
esac
export GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off GOWORK=off GOENV=off GOVCS='*:off' GONOPROXY=none
(cd server && go build -mod=readonly -o "$out/volumi-server" ./cmd/volumi-server)
(cd server && go build -mod=readonly -o "$out/volumi-nfs" ./cmd/volumi-nfs)
(cd server/cmd/volumi-bridge && go build -mod=readonly -o "$out/volumi-bridge" .)
if [ "${1:-}" = "--stage-unsigned" ]; then
    swift build --package-path mac/VolumiApp --disable-automatic-resolution --product Volumi
    mkdir "$bundle/Contents/MacOS"
    cp mac/VolumiApp/.build/debug/Volumi "$bundle/Contents/MacOS/"
    cp mac/VolumiApp/Info.plist "$bundle/Contents/"
    /usr/libexec/PlistBuddy -c "Set :CFBundleIdentifier dev.volumi.local.development" -c "Set :CFBundleName Volumi Dev" "$bundle/Contents/Info.plist"
    sh scripts/bundle-brand.sh "$bundle"
    printf 'Unsealed development bundle: %s\n' "$bundle"
    exit 0
fi
swift build --package-path mac/VolumiApp --product VolumiCheck
cp mac/VolumiApp/.build/debug/VolumiCheck "$out/"
if [ "${1:-}" = "--check-only" ]; then exit 0; fi
swift build --package-path mac/VolumiApp --product Volumi
app="$out/Volumi.app/Contents"
mkdir -p "$app/MacOS" "$app/Helpers"
cp mac/VolumiApp/.build/debug/Volumi "$app/MacOS/"
cp "$out/volumi-bridge" "$out/volumi-server" "$out/volumi-nfs" "$app/Helpers/"
cp mac/VolumiApp/Info.plist "$app/"
sh scripts/bundle-brand.sh "$out/Volumi.app"
codesign --force --sign - --timestamp=none "$out/Volumi.app"
codesign --verify --strict --deep "$out/Volumi.app"
