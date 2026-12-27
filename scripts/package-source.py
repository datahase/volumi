"""Pack the public source of the server program: two folders, never the rest of this repository."""
from hashlib import sha256
from pathlib import Path
import gzip
import io
import re
import sys
import tarfile

version, go, target = sys.argv[1:]
root = Path(__file__).resolve().parent.parent
# These test the server together with private parts of the Mac app.
PRIVATE_TESTS = {"exclusive_test.go", "queue_integration_test.go"}
PRIVATE = re.compile(rb'"volumi\.local/(?!server/drive")|/Users/|/home/[a-z]+/|PRIVATE KEY-----\n[A-Za-z0-9+/]')

files = {"go.mod": (root / "server/go.mod").read_bytes()}
for folder in ("cmd/volumi-server", "drive"):
    for path in sorted((root / "server" / folder).iterdir()):
        if path.is_symlink() or not path.is_file() or path.suffix != ".go":
            raise SystemExit(f"Unexpected {path}")
        if path.name not in PRIVATE_TESTS:
            files[f"{folder}/{path.name}"] = path.read_bytes()
readme = (root / "packaging/server-cli/README.md").read_text(encoding="utf-8")
files["README.md"] = readme.replace("@VERSION@", version).replace("@GO@", go.removeprefix("go")).encode()
files["LICENSE"] = (root / "packaging/server-cli/LICENSE").read_bytes()
files["THIRD_PARTY_NOTICES.txt"] = (root / "packaging/THIRD_PARTY_NOTICES.txt").read_bytes()
for name, body in files.items():
    if found := PRIVATE.search(body):
        raise SystemExit(f"Private content in {name}: {found[0][:40]!r}")
files["MANIFEST.sha256"] = "".join(f"{sha256(files[name]).hexdigest()}  {name}\n" for name in sorted(files)).encode()

with open(target, "xb") as out, gzip.GzipFile("", "wb", 9, out, 0) as packed, \
        tarfile.open(fileobj=packed, mode="w", format=tarfile.USTAR_FORMAT) as tar:
    for name in sorted(files):
        member = tarfile.TarInfo(f"volumi-server-{version}/{name}")
        member.mode, member.size = 0o644, len(files[name])
        tar.addfile(member, io.BytesIO(files[name]))
