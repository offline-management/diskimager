# DiskImager

The source code of `DiskImager.exe`, the Windows program of
[offline.management](https://offline.management).

offline.management looks after an organization's Windows PCs without anyone
being on site: it backs up every PC, puts a broken one back, and sets up
new PCs from the organization's own tested Windows. DiskImager is the part
installed on each PC. It runs as a Windows service with an icon next to the
clock, backs up the whole system disk while the PC is in use, and sends the
image to the organization's storage through the offline.management website.
It also writes the restore USB stick.

It supports Windows 11 (24H2 or later) on 64-bit Intel/AMD and ARM.

- What offline.management does: <https://offline.management/workflows>
- Security: <https://offline.management/security>
- Privacy: <https://offline.management/privacy>
- Terms (offline.management is in beta): <https://offline.management/terms>

## What is here

Only what is compiled into the program:

- `cmd/diskimager`: the program itself.
- `internal/`: the packages it uses (disk images, USB sticks, Windows
  disks, driver inventory, the website's API).
- `build.sh`: how the program is built.

The website and its server, the restore system that a PC starts from, and
the tests are not part of the program and are not here. One file of the
`internal/remote` package, a server that receives images, is also left
out: the program doesn't use it, so a build from here is not byte for byte
the one on offline.management.

## Build

```
./build.sh
```

Needs only Go. It builds `dist/DiskImager-amd64.exe` and
`dist/DiskImager-arm64.exe` and prints their SHA-256. The same source and
Go version give the same files.

## Licence

Copyright © 2026 offline.management Inc. (doing business as
Cleaninstall.com).

The source code is under the [PolyForm Strict License 1.0.0](LICENSE.md).
In short: you may read it, build it and run it for noncommercial purposes,
for example to check what the program does. You may not redistribute it,
change it or use it commercially. The licence text is what counts, not this
summary.

- The program you download from offline.management is offered under that
  site's [terms](https://offline.management/terms).
- The Go standard library and the two modules built into the program keep
  their own licences: see [THIRD-PARTY-NOTICES.md](THIRD-PARTY-NOTICES.md).
- For any other use, write to privacy@cleaninstall.com.

## Contributions

We don't accept code contributions (pull requests) at the moment. Reports
of problems are welcome as issues; for a security problem, follow
[SECURITY.md](SECURITY.md) instead of opening an issue.

DiskImager is not made by or affiliated with Microsoft.
