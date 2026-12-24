<p align="center">
  <img alt="hyperbutler" src="assets/brand/logo-banner.webp" width="640">
</p>

<h3 align="center">Run Docker on Windows with less RAM, less disk, and no WSL.</h3>

<p align="center">
  <a href="https://github.com/Higangssh/hyperbutler/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/Higangssh/hyperbutler/actions/workflows/ci.yml/badge.svg"></a>
  <a href="https://github.com/Higangssh/hyperbutler/releases"><img alt="Release" src="https://img.shields.io/github/v/release/Higangssh/hyperbutler?include_prereleases&sort=semver&label=release"></a>
  <img alt="Windows 11" src="https://img.shields.io/badge/Windows-11-0078D4">
  <a href="LICENSE"><img alt="License: Apache-2.0" src="https://img.shields.io/badge/license-Apache--2.0-blue"></a>
</p>

<p align="center">
  <a href="https://hyperbutler.dev">Website</a> ·
  <a href="https://github.com/Higangssh/hyperbutler/releases/latest">Download</a> ·
  <a href="docs/usage.md">Docs</a> ·
  <a href="docs/status.md">Status</a>
</p>

hyperbutler is an open-source, Docker-compatible engine for Windows. It boots a small Linux VM
directly through the Windows Host Compute Service (the API WSL 2 uses), runs dockerd in it,
and lets the stock `docker` CLI and Docker Compose talk to it. No WSL, no Docker Desktop.

