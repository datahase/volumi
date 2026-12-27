# Architecture

```mermaid
flowchart LR
  subgraph Mac
    P[Finder and programs] --> K[macOS NFS client]
    K -->|NFSv3, loopback| H[volumi-nfs helper]
    A[Volumi app] -->|starts| H
  end
  subgraph Linux
    S[volumi server] --> D[(Drive folder)]
  end
  H -->|HTTPS, TLS 1.3, Tailscale| S
  A -->|same API| S
```

| Part | Source | Job |
| --- | --- | --- |
| Mac app | `mac/VolumiApp`, `mac/VolumiCore` | Find and pair a server, browse files, mount and eject, settings, menu bar |
| Mount helper | `server/cmd/volumi-nfs`, `server/nfs3`, `server/bridge` | A small NFSv3 server on loopback that turns file calls into API requests |
| Server | `server/cmd/volumi-server`, `server/drive` | Pairing, access, quota, storage, recovery, backup, background service |

macOS has an NFS client built in, so Volumi needs no kernel or system extension.

## Finding and pairing

1. The app reads the device list of the installed Tailscale app and looks for servers on port 47831.
2. You compare the server's SHA-256 fingerprint on both screens. A six-character code is then exchanged for a device token.
3. The app accepts only that certificate for the drive. If it changes, you compare and pair again.

`volumi setup` uses a certificate for two hours. `volumi service` keeps one for 365 days and runs as a systemd user unit. See [Security](../SECURITY.md).

## The mount

The helper listens on `127.0.0.1` under a random path, and the app mounts it with `mount_nfs`. The mount does not run programs (`noexec`). When an answer is missing for about 30 seconds, a program can get an error.

## Saving a file

A change counts as saved only when the server has it on disk.

1. The helper writes the request with its own ID to a journal on the Mac.
2. The server checks access, revision and space. It syncs the new content, adds one record to its log, syncs that, and publishes the new state.
3. The server's receipt confirms this. Only then does the helper tell macOS that the write is done.

If an answer is lost, the helper asks for the receipt by ID or sends the same ID again. The server never applies one ID twice.

## Reading and cache

Files are fetched in ranges and checked by SHA-256. The helper keeps up to 16 MiB of recent content in memory. The app's own file browser has a separate cache on disk, 512 MiB by default. Names and attributes are asked from the server.

## Storage on the server

A drive is a folder with a checkpoint, an append-only log, content blobs and a small head file that names the current state. After a crash the server opens the last complete state and ignores an unfinished end.

Limits of this format: a drive accepts 65,536 changes in total, and deleting files does not free space. To get past them, or to change the size limit, create a new drive and copy the files.

The server enforces the size limit. It refuses new files a little before the drive is full, so that open files can be saved and files can be deleted.

## Backup

A volume removed in the Mac app is only marked as out of service in the server's settings file. Its files are not deleted or moved, and `volumi restore` takes the mark away and asks the Mac to pair again.

`volumi backup` copies a stopped drive to a new folder and checks the copy. The copy is a drive of its own, so the Mac pairs with it again.

## Experimental code

Some code is in the repository but not used by the released app: saving on the Mac first (`--local-first`), an exclusive writer (`--exclusive`), other storage formats (`--test-…` options of `init`) and a WebDAV helper (`volumi-bridge`). Do not use it for files you need.

The WebDAV mount exists in development builds only, for a local test drive. Its secret address is visible to other accounts on the same Mac, so do not use it on a shared Mac.
