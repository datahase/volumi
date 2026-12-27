<div align="center">

<img src="mac/VolumiApp/Brand/Volumi-Portal-macOS-1024.png" width="140" height="140" alt="Volumi logo">

# Volumi

**Storage on your own Linux computer, opened as a drive on your Mac.**

Version 0.1.0 · macOS 15 or later on Apple silicon · Linux ARM64 and x86-64 · [MIT licence](LICENSE)

[Website](https://volumi.dev/) ·
[Download for Mac](https://assets.volumi.dev/releases/0.1.0/r117/Volumi-0.1.0.dmg) ·
[Release notes](https://github.com/datahase/volumi/releases/tag/v0.1.0) ·
[Get help](https://github.com/datahase/volumi/issues)

</div>

Volumi has two parts. The **server** keeps your files on a Linux computer you own. The **Mac app** shows them as a drive in Finder. The two talk over your private [Tailscale](https://tailscale.com/) network, so there is no Volumi account and no public port to open.

Both parts are open source. This repository holds their source, the Homebrew formula and the downloads.

> [!IMPORTANT]
> 0.1.0 is the first release. Keep another copy of every file you put on the drive, and leave several gigabytes free on it.

**Contents:** [Requirements](#requirements) · [Quick start](#quick-start) · [Background service](#run-it-in-the-background) · [Commands](#commands) · [Update](#update) · [Uninstall](#uninstall) · [How it works](#how-it-works) · [Your files](#look-after-your-files) · [Troubleshooting](#troubleshooting) · [Build](#build-it-yourself) · [Licence](#licence)

## Requirements

| | Needs |
| --- | --- |
| **Mac** | Apple silicon, macOS 15 or later. Intel Macs are not supported. |
| **Server** | 64-bit Linux on ARM64 or x86-64, with [Homebrew](https://brew.sh/). |
| **Network** | [Tailscale](https://tailscale.com/download) on both computers, in the same network. |
| **Background service** | systemd with a user session. Optional. |

## Quick start

**1. On the Mac,** [download Volumi](https://assets.volumi.dev/releases/0.1.0/r117/Volumi-0.1.0.dmg), open the disk image and drag Volumi to Applications.

**2. On the Linux computer,** install the server and create a drive. Do not use `sudo`.

```sh
brew tap datahase/volumi https://github.com/datahase/volumi
brew install datahase/volumi/volumi
volumi setup
```

Setup asks which Mac may connect, then for a drive name, a new folder and a size limit. When you confirm, it starts the server and shows a fingerprint and a short code. Leave that terminal open.

**3. In the Mac app,** choose **Add Storage** and select your server. Compare the fingerprint with the one in the Linux terminal. If they match, enter the code.

The `brew tap` line tells Homebrew once where Volumi lives. Homebrew installs the command only. It never starts a server or changes a drive. Without Homebrew, use the server archive from the [release](https://github.com/datahase/volumi/releases/tag/v0.1.0).

## Run it in the background

The server that `volumi setup` starts is for a first try. It stops when you close its terminal, and its identity expires after two hours. For daily use, install the service for the drive you created.

Eject the drive on the Mac, stop the first server with Control-C, then run:

```sh
volumi service install --data-dir FOLDER --listen LINUX_IP:47831 --peer MAC_IP --name NAME
volumi service start
volumi pair short --data-dir FOLDER
```

- `FOLDER` is the storage folder you chose in setup.
- `tailscale ip -4` prints `LINUX_IP` on the Linux computer and `MAC_IP` on the Mac.
- The service has its own fingerprint, so pair the Mac again with the new code.

`volumi service enable` starts it each time you log in. Starting it before anyone logs in needs extra setup of the Linux computer.

## Commands

| Command | What it does |
| --- | --- |
| `volumi setup` | Create a drive and start its server |
| `volumi setup --dry-run` | Show what setup would do, without changing anything |
| `volumi service start` | Start the background service |
| `volumi service stop` | Stop it. Eject the drive on the Mac first |
| `volumi service status` | Show its state, address, fingerprint and expiry date |
| `volumi service logs` | Show the latest log lines |
| `volumi service enable` / `disable` | Turn start at login on or off |
| `volumi service renew` | Make a new identity when the old one expires after a year |
| `volumi pair short --data-dir FOLDER` | Show a new pairing code |
| `volumi status --data-dir FOLDER` | Show the space used and the paired Macs |
| `volumi doctor --data-dir FOLDER` | Check a stopped drive |
| `volumi backup --data-dir FOLDER --to NEW_FOLDER` | Copy a stopped drive to a new folder |
| `volumi version` | Show the version |
| `volumi help` | Show help |

## Update

**Server.** Eject the drive on the Mac and stop the server. Then:

```sh
brew update
brew upgrade datahase/volumi/volumi
volumi service start
```

The service uses a path that stays the same between versions, so you do not have to install it again.

**Mac app.** There are no automatic updates. Eject the drive, quit Volumi and replace the app with the one from the [latest release](https://github.com/datahase/volumi/releases/latest).

**If you added Volumi to Homebrew before this repository was public,** point Homebrew to it once. Your installed server and drives stay as they are.

```sh
brew tap --custom-remote datahase/volumi https://github.com/datahase/volumi
```

## Uninstall

Eject the drive on the Mac first.

```sh
volumi service disable    # only if you installed the service
volumi service stop
brew uninstall volumi
```

Your storage folder is not removed. The service leaves `~/.config/systemd/user/volumi-server.service` and `~/.config/volumi-server`, which you can delete yourself.

On the Mac, quit Volumi and move it from Applications to the Trash.

## How it works

```mermaid
flowchart LR
    subgraph Mac["Your Mac"]
        Finder["Finder and your apps"] <--> App["Volumi app"]
    end
    subgraph Linux["Your Linux computer"]
        Server["volumi server"] <--> Folder[("Storage folder")]
    end
    App <-->|"Tailscale, TLS 1.3"| Server
```

- **Files stay with you.** The server writes them to the folder you choose, up to the limit you set. It has its own storage format, so work with your files through the drive and do not edit that folder directly.
- **One Mac is allowed in.** The server accepts the Tailscale address you select. Pairing needs a short code and a comparison of the server's fingerprint.
- **The connection is encrypted, the stored files are not.** Use disk encryption on the Linux computer if you need it.

More in [Architecture](docs/ARCHITECTURE.md).

## Look after your files

- Keep another copy. Volumi does not replace a backup.
- Do not fill the drive completely. Leave several gigabytes free, on the drive and on the Linux disk under it.
- If space runs low or the drive stops responding, stop writing to it.
- Eject the drive in Volumi before you stop the server, and before the Mac sleeps or restarts.

Limits of version 0.1.0:

- **A drive accepts 65,536 changes in total.** Every save, new folder, move or delete counts. Volumi warns you when few are left. Then create a new drive and copy your files to it.
- **Deleting files does not free space on the drive.** Choose a size limit with room to spare.
- Programs cannot be started from the drive. Keep apps and command line tools on the Mac.
- Folders with very many small files are slow, for example when you install packages for a project.

## Troubleshooting

| What you see | What to do |
| --- | --- |
| `Refusing to load formula … from untrusted tap` | Use the full name, `brew install datahase/volumi/volumi`. |
| `No available formula with the name "datahase/volumi/volumi"` | Run the `brew tap` line from the [quick start](#quick-start) first. |
| `no online Mac found` | Turn on Tailscale on the Mac and check that both computers are in the same network. |
| `run setup as a regular user without sudo` | Run the command again without `sudo`. |
| `setup requires an interactive terminal` | Run it directly in a terminal, not from a script. |
| `this drive is already in use by a running server` | Stop the other server for this folder first. |
| The code expired | Run `volumi pair short --data-dir FOLDER` in a second terminal. The old code stops working. |
| The fingerprints differ | Do not pair. Check that you chose the right server in the Mac app. |
| The Mac cannot connect after a restart of `volumi setup` | Its identity is new after every start. Use the [background service](#run-it-in-the-background). |

Still stuck? [Open an issue](https://github.com/datahase/volumi/issues) with the output of `volumi version` and what you saw. Issues are public, so leave out pairing codes, fingerprints, IP addresses and file names.

## Downloads and checksums

Every version is on the [releases page](https://github.com/datahase/volumi/releases) with its notes, the Mac app, the server for both processors, the server's source and `SHA256SUMS`. To check downloaded files, keep them in one folder with `SHA256SUMS` and run this on Linux:

```sh
sha256sum --check --ignore-missing SHA256SUMS
```

On a Mac, use `shasum -a 256 --check --ignore-missing SHA256SUMS`.

## Build it yourself

[Contributing](CONTRIBUTING.md) explains how to build and test the app and the server.

| Folder | Holds |
| --- | --- |
| `mac/VolumiApp`, `mac/VolumiCore` | The Mac app, in Swift |
| `server/cmd/volumi-server`, `server/drive` | The Linux server, in Go |
| `server/cmd/volumi-nfs`, `server/nfs3`, `server/bridge` | The helper that mounts the drive on the Mac, in Go |
| `Formula` | The Homebrew formula |
| `packaging`, `scripts` | Builds, packages and notices |

## Licence

Volumi is open source under the [MIT licence](LICENSE), copyright 2026 Datahase Dev Private Limited. The programs contain third-party software, whose terms are in [THIRD_PARTY_NOTICES.txt](packaging/THIRD_PARTY_NOTICES.txt).

The licence covers the code. It gives no right to use the Volumi name or logo for another product.
