#!/bin/sh
# Run from repo root. Use the approved tile without another mask or inset.
set -eu
bundle=$1
brand=mac/VolumiApp/Brand
resources="$bundle/Contents/Resources"
mkdir -p "$resources"
stage=$(mktemp -d "$PWD/.local-build/portal.XXXXXXXX")
setdir="$stage/Volumi.iconset"
mkdir "$setdir"
art="$brand/Volumi-Portal-macOS-1024.png"
for size in 16 32 128 256 512; do
    sips -z "$size" "$size" "$art" --out "$setdir/icon_${size}x${size}.png" >/dev/null
    retina=$((size * 2))
    out="$setdir/icon_${size}x${size}@2x.png"
    if [ "$retina" -eq 1024 ]; then
        cp "$art" "$out"
    else
        sips -z "$retina" "$retina" "$art" --out "$out" >/dev/null
    fi
done
iconutil -c icns "$setdir" -o "$resources/Volumi.icns"
cp "$brand/Volumi-Portal-Mono.svg" "$resources/"
for asset in Symbol Mono macOS-1024; do
    cp "$brand/Volumi-Portal-$asset.png" "$resources/"
done
# iconutil re-encodes the 1024 px slot. Retain the exact supplied PNG in ic10.
python3 - "$resources/Volumi.icns" "$art" <<'PY'
from pathlib import Path
import sys
target, master = map(Path, sys.argv[1:])
data = target.read_bytes()
def chunk(tag, body):
    return tag + (len(body)+8).to_bytes(4, 'big') + body
assert data[:4] == b'icns' and int.from_bytes(data[4:8], 'big') == len(data)
offset, entries, changed = 8, [], 0
while offset < len(data):
    tag = data[offset:offset+4]
    n = int.from_bytes(data[offset+4:offset+8], 'big')
    assert 8 <= n <= len(data)-offset and tag != b'TOC '
    if tag == b'ic10':
        entries.append(chunk(tag, master.read_bytes()))
        changed += 1
    else:
        entries.append(data[offset:offset+n])
    offset += n
assert changed == 1
target.write_bytes(chunk(b'icns', b''.join(entries)))
assert chunk(b'ic10', master.read_bytes()) in target.read_bytes()
PY
iconutil -c iconset "$resources/Volumi.icns" -o "$stage/verify.iconset"
sips -g pixelWidth -g pixelHeight "$stage/verify.iconset/icon_512x512@2x.png" | awk '/pixelWidth: 1024|pixelHeight: 1024/{n++}END{exit n!=2}' 
