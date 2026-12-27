# Volumi server

Source of the Volumi server for Linux, version @VERSION@. Volumi opens storage on your own Linux computer as a drive on your Mac. This program keeps the files and sends them to one paired Mac over your private Tailscale network.

- Mac app and overview: <https://volumi.dev/>
- Release notes, known limits and checksums: <https://volumi.dev/release-notes>
- Whole project, installation and everyday commands: <https://github.com/datahase/volumi>

Homebrew installs the command as `volumi` and keeps the older name `volumi-server`. In this source and in the downloads the file is called `volumi-server`.

**0.1.0 is the first release.** Keep another copy of every file you put on a drive, and leave free space on it.

## Build and check

You need Go @GO@. There are no other dependencies.

```sh
shasum -a 256 -c MANIFEST.sha256
(umask 022; go test -short -timeout 30m ./...)
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -o volumi-server ./cmd/volumi-server
```

The tests use temporary folders only. They need `umask 022`, because the server refuses folders that a group can write.

With exactly @GO@ this gives the published program byte for byte. Use `GOARCH=amd64` for the other one, and compare with `RAW_SHA256SUMS` beside the download.

## What is here

- `cmd/volumi-server`: commands, pairing, sign-in, TLS and the optional user service.
- `drive`: storage format, HTTP interface, quota, recovery and backup.

Two test files are left out, because they test the server together with the Mac app. The whole project, with the Mac app, is at <https://github.com/datahase/volumi>.

## Security and limits

- `volumi setup` and `volumi service` let one Mac connect, by its Tailscale address, over TLS 1.3. Pairing needs a short code and a comparison of the server's fingerprint.
- `serve --tls-cert` has no limit by address, so use it only on a network you trust.
- Files on the server are not encrypted by this program. Use disk encryption if you need it.

## Licence

MIT, copyright 2026 Datahase Dev Private Limited, see `LICENSE`. The programs also contain the Go library, see `THIRD_PARTY_NOTICES.txt`.
