# Volumi guide

For the first installation, follow the [quick start](../README.md#quick-start). This page covers everything after it.

**Contents:** [Background service](#run-the-server-in-the-background) · [Commands](#commands) · [Remove a volume](#remove-a-volume) · [Update](#update) · [Uninstall](#uninstall) · [Limits](#limits) · [Troubleshooting](#troubleshooting) · [Downloads](#check-a-download)

In the Mac app, **Copy Path** copies the current folder's absolute Finder path while the drive is mounted. Right-click the button for **Copy cd Command**. Paste that command into Terminal to open the folder there.

## Run the server in the background

Setup suggests `~/Volumi` on Linux and adds a number if the folder already exists. Choose a new folder. To check service permissions without changing anything, append `--dry-run` to the install command below.

If your own systemd folders allow group writes (0775), interactive installation asks before removing group write access (0755) from each one. Review the contents first. Type `YES` only if you trust them and nobody else needs write access. Press Return to decline. Volumi never changes subfolders recursively.

The server that `volumi setup` starts is for a first try. It stops when you close its terminal, and its identity expires after two hours. For daily use, install the service for the drive you created.

Unmount the drive in Volumi, stop the first server with Control-C, then run:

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
| `volumi service stop` | Stop it. Unmount the drive in Volumi first |
| `volumi service status` | Show its state, address, fingerprint and expiry date |
| `volumi service logs` | Show the latest log lines |
| `volumi service enable` / `disable` | Turn start at login on or off |
| `volumi service renew` | Make a new identity when the old one expires after a year |
| `volumi pair short --data-dir FOLDER` | Show a new pairing code |
| `volumi status --data-dir FOLDER` | Show the space used and the paired Macs |
| `volumi doctor --data-dir FOLDER` | Check a stopped drive |
| `volumi backup --data-dir FOLDER --to NEW_FOLDER` | Copy a stopped drive to a new folder |
| `volumi restore --data-dir FOLDER` | Bring back a volume that was removed in the Mac app |
| `volumi version` | Show the version |
| `volumi help` | Show help |

## Remove a volume

In the Mac app, right-click the volume in the sidebar, or use the button next to it, and choose **Forget Volume**. Unmount the drive first.

This removes the connection and its saved login from this Mac. Your files stay on the server, and you can pair again at any time. The server still lists this Mac until you run `volumi pair revoke`. Volumi refuses while changes are still waiting to reach the server.

**Also remove this volume from the server** is off by default and works while you are connected. The server then stops offering the volume to every Mac. It does not delete your files: they stay in the storage folder, and still use space there. To bring the volume back, stop its server and run:

```sh
volumi restore --data-dir FOLDER
```

If you use the background service, run `volumi service stop` before it and `volumi service start` after it. Then pair the Mac again.

## Update

**Server.** Unmount the drive in Volumi and stop the server. Then:

```sh
brew update
brew upgrade datahase/volumi/volumi
volumi service start
```

The service uses a path that stays the same between versions, so you do not have to install it again.

**Mac app.** There are no automatic updates. Unmount the drive, quit Volumi and replace the app with the one from the [latest release](https://github.com/datahase/volumi/releases/latest).

**If you added Volumi to Homebrew before this repository was public,** point Homebrew to it once. Your installed server and drives stay as they are.

```sh
brew tap --custom-remote datahase/volumi https://github.com/datahase/volumi
```

## Uninstall

Unmount the drive in Volumi first.

```sh
volumi service disable    # only if you installed the service
volumi service stop
brew uninstall volumi
```

Your storage folder is not removed. The service leaves `~/.config/systemd/user/volumi-server.service` and `~/.config/volumi-server`, which you can delete yourself.

On the Mac, quit Volumi and move it from Applications to the Trash.

## Limits

- **A drive accepts 65,536 changes in total.** Every save, new folder, move or delete counts. Volumi warns you when few are left. Then create a new drive and copy your files to it.
- **Deleting files does not free space on the drive.** Choose a size limit with room to spare.
- Programs cannot be started from the drive. Keep apps and command line tools on the Mac.
- Folders with very many small files are slow, for example when you install packages for a project.
- A server accepts one Mac.
- Volumi encrypts the connection, but not the files on the server. Use disk encryption there if you need it.

## Troubleshooting

| What you see | What to do |
| --- | --- |
| `Refusing to load formula … from untrusted tap` | Use the full name, `brew install datahase/volumi/volumi`. |
| `Linux is required for this software` | You are on the Mac. Run the command on the Linux computer, for example after `ssh YOU@LINUX-COMPUTER`. |
| `No available formula with the name "datahase/volumi/volumi"` | Run the `brew tap` line from the [quick start](../README.md#quick-start) first. |
| `no online Mac found` | Turn on Tailscale on the Mac and check that both computers are in the same network. |
| `run setup as a regular user without sudo` | Run the command again without `sudo`. |
| `setup requires an interactive terminal` | Run it directly in a terminal, not from a script. |
| `this drive is already in use by a running server` | Stop the other server for this folder first. |
| The code expired | Run `volumi pair short --data-dir FOLDER` in a second terminal. The old code stops working. |
| The fingerprints differ | Do not pair. Check that you chose the right server in the Mac app. |
| The Mac cannot connect after a restart of `volumi setup` | Its identity is new after every start. Use the [background service](#run-the-server-in-the-background). |

Still stuck? [Open an issue](https://github.com/datahase/volumi/issues) with the output of `volumi version` and what you saw. Issues are public, so leave out pairing codes, fingerprints, IP addresses and file names.

## Check a download

Every version is on the [releases page](https://github.com/datahase/volumi/releases) with its notes, the Mac app, the server for both processors, the server's source and `SHA256SUMS`. To check downloaded files, keep them in one folder with `SHA256SUMS` and run this on Linux:

```sh
sha256sum --check --ignore-missing SHA256SUMS
```

On a Mac, use `shasum -a 256 --check --ignore-missing SHA256SUMS`.
