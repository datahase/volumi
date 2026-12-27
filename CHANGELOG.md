# Changelog

## 0.1.1, 28 December 2026

- Copy a mounted folder's Finder path or a quoted Terminal command in the Mac app.
- Linux setup suggests a fresh Volumi folder and separates the background service commands.
- Service installation explains unsafe folder permissions. Dry-run checks them without changes. Interactive installation offers to fix eligible systemd folders with your approval.
- Homebrew can read the formula on macOS. Install the server on Linux.

## 0.1.0, 28 December 2026

First general release. [Downloads and full notes](https://github.com/datahase/volumi/releases/tag/v0.1.0).

- Mac app: find and pair a server, browse files, open the drive in Finder, menu bar status, a Setup Guide and Forget Volume. Signed and notarized by Apple.
- Linux server with the command `volumi`: guided setup, background service, status, check, backup and restore. The older name `volumi-server` works too.
- Homebrew formula for Linux on ARM64 and x86-64.
