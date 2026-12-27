# Security

## Report a problem

Use [Report a vulnerability](https://github.com/datahase/volumi/security/advisories/new). It is private. Please do not open a public issue for it, and leave out pairing codes, tokens, addresses and your files.

Fixes are made for the newest version only.

## How Volumi protects a drive

- The server listens on a private address, normally its Tailscale one. It refuses public and wildcard addresses. `volumi setup` and `volumi service` accept one Mac.
- The connection uses TLS 1.3. You compare the server's SHA-256 fingerprint once, and the app then accepts only that certificate.
- A pairing code has six characters, works for two minutes and allows three tries. The Mac then gets a random token. The server keeps only a hash of it. `volumi pair revoke` removes a Mac.
- On the Mac, the drive is served on the loopback address only, under a random path. The mount allows no programs, device files or changes of user rights.
- The server's folder is readable by its owner only.

## What it does not protect

- **Files on the server are not encrypted by Volumi.** Use disk encryption on the Linux computer, and FileVault on the Mac for the cache.
- Another program running under your account on either computer can reach what you can reach.
- `volumi serve --tls-cert` has no limit by address. Use it only on a network you trust.
- The checksums of the Linux files are not signed.

Volumi has not had an outside security audit.
