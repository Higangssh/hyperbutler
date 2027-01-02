# Status

What hyperbutler aims for, and what is measured so far.

## Goals

| Target | 0.1 preview | 1.0 |
|---|---|---|
| Disk space | returned to the host automatically, no manual compaction, no admin | same |
| WSL | not required, and unaffected by WSL updates | same |
| Start until `docker info` works | ≤ 8 s median | ≤ 5 s |
| Idle host RAM | ≤ 400 MB | ≤ 250 MB |
| Bind-mount I/O | n/a | within 2× of in-VM ext4; metadata within 3× |
| `docker` CLI and Compose | core commands | full |
| Windows editions | Home is first-class | Home, Pro, Enterprise |
| Download size | ≤ 150 MB | same |

These are targets. The next section says which ones are met. The full list is in
[docs/requirements.md](requirements.md).

## Current status

Measured on one machine: Windows 11 Home 26200, Core Ultra 7 155H, non-elevated account in
Hyper-V Administrators. The `hyperbutler` CLI rows used a 4 GiB / 8 vCPU guest; rows marked
*spike* come from development harnesses with other guest sizes, as noted. One machine and
one Windows build is not a general result. The details and methods are in the linked
documents.

| Area | Result | Target | Met? |
|---|---|---|---|
| Start, `hyperbutler start` → `docker info` (`bench/start`, 2026-11-03, v0.1.0-rc.1 through the broker service) | median **1.44 s**, p95 1.45 s, stop 1.56 s (preview.2: 1.94 s, of which 0.42 s waited on the guest's first disk report, fixed in rc.1); 2026-11-01 in process, without the broker: 1.48 s (n = 20 after one warm-up, warm host cache, existing disk, no other VM running). Earlier (cli-engine): first start with a new data disk 1.97 s | ≤ 8 s median, p95 ≤ 12 s | Yes, also the 1.0 target. The first start after a host reboot is not measured yet |
| `hyperbutler stop` | median 1.25 s, orderly guest shutdown every time | none | – |
| Image pull over the internet, *spike*: `hyperbutler-dev`, 1 GiB / 2 vCPU guest ([guest-networking](research/guest-networking.md)) | `alpine` 2.7–3.1 s, `ubuntu:24.04` 3.5–3.7 s, `nginx` 4.7–5.3 s, about the same as the host | none | – |
| Container networking throughput, *spike*: `hyperbutler-dev`, 2 GiB / 2 vCPU guest (`bench/net-perf`, [ADR 0006](adr/0006-guest-networking.md#gate-results-2026-10-31), 2026-10-31) | from a host server into a container **10.2 Gbit/s** (was 2.7), container to host 8.3 (3.3), `-p` 7.5 down / 11.6 up (3.2 / 4.5); 6000 connections/s (failed before); engine 0.11–0.20 cores per Gbit/s, private working set 46–55 MB under load. Small round trips p50/p99 187/392 µs | ADR 0006: ≥ 50% of raw hvsock guest to host | Yes on 5 of 6 boots (49–92%, median 69%; raw hvsock varies 8–22 Gbit/s by boot). ADR 0006 accepted; the LAN-registry gate is deferred to the release checklist (no second machine) |
| Disk space returned after `docker rmi` + `prune` (cli-engine) | 3 GiB of images deleted: the data disk shrank back to within 322 and 843 MiB of the baseline in ≤ 11 s (2 runs), with no manual step | within 1 GB in ≤ 5 min (REQ-DISK-001) | Yes for this test. The full 10 GB / 24 h bench has not been run |
| Host disk full, *spike* ([disk-reclaim](research/disk-reclaim.md#free-space-guard-req-disk-004-non-elevated-2026-10-30)) | with the free-space guard: 10/10 writes got `ENOSPC`, no file system errors, no lost files | REQ-DISK-004 | Yes, on a 3 GiB test volume in a spike harness. Not yet repeated with the `hyperbutler` CLI |
| Idle memory, minutes 5–10 (`bench/mem-idle`, [ADR 0003](adr/0003-implementation-language.md#consequences), 2026-11-03, v0.1.0-rc.1 from the MSI) | **319.3 MiB** (335 MB): engine 20.5 MiB, vmmem 286.9 MiB, vmwp 5.0 MiB, broker service 6.9 MiB (preview.2: 360.8 MiB, its broker 38.8 MiB until the service ran the working-set guard). Without the broker (the zip), 2026-11-01: 313.9 MiB | ≤ 400 MB (REQ-MEM-001); 1.0: ≤ 250 MB | Yes for 0.1, **no** for 1.0. The engine commits 65 MiB; a process that reads all of its memory (likely Defender) can make all of it resident |
| Memory back to the host after a workload, *spike*: `spike/vhdx`, 3 GiB guest ([guest-services](research/guest-services.md)) | 2 GiB of page cache: VM back to 350 MiB (260 MiB at ready) 27 s after the read | REQ-MEM-002 | Partly: the 12 GB / 8 GB bench has not been run |
| Bind mounts from Windows paths, `docker run -v C:\…` and `--mount type=bind` ([ADR 0007](adr/0007-bind-mounts.md#opens-without-open-fuse_no_open_support-and-the-size-0-report-2026-10-31)) | work through `hyperbutler start`: read/write, `:ro`, single files; shares no container uses are removed; opens cost no round trip. `bench/fs-*`: cached reads 1.12× ext4, sequential write + fsync 278 MiB/s; lstat 2.2×, missing names 1.2×, `git status` 1.7× ext4; a Windows edit reaches inotify in p95 3.4 ms with none missed, and pinned Vite and webpack rebuild; 10k creates 11.5 s (ext4: 0.11 s) | 1.0: REQ-FS-001/002/005; REQ-FS-003 ≤ 200 ms p95 | REQ-FS-002 and REQ-FS-003 **yes**. REQ-FS-001 reads yes; REQ-FS-001 writes and REQ-FS-005 not measured (no WSL 2 for the 9P baseline) |
| Download size | v0.4.0: the zip is 148.5 MB, the MSI 148.5 MB (v0.3.0: 145.4 and 145.4 MB; v0.2.0: 146.1 and 146.2 MB; v0.1.0-preview.2: 120.3 and 125.4 MB, the bundled buildx plugin being most of the growth since). Installed, v0.4.0 takes 273 MB without the sandbox image. The sandbox image's MSI, fetched only on request, is 271.6 MB | ≤ 150 MB (REQ-UX-002) | Yes, with 1.5 MB to spare in v0.4.0 |
| Soak (ADR 0003), `hyperbutler start`, incl. bind mounts and `-p` | 1 h (2026-11-01, before the broker), 12,327 docker commands, none failed: the raw private working set rose 3.4 MiB (allowed 2.0), which is Go reusing pages it had returned; with them added back (`ws_private_adj`) +0.70 MiB against 2.24 MiB. Private bytes, handles, threads, goroutines, heap, vmmem and vmwp flat ([release.md](release.md)) | 24 h, no positive trend | **24 h, 2026-11-03 to 11-04, v0.1.0-rc.1 from the MSI:** 261,338 docker commands, none failed; engine memory, handles, threads and goroutines flat. Two flags explained, not leaks: the Go heap swings with no trend, and the broker keeps a bounded number of Windows RPC thread handles ([release.md](release.md)). Accepted for v0.1.0. **24 h, 2026-11-10 to 11-11, v0.2.0:** 292,074 commands, none failed; commit, heap, handles, threads and goroutines flat; one working-set step after a Defender update, no change in private bytes. Accepted for v0.2.0. **24 h, 2026-11-25 to 11-26, v0.3.0-rc.1:** 303,833 commands, none failed; every judged metric passed, engine commit +0.07 MiB. Accepted for v0.3.0. **24 h, 2026-12-20 to 12-21, v0.4.0-rc.2:** 262,334 commands, none failed; **failed on threads** (29 to 31, +2.2 against 2.0), the rest passed. Not accepted. **24 h, 2026-12-22 to 12-23, v0.4.0-rc.3:** 259,143 commands, none failed; every judged metric passed, engine commit +0.81 MiB. Accepted for v0.4.0 |

Released as v0.1.0 (2026-11-04) without these tests ([docs/release.md](release.md) lists every gate):

- the MSI and its broker service on a clean PC (install, upgrade from preview.1, repair and
  uninstall ran on one machine);
- a real sleep and resume (S3 / Modern Standby), tested in unit tests only;
- the first start after a host reboot, with the broker (idle memory and warm start: done);
- `bench/noadmin`, `bench/net-vpn` and `bench/coexist`;
- REQ-MEM-002 (12 GB guest), the host-disk-full test with the `hyperbutler` CLI, and the
  deferred commit under host memory pressure;
- the integration tests on real hardware (the p99.9 latency tail of ADR 0006 is recorded, not a gate: it is inside the VM, about 10 ms for one request in a thousand while a bulk connection starts);
- the 45 MB working set seen under the soak, profiled and explained.

v0.1.1 (2026-11-05) is a patch release without a new soak: the share file server's change
of direction (bind mounts about twice as fast, [ADR 0007](adr/0007-bind-mounts.md)), the
broker's slots for sessions (off until the sandbox image exists,
[ADR 0009](adr/0009-agent-sandbox.md)) and a retry in the broker client. It was tested from
the release package, through the engine alone and through a foreground broker: `start`,
`hello-world`, a bind mount read and write (about 500 and 880 MB/s for 128 MiB), Compose
with a published port and a bind mount, `stop`. The next soak runs before v0.2.

v0.2.0-rc.1 (2026-11-08) is a pre-release with what came after v0.1.1: `hyperbutler sandbox`
([docs/sandbox.md](sandbox.md), [ADR 0009](adr/0009-agent-sandbox.md)), whose image is a second
MSI that `hyperbutler sandbox install` fetches, with headless Chromium in a session; containers
in `hyperbutler import` (REQ-UX-024); the bundled buildx plugin, so `docker build` uses
BuildKit; `bench/compat-tools` ([compat.md](compat.md)), nine Testcontainers and SDK samples.
Tested on one machine before the tag: both MSIs installed, repaired, upgraded and removed in
each order; a session through the installed broker service; the terminal (keys, resize,
Ctrl+C, leaving and coming back) through a real pseudo console; Playwright's Chromium on
github.com in `dev` mode. Its 24 h soak (2026-11-08 to 11-09, 283,947 docker commands, none
failed) found a slow leak in the share server, about 3.6 MiB of Go heap a day from names
answered "missing" being kept after their bind mount was gone; it is fixed in v0.2.0,
which ships on this run and the fix, and the next 24 h soak runs against v0.2.0
([release.md](release.md)).

v0.2.0 (2026-11-09) is that release candidate with the leak fix. Its own MSIs were checked
before publishing: the Quick Start on a second standard account outside Hyper-V
Administrators, through the broker service, and a sandbox session. Its own 24 h soak
(2026-11-10 to 11-11, 292,074 docker commands, none failed) showed engine commit, Go heap,
goroutines, handles and threads flat; the tool flagged one 14 MiB working-set step that
followed a Defender update and the engine's working-set guard, with no change in private
bytes. Accepted as the gate on 2026-11-12 ([release.md](release.md)).

v0.3.0-rc.1 (2026-11-21) is a pre-release with what came after v0.2.0: dockerd, containerd,
docker-proxy and the runc shim rebuilt without PIE from the pinned Alpine packages' sources
([ADR 0005](adr/0005-guest-image.md), "The engine without PIE"; idle memory 20 to 25 MiB
lower, still over 1.0's 250 MB); `status` and the window's home screen name another program
that listens on a published port (REQ-NET-005); a BuildKit cache bound of 8 GiB unless
`daemon.json` sets one; the working-set guard checks again after a trim; the VM stops only
on a confirmed session end ([ADR 0010](adr/0010-session-end.md)); linux-virt 6.18.62 and
docker-engine 29.9.3. Tested on one machine before the tag, from a snapshot package of the
same commit and its CI guest image, in the engine process: `start`, `hello-world`, a bind
mount read and write, a published port, `docker build` with BuildKit, Compose with a
published port, a wildcard listener on a published port named by `status`, `stop`. Its
24 h soak (2026-11-25 to 11-26, from the MSIs through the broker service, 303,833 docker
commands, none failed) passed every judged metric, with the engine's commit +0.07 MiB
over 23 h; accepted as the gate for v0.3.0 ([release.md](release.md)).

v0.3.0 (2026-11-29) is that release candidate's code; its guest and sandbox images are the
same files the soak ran. Its own MSIs were installed over rc.1 before publishing: through
the broker service, `start`, `hello-world`, a bind mount read and write, a published port
and `stop` passed, and a sandbox session ran and showed its change in `sandbox diff`.

v0.4.0-rc.1 is a pre-release with what came after v0.3.0: managed policy
([policy.md](policy.md), [ADR 0013](adr/0013-enterprise-policy.md)), with the registry
allow-list and `BlockImageLoad` enforced in the VM and `DisableSandbox` in the broker; a
Japanese window; a nightly conformance run on the reference machine
([ADR 0012](adr/0012-conformance-runs-on-a-local-schedule.md)); runc 1.4.5, containerd
2.3.8, linux-virt 6.18.68, docker-engine 29.9.3-r1, compose v5.8.1 and buildx v0.39.1. The
guest's docker-engine does not have the security fixes of 29.10.1 and 29.10.2 yet, because
Alpine v3.24 has not packaged them ([ADR 0005](adr/0005-guest-image.md)). Tested on one
machine before the tag (Windows 11 Home 26300): `bench/policy` on the packages of v0.3.0,
the two policy tests that boot a VM on the new ones, and a snapshot package with its own
broker in the foreground. Its MSIs were installed over v0.3.0 before publishing: through
the broker service, `start`, `hello-world`, a bind mount, a published port, `docker build`,
Compose, a restart and a sandbox session passed. The policy has not been tested with the
broker installed as a service.

v0.4.0-rc.2 is rc.1 with one fix: after a power loss every start was refused, and the
advice was to delete the data disk. The engine now has Windows replay the disk's log
first (REQ-DISK-011, [ADR 0004](adr/0004-hcs-access-broker.md#differencing-data-disks-2026-11-05)),
and `hyperbutler doctor` no longer calls the disk of a running VM broken. The guest
packages are rc.1's. Its 24 h soak (2026-12-20 to 12-21, 262,334 docker
commands, none failed) **failed on one metric**: the engine went from 29 to 31 threads,
+2.2 fitted against an allowed 2.0; memory, handles and goroutines passed. v0.4.0 waits
for a new candidate and its own soak ([release.md](release.md)).

v0.4.0-rc.3 has the fixes of Docker Engine 29.10.1 and 29.10.2 (docker-engine 29.10.2, rebuilt
from Alpine edge's package, [ADR 0005](adr/0005-guest-image.md)) and linux-virt 6.18.70. In the
agent sandbox, `apply` now writes only what a full `diff` printed: a `--stat` list, a diff that
was cut off and a refused `stop` or `rm` used to count as a review too, and `--all` now leaves
out changes whose text the diff did not show. Also fixed: `sandbox diff` could wait for ever,
and `attach` could lose output, when a reply ended on a buffer boundary. Tested on one machine
before the tag (Windows 11 Home 26300), with a local build of the same guest inputs: `bench/compat`
(62 of 62), `bench/compose`, seven of the compat tools (Java and .NET were skipped), a read-only
bind mount, and sandbox sessions with `diff` and `apply`. CVE-2026-135124 itself was not
reproduced. Before publishing, the release's own zip passed `start`, `hello-world`, a bind
mount, a published port, `docker build`, Compose, a restart and a sandbox session, and through
its broker in the foreground a start, a bind mount, a published port and a sandbox session. Its
MSIs were unpacked and compared with what was tested, not installed. Its 24 h soak
(2026-12-22 to 12-23, from the zip with its broker in the foreground, 259,143 docker commands,
none failed) passed on every judged metric ([release.md](release.md)).

Found after it, and in every release with `hyperbutler sandbox` (v0.2.0 to v0.4.0-rc.3): when a
session changed only the letter case of a file name, `diff` listed the deletion and not the
addition, and `apply` deleted the file here. v0.4.0 fixes it;
[sandbox.md](sandbox.md#bringing-the-work-out) says what to do on an older version. In the same
releases, terminal windows can open for a moment, or stay, when a session starts from a git
project and with `sandbox commits`; they are empty and safe to close. Both fixes were checked in
a real sandbox session (2026-12-23).

v0.4.0 (2026-12-23) is v0.4.0-rc.3 with these two fixes; the engine, the broker and the VM images are
built from the same sources. Both of its
MSIs were installed over v0.4.0-rc.2 before publishing, on Windows 11 Home: through the broker
service, hello-world, a bind mount, a published port, `docker build`, Compose and a volume kept
across a restart passed, `start` took 1.7 s, and a sandbox session kept a file renamed only in
letter case, applied a change, fetched a commit, refused a host that is not on the list and
opened no terminal window. The zip passed the same checks without the service. The managed
policy with the broker installed as a service was not tested.

v0.5.0-rc.1 (2026-12-25) is a pre-release with sandbox tasks, `--credential`, task records and
the MCP sandbox tools ([ADR 0014](adr/0014-unattended-agent-tasks.md)), containerd 2.3.9 and linux-virt
6.18.71. Before publishing, on Windows 11 Home, its own files, unpacked from the MSIs and not
installed, passed through their broker in the foreground: `bench/compat` (62 of 62),
`bench/compose`, a volume kept across a restart, and a sandbox task with network limits, `diff`,
`apply` and `commits`. Seven of the compat tools passed on the same guest image (Java and .NET were
skipped). After publishing (2026-12-26), both of its MSIs were installed over v0.4.0 on the same
PC, and the installed files are those of the release. Through the broker service `bench/compat`
(62 of 62), `bench/compose`, a volume kept across a restart, `doctor` and the same kind of sandbox
task passed; the engine started in 1.6 s. Not tested: `--credential` as built with a real key, and
the MCP sandbox tools with a manager started from an ordinary terminal. Its 24 h soak (2026-12-25 to
12-26, 258,100 docker commands, none failed) was flagged on engine threads, handles and adjusted
private bytes: they rose in steps in the first 8 h and were flat for the last 16 h. It was
accepted for v0.5.0 with that exception ([release.md](release.md)).

v0.5.0-rc.2 (2026-12-27) is rc.1 with one fix: the engine and the sandbox manager no longer keep
the administrator rights of the terminal that started them
([ADR 0016](adr/0016-background-processes-without-administrator-rights.md)). Every earlier version
does. Its kernel and system images are byte for byte those of rc.1, so the soak was not run again.
Before publishing, its own files, unpacked from the MSIs and not installed, passed the same checks
as rc.1's. Not tested yet: its MSIs installed, the MCP sandbox tools with a manager started from an
ordinary terminal, and a whole sandbox task with one started from an administrator's terminal.

Bind mounts from Windows paths work but are not yet fast for write-heavy trees: use a
named volume for `node_modules`.
