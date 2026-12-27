"""Supervise a private synthetic server, Swift client, restart and revoke."""
import json
import os
from pathlib import Path
import selectors
import select
import signal
from contextlib import closing
import subprocess
import tempfile

BUILD = Path(__file__).resolve().parents[1] / ".local-build"
SERVER = BUILD / "volumi-server"


def line(process):
    with selectors.DefaultSelector() as selector:
        selector.register(process.stdout, selectors.EVENT_READ)
        if not selector.select(30):
            raise TimeoutError("child response timed out")
    result = process.stdout.readline()
    if not result:
        raise RuntimeError(f"child exited unexpectedly ({process.poll()})")
    return result.strip()


def send(process, value):
    process.stdin.write(value + "\n")
    process.stdin.flush()


def stop(process):
    if process is None or process.poll() is not None:
        return
    process.terminate()
    try:
        process.wait(timeout=12)
    except subprocess.TimeoutExpired:
        process.kill()
        process.wait(timeout=3)
        raise


def edit_checkout(run, leaf):
    if not leaf or Path(leaf).name != leaf:
        raise ValueError("checkout name")
    folder = run / leaf
    if folder.is_symlink() or folder.resolve().parent != run.resolve():
        raise ValueError("checkout parent")
    file = folder / "src/index.js"
    if file.is_symlink() or file.resolve().parent != folder / "src" or file.read_bytes() != b"Xonsole.log('check')\n":
        raise ValueError("unexpected checkout")
    env = {"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_ALLOW_PROTOCOL": "file",
           "GIT_TERMINAL_PROMPT": "0", "PATH": "/usr/bin:/bin", "HOME": str(run)}
    def git(*args):
        return subprocess.run(["/usr/bin/git", "-c", "core.hooksPath=/dev/null", *args], cwd=folder,
                              env=env, timeout=5, stdout=subprocess.PIPE, check=True).stdout
    git("init", "-q", "--template=")
    git("add", "src/index.js")
    if git("show", ":src/index.js") != file.read_bytes():
        raise RuntimeError("Git index mismatch")
    with closing(select.kqueue()) as queue, folder.joinpath("alias").open("r+b") as handle:
        event = select.kevent(handle.fileno(), filter=select.KQ_FILTER_VNODE,
                              flags=select.KQ_EV_ADD | select.KQ_EV_CLEAR, fflags=select.KQ_NOTE_WRITE)
        queue.control([event], 0, 0)
        handle.write(b"git tested\n")
        handle.truncate()
        handle.flush()
        os.fsync(handle.fileno())
        events = queue.control(None, 1, 2)
        if not events or not events[0].fflags & select.KQ_NOTE_WRITE:
            raise RuntimeError("missing vnode event")
    if b"AM src/index.js" not in git("status", "--porcelain=v1"):
        raise RuntimeError("edited checkout invisible to Git")
    (folder / "docs").mkdir(mode=0o700)
    with (folder / "docs/readme.txt").open("xb") as f:
        f.write(b"new file\n")


def main():
    os.umask(0o077)
    run = Path(tempfile.mkdtemp(prefix="local-check-", dir=BUILD))
    print("Fixture", run, flush=True)
    root = str(run / "workspace")

    def cli(*args):
        result = subprocess.run([SERVER, *args, "--data-dir", root], timeout=15,
                                stdout=subprocess.PIPE, check=True)
        return json.loads(result.stdout)

    def serve(address):
        return subprocess.Popen([SERVER, "serve", "--data-dir", root, "--listen", address],
                                text=True, stdout=subprocess.PIPE, stderr=events)

    with (run / "events.log").open("x") as events:
        client = server = None
        try:
            init = cli("init")
            if init != cli("init"):
                raise RuntimeError("repeat init changed workspace")
            server = serve("127.0.0.1:0")
            endpoint = json.loads(line(server))["endpoint"]
            code = cli("pair", "create")["code"]
            client = subprocess.Popen([BUILD / "VolumiCheck", endpoint, run / "cache"],
                                      text=True, stdin=subprocess.PIPE, stdout=subprocess.PIPE)
            send(client, code)
            if line(client) != "STOP":
                raise RuntimeError("stop handshake")
            stop(server)
            if server.returncode != 0:
                raise RuntimeError("unclean server shutdown")
            print("Verified initial writes, stopping server and checking offline reads", flush=True)
            send(client, "offline")
            if line(client) != "RESTART":
                raise RuntimeError("restart handshake")
            server = serve(endpoint.removeprefix("http://"))
            if json.loads(line(server))["workspace"] != init["workspace"]:
                raise RuntimeError("workspace changed across restart")
            send(client, "online")
            action, leaf = line(client).split(" ", 1)
            if action != "EDIT":
                raise RuntimeError("checkout handshake")
            edit_checkout(run, leaf)
            send(client, "publish")
            action, device = line(client).split()
            if action != "REVOKE":
                raise RuntimeError("revoke handshake")
            cli("pair", "revoke", device)
            send(client, "revoked")
            report = line(client)
            if client.wait(timeout=5) or not report.startswith("PASS "):
                raise RuntimeError("client failed")
            print(report)
            stop(server)
            print("Doctor", cli("doctor"))
        finally:
            stop(client)
            stop(server)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, lambda *_: exit(143))
    main()
