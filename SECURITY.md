# Security policy

DiskImager runs as a Windows service with full rights on each PC, reads the
whole system disk and upgrades itself, so we want to hear about anything
that could make it do those things wrongly, or that exposes an
organization's data.

## Reporting a vulnerability

Please do not open a public issue for a security problem.

Use **Report a vulnerability** on this repository's
[Security tab](https://github.com/offline-management/diskimager/security/advisories/new),
which sends the report to us privately. Or email
**privacy@cleaninstall.com** with "Security" in the subject. Say:

- what you found, and in which file or version (the program's version
  number, or its SHA-256);
- how to reproduce it, as exactly as you can;
- what someone could do with it.

We will confirm that we received your report, tell you what we find, and
tell you when a fix is released. Please give us the chance to fix it before
you publish it.

## What is in scope

- `DiskImager.exe`, as built from this repository: for example a user
  without administrator rights gaining them through the service, an upgrade
  or download that is not checked, a command from the website carried out
  without the checks it should have, erasing the wrong USB disk, or secrets
  left behind on the PC or a stick.
- The website it talks to, offline.management: for example reaching another
  organization's PCs, images or data.

Not in scope: Windows itself (report that to Microsoft), and reports that
need the attacker to already be an administrator of the PC.

## Supported versions

Only the newest version is supported. offline.management is in beta; the
program on offline.management is the one to test.
