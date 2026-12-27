# Contributing

Bug reports and pull requests are welcome in the [issues](https://github.com/datahase/volumi/issues). For a larger change, open an issue first. By contributing you agree that your work is under the [MIT licence](LICENSE).

## What you need

- For the server: [Go 1.26.12](https://go.dev/dl/), exactly this version, on macOS or Linux.
- For the Mac app also: a Mac with Apple silicon, macOS 15 or later, and Xcode.

## Build

```sh
(cd server/cmd/volumi-bridge && go mod download)   # once, the only outside package
sh scripts/build-local.sh                          # Mac app and helpers, in .local-build
```

Open `.local-build/Volumi.app` in place. An app in `/Applications` checks that it was signed by the Volumi team. To install your own build, change the team in `verifyPackage` in `mac/VolumiApp/Sources/Volumi/Helpers.swift` and sign it yourself.

The server alone, for Linux:

```sh
cd server
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -o volumi ./cmd/volumi-server
```

`scripts/package-server.sh` makes the release archives.

## Test

```sh
(umask 022; cd server && go test -short ./...)
(cd server/cmd/volumi-bridge && go test ./...)
swift test --package-path mac/VolumiCore
python3 scripts/check-local.py     # after build-local.sh: app code and server together
```

The tests use temporary folders. Without `-short` the server tests take much longer.

## Rules

- **A change counts as saved only when the server has it on disk.** Do not weaken this for speed.
- Never swallow an error of a write, sync or close.
- Check everything that comes from a file, a request or another program.
- Go code uses the standard library only. New dependencies need a good reason.
- A fixed defect gets a test that failed before.
- Try mounts with disposable drives, and unmount before you stop a helper or server.