> [!NOTE]
> **[v0.4.0](https://github.com/Higangssh/hyperbutler/releases/tag/v0.4.0)** is the latest
> release. It has the security fixes of Docker Engine 29.10.2, starts again after a power loss,
> and adds [managed policy for IT departments](docs/policy.md) (a registry allow-list enforced
> inside the VM, among others) and a Japanese window. **If you use the agent sandbox, update:**
> older versions could delete a file here that the session had only renamed in letter case. Its
> release candidate passed a 24-hour soak (259,143 docker commands, none failed), and it works
> end to end on Windows 11 Home. Some release tests have not run yet, among them an install on
> a clean PC and a real sleep test; [status](docs/status.md) and the [release
> checklist](docs/release.md) list them. Early software: try it, report what breaks.

## Highlights

- **No WSL.** The VM runs on Hyper-V's Host Compute Service. WSL can stay off, and its updates
  never touch hyperbutler.
- **Light.** 319 MiB of memory at idle with the broker service, a 149 MB download, 273 MB
  installed (most of it the bundled docker CLI and its plugins).
- **Disk space comes back by itself.** Delete images and the data disk shrinks. No
  compaction, no admin step.
- **Fast bind mounts from `C:\`.** Its own file server reads 2000 small files in 0.4 s
  (Docker Desktop: 3.4 s), and file watchers fire.
- **Your tools, unchanged.** The stock `docker` CLI, Compose, SDKs and VS Code, through a
  `hyperbutler` docker context. Both clients are bundled.
- **No admin rights for daily use.** A small Windows service is the only privileged part, and
  it only starts and stops your VM ([how](#how-it-works)).
- **Safe for AI agents.** A built-in MCP server lets an AI assistant read and, if you allow it,
  manage your containers, with limits it cannot lift.
- **A sandbox for coding agents** (new in v0.2.0). An agent works in a VM of its own on a copy
  of your project; you read its changes before they reach your files.
- **Free for every company size.** Apache-2.0, no telemetry.

## Measured against Docker Desktop

Same laptop (Windows 11 Home, Core Ultra 7 155H, 32 GB), out-of-the-box settings, the same
script, one engine at a time ([method and raw data](docs/compare-docker-desktop.md)).

| | hyperbutler | Docker Desktop 4.97 (WSL 2) |
|---|---|---|
| Needs WSL | **no** | yes |
| Download | **149 MB** (v0.4.0) | 592 MB (+351 MB WSL) |
| Installed size | **273 MB** (v0.4.0, without the sandbox image) | about 6.7 GB |
| Start until a container runs | **2.5 s** | 5.6 s |
| Idle memory, VM running | **319 MiB** (with the broker service, v0.1.0-rc.1) | 1.7–2.7 GB |
| Disk 5 min after deleting ~5 GB of images | **1.5 GiB**, given back automatically | 6.8 GiB, kept |
| VM memory 2 min after a 2 GiB workload | **320 MiB** | 1.3 GB |
| Bind mount from `C:\`: `stat` / read / write 2000 small files | **0.04 / 0.4 / 1.8 s** | 2.3 / 3.4 / 4.9 s |

Docker Desktop is ahead on breadth: Kubernetes, Windows containers, extensions and a mature
GUI. One machine is not a general result.

## Install

You need Windows 11 (Home, Pro or Enterprise) on x64 with virtualization enabled in the
firmware.

1. Download the MSI from the [latest release](https://github.com/Higangssh/hyperbutler/releases/latest)
   and run it. One UAC prompt: it installs the broker service that starts your VM, sets up
   the PATH, and turns on Virtual Machine Platform if it is off.
2. Restart if it asks.

Builds are not code-signed yet: SmartScreen says "Windows protected your PC", so choose
**More info** → **Run anyway**, after checking the file against `SHA256SUMS` from the release.
Prefer no installer? The zip works too ([install guide](docs/install.md)).

## Quick start

```powershell
hyperbutler start                 # boots the VM; the Docker API answers in about 1.5 s
docker run --rm hello-world
docker compose up -d              # in a folder with a compose.yaml
hyperbutler status                # is it running, and which docker it serves
hyperbutler stop
```

Everything else, from published ports to troubleshooting, is in the [docs](docs/usage.md).

## Features

**Docker CLI and Compose.** The bundled `docker` CLI and the compose and buildx plugins are
built from pinned source; your own docker CLI works too. Builds, healthchecks, service names, named volumes,
bind mounts and published ports are tested end to end (`bench/compose`), and since
v0.4.0 a nightly run checks 62 docker CLI commands, Compose, Testcontainers, the
Docker SDKs and Dev Containers ([ADR 0012](docs/adr/0012-conformance-runs-on-a-local-schedule.md)).
[More](docs/usage.md#the-docker-cli-compose-and-docker-desktop)

**Bind mounts and file watching.** `-v C:\src:/src` goes through hyperbutler's own file server;
a change on Windows reaches inotify in a few milliseconds, so Vite and webpack rebuild.
[ADR 0007](docs/adr/0007-bind-mounts.md)

**Networking.** A user-mode network stack: published ports on `localhost`,
`host.docker.internal`, DNS and NAT, with no virtual switch and no admin rights.
[More](docs/usage.md#published-ports-and-other-users)

**Settings and `daemon.json`.** `hyperbutler config` sets memory, CPUs and disk size; a
`daemon.json` reaches dockerd (registry mirrors, insecure registries…) and applies without
restarting the VM. [More](docs/usage.md#settings)

**The window.** `hyperbutler gui` shows the engine, containers by Compose project with their
logs, storage, settings and troubleshooting, in English, Korean or Japanese (Japanese since
v0.4.0). It makes no network requests. [docs/gui.md](docs/gui.md)

**AI tools (MCP).** `hyperbutler mcp` lets an MCP client (your editor's AI assistant) read
status, containers, logs and disk use. Starting, stopping and deleting need flags you add,
and what it may run is fenced in. [docs/mcp.md](docs/mcp.md)

**Moving from Docker Desktop.** `hyperbutler import --from-desktop` copies images and volumes
over, and creates `docker run` containers again. [docs/tools.md](docs/tools.md)

**When something is wrong.** `hyperbutler doctor` checks every prerequisite and says how to
fix it (`--fix` repairs what it may); `hyperbutler diagnose` packs a redacted report.
[More](docs/usage.md#troubleshooting-and-uninstalling)

## A sandbox for AI coding agents

New in [v0.2.0](https://github.com/Higangssh/hyperbutler/releases/tag/v0.2.0).
`hyperbutler sandbox run` gives a coding agent, or any command, a Linux VM of its
own with a copy of your project:

```powershell
hyperbutler sandbox run --name work C:\src\myapp   # a shell in the copy; start your agent there
hyperbutler sandbox diff work                      # every change, against your files now
hyperbutler sandbox apply work --all               # only then do they reach C:\src\myapp
```

- **Your files stay yours.** The agent sees none of your disk. Its changes reach the project
  only when you apply them, and a change that could run code later (a `Makefile`, a CI
  workflow, a package manifest) is never taken by `--all`. Files named like secrets stay out of
  the copy.
- **A network you choose.** `dev` reaches package registries, git hosts and model providers'
  APIs by exact name; `locked` only what you allow; `open` everything.
  `hyperbutler sandbox blocked` shows what it asked for and did not get.
- **Browsers work.** Chromium runs headless in a session, so an agent can drive it with
  Playwright ([how](docs/sandbox.md#browsers)).
- **It keeps going.** Ctrl+] leaves the terminal and the agent goes on; `sandbox attach` comes
  back.
- **Hand over a task** (new in v0.5.0). `sandbox run --detach` returns at once, and you review the
  result later ([how](docs/sandbox.md#handing-over-a-task)). `--credential` lets Claude Code work
  with an API key that the session never sees
  ([how](docs/sandbox.md#an-api-key-that-stays-on-your-computer)). An MCP client can hand over work
  too, from the folders you list, and only you apply it
  ([how](docs/mcp.md#handing-work-to-an-agent-sandbox)).

The session image is a separate download of about 270 MB, on first use.
[docs/sandbox.md](docs/sandbox.md)

## For IT departments

A Group Policy template (`dist/admx/`), for Group Policy or Intune, sets the registries images
may come from, registry mirrors, the proxy and certificates dockerd uses, and a few switches,
for every PC at once. The registry allow-list and `BlockImageLoad` are
enforced inside the VM, whatever the user changes on Windows, and `DisableSandbox` by the
broker service; the other policies keep honest users on the approved path but do not stop one
who means to get around them. It is new in v0.4.0.
[docs/policy.md](docs/policy.md) says what it does and does not stop.

## How it works

<p align="center">
  <img alt="Your docker tools talk to the hyperbutler engine over a named pipe. The engine asks the broker service, the only part that calls HCS, to start and stop a Linux VM on Hyper-V, and reaches the guest agent and dockerd over Hyper-V sockets. No WSL." src="assets/architecture.svg" width="680">
</p>

- **Engine** (`hyperbutler.exe`), runs as you: relays the Docker API, runs the VM's network in
  user mode, serves bind mounts, and keeps the host disk from filling.
- **Broker service** (`hyperbutler-broker.exe`), the only privileged part: it starts and stops
  your VM through HCS, from a fixed template, on seven short typed requests over a pipe only
  you can open. That is why you need neither admin rights nor the Hyper-V Administrators
  group. It links nothing but the Go standard library and `x/sys`, and its design and reviews
  are in [ADR 0004](docs/adr/0004-hcs-access-broker.md).
- **Guest**, a small Alpine VM: dockerd and containerd on a read-only, hash-pinned system disk,
  and a sparse data disk that gives freed space back to Windows.

Design decisions are in [docs/adr](docs/adr); how releases are built and checked is in
[docs/release.md](docs/release.md).

## FAQ

**Is this Docker?** It runs Docker's own engine (dockerd, containerd) in a Linux VM and speaks
the Docker API, so Docker's tools work with it. It is not made by Docker, Inc.

**How is it different from Docker Desktop?** Lighter (see the table), no WSL, gives disk and
memory back without tuning, no account, free at any company size. Docker Desktop has
Kubernetes, Windows containers and extensions; hyperbutler does not.

**Windows containers? Windows 10?** No to both: Linux containers on Windows 11 only.

**Do I need to be an administrator?** Once, for the MSI. After that, no: the broker service it
installs starts your VM for you (since v0.1.0-preview.2; preview.1 added you to Hyper-V
Administrators instead, and upgrading takes that membership out again). The zip, without the
service, needs Hyper-V Administrators membership ([install guide](docs/install.md)).

**Why Go?** The container stack (containerd, moby, gVisor's network stack) is Go, and the cost
is measured: the engine idles at about 18 MB. Leaks are design bugs in any language, so every
package's tests fail on a leaked goroutine and a 24-hour soak gates releases.
[ADR 0003](docs/adr/0003-implementation-language.md)

## Contributing

Issues and pull requests are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md). Security issues:
[SECURITY.md](SECURITY.md).

## License

hyperbutler is [Apache-2.0](LICENSE). The release also contains a Linux guest image with
GPL-2.0 components (the Linux kernel, BusyBox and others); their corresponding source is
published with each release, and `SOURCE-OFFER.txt` and `THIRD-PARTY/` list them.

Docker is a trademark of Docker, Inc. hyperbutler is not affiliated with or endorsed by Docker,
Inc. or Microsoft.
