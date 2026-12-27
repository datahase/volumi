<div align="center">

<img src="mac/VolumiApp/Brand/Volumi-Portal-macOS-1024.png" width="128" height="128" alt="Volumi logo">

# Volumi

**Use the storage on your own Linux computer as a drive on your Mac.**

[**Download for Mac**](https://github.com/datahase/volumi/releases/latest) · [Website](https://volumi.dev/) · [Guide](docs/GUIDE.md) · [Get help](https://github.com/datahase/volumi/issues)

</div>

## What you need

- A Mac with Apple silicon and macOS 15 or later
- A Linux computer, ARM64 or x86-64, with [Homebrew](https://brew.sh/)
- [Tailscale](https://tailscale.com/download) on both, signed in to the same network

## Quick start

### 1. Install the Mac app

[Download Volumi for Mac](https://assets.volumi.dev/releases/0.1.1/mac1/Volumi-0.1.1.dmg).

Open the file and drag Volumi to Applications.

### 2. Set up your Linux computer

Run these commands **on the Linux computer, not on your Mac**. To reach it from the Mac, open Terminal and type `ssh YOU@LINUX-COMPUTER` first.

Tell Homebrew where to find Volumi:

```sh
brew tap datahase/volumi https://github.com/datahase/volumi
```

Install it:

```sh
brew install datahase/volumi/volumi
```

Create your drive:

```sh
volumi setup
```

Answer the questions. At the end, choose **1** to start the server, then type `CREATE`.

Keep the terminal open. It shows a fingerprint and a short code for the next step.

### 3. Connect and open the drive

Open Volumi on your Mac and choose **Add Storage**.

Click **Check** next to your Linux computer, then choose your drive.

Check that the fingerprint matches the one in the terminal, then enter the code. It lasts two minutes. If it ran out, [get a new one](docs/GUIDE.md#troubleshooting).

Choose **Mount Drive**. Your drive is now in Finder.

## Look after your files

- Keep another copy of your files. Volumi does not replace a backup.
- Leave several gigabytes free on the drive.
- Unmount the drive in Volumi before your Mac sleeps or restarts, or before you stop the server.

<details>
<summary><b>Keep the server running in the background</b></summary>

<br>

The server from the quick start stops when you close its terminal, and works for two hours. For daily use, install it as a service.

Unmount the drive in Volumi and press Control-C in the Linux terminal. Then install the service:

```sh
volumi service install --data-dir FOLDER --listen LINUX_IP:47831 --peer MAC_IP --name NAME
```

Start it:

```sh
volumi service start
```

Get a new code and pair your Mac again:

```sh
volumi pair short --data-dir FOLDER
```

`FOLDER` is the folder you chose in setup. `NAME` is the name the Mac shows. Run `tailscale ip -4` on each computer to get `LINUX_IP` and `MAC_IP`.

To start it each time you log in, run `volumi service enable`. The [guide](docs/GUIDE.md#run-the-server-in-the-background) has more.

</details>

## Questions

**Where are my files?**
In the folder you chose on your Linux computer. There is no Volumi account and no Volumi cloud.

**Is the connection private?**
Yes. It is encrypted and runs over your own Tailscale network. The files on the Linux disk are not encrypted by Volumi.

**Does deleting a file free up space?**
Not in this version, so choose a size limit with room to spare. A drive also takes 65,536 changes in total. See [limits](docs/GUIDE.md#limits).

**Something does not work.**
See [troubleshooting](docs/GUIDE.md#troubleshooting) or [open an issue](https://github.com/datahase/volumi/issues). Issues are public, so leave out codes, fingerprints and addresses.

## Contributing

Anyone can help. You do not need permission to start.

- **Found a problem or have an idea?** [Open an issue](https://github.com/datahase/volumi/issues/new/choose).
- **Want to change the code?** Fork the repository, make your change and open a pull request.
- **Found a security problem?** [Report it in private](https://github.com/datahase/volumi/security/advisories/new), not in an issue.

[CONTRIBUTING.md](CONTRIBUTING.md) shows how to build and test the Mac app and the server.

## More

- [Guide](docs/GUIDE.md): commands, updates, uninstall and limits
- [Architecture](docs/ARCHITECTURE.md): how the app and the server work
- [Security](SECURITY.md): report a problem in private
- [Release notes](https://github.com/datahase/volumi/releases)

The Mac app, the Linux server and the command line tool are open source under the [MIT licence](LICENSE), copyright 2026 Datahase Dev Private Limited. They include [third-party software](packaging/THIRD_PARTY_NOTICES.txt).
