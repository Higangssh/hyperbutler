# Releasing hyperbutler

This is the checklist for every release, and the description of what the release pipeline
does. A release is a Git tag `vX.Y.Z` (or `vX.Y.Z-pre`) on `main`, a draft GitHub release
built from it by `.github/workflows/release.yml`, and a maintainer who publishes the draft
after every gate below has passed.

Nothing here runs on a developer machine. Release binaries and guest images come only from
GitHub-hosted runners (ADR 0005, Decision 4).

## What a release contains

| Asset | Produced by | What it is |
|---|---|---|
| `hyperbutler-<tag>-windows-amd64.zip` | `dist/package.ps1` | The portable install, below |
| `hyperbutler-<tag>-windows-amd64.msi` | `dist/msi/build-msi.ps1` | The installer, with the broker service ([install.md](install.md)) |
| `hyperbutler-<tag>-sandbox-windows-amd64.msi` | `dist/msi/build-sandbox-msi.ps1`, run by `package.ps1` | The agent sandbox's image, a product of its own ([install.md](install.md#the-agent-sandbox-image)), which `hyperbutler sandbox install` fetches by this name from this release and checks against the hash in `hyperbutler.exe`. **Never replace this asset:** a different file breaks that install for everyone on this version |
| `hyperbutler-<tag>-guest-sources.tar` | `scripts/guest-image/fetch-sources.sh` | Corresponding source of the guest image (GPL and others) |
| `hyperbutler-<tag>-guest-inputs.tar` | `scripts/guest-image/ci-entry.sh` | The signed Alpine packages the image was built from, and the `engine-nonpie` rebuild of two of them (our mirror) |
| `sandbox-sources.tar` (or `.000`, `.001`, ...), `sandbox-sources.tsv`, `SANDBOX-SOURCES.txt` | `scripts/guest-image/sandbox-sources.sh`, `build-sandbox.sh` | Corresponding source of the sandbox image's Debian packages, with its manifest and the text that names it. They keep their artifact names, which that text uses |
| `sandbox-packages.tsv` | `guest/sandbox/build-rootfs.sh` | What is in the sandbox image, by package and source package. It stands in for an SBOM: syft cannot see inside the image's system disk |
| `hyperbutler-<tag>-windows-amd64.spdx.json` | syft 1.55.0 | SBOM of the zip contents |
| `SHA256SUMS` | `release.yml` | SHA-256 of every file above |
| Build provenance | `actions/attest-build-provenance` | SLSA provenance for every file in `SHA256SUMS`, signed through Sigstore. Verify with `gh attestation verify <file> --repo Higangssh/hyperbutler` |

The zip has one top-level folder:

| File | Notes |
|---|---|
| `hyperbutler.exe` | `CGO_ENABLED=0 go build -trimpath -buildvcs=true -ldflags "-s -w -buildid= -X ...imageset.pinnedManifest=<sha256 of image.json>"`. The version is the tag, taken from Git by the Go toolchain; `package.ps1` fails if `go version -m hyperbutler.exe` reports anything else, or if `hyperbutler.exe version --json` does not report the image pin |
| `hyperbutler-broker.exe` | The HCS access broker (ADR 0004), built like `hyperbutler.exe` with the same image pin and `-X main.version=<tag>`; `package.ps1` fails unless `hyperbutler-broker.exe -version-json` reports both. In the zip (listed in `BUILDINFO.txt` and `SHA256SUMS`), and in the MSI, which installs it as the `hyperbutler-broker` service |
| `image/vmlinuz-virt`, `image/initramfs-stage1.gz`, `image/system.vhd`, `image/image.json` | The guest image (ADR 0005 A2b), from the guest-image job. In `image\`, not next to `hyperbutler.exe`, where Explorer shows `system.vhd` as a disk image and a double-click offers to mount it. `hyperbutler start` finds them in the `image\` folder next to `hyperbutler.exe` (`--image-dir` names another), says to extract the zip again if they are missing there and names any left directly next to `hyperbutler.exe` by an older layout, checks `image.json` against the SHA-256 linked into `hyperbutler.exe` and the other files against `image.json` (ADR 0005, Decision 4). `package.ps1 -ImageFiles` names them |
| `clients/docker.exe`, `clients/cli-plugins/docker-compose.exe`, `clients/cli-plugins/docker-buildx.exe` | The docker CLI and the compose and buildx plugins, built by `package.ps1` from the docker/cli, docker/compose and docker/buildx source modules pinned in `dist/clients.lock` (module proxy, sum.golang.org and the lock's `h1:` hash; upstream build tags and version flags, `CGO_ENABLED=0 -trimpath`). Not next to `hyperbutler.exe`, so they never shadow a docker CLI on PATH ([compat.md](compat.md#the-docker-cli-and-docker-desktop)). Their license texts are in `THIRD-PARTY/clients/` |
| `LICENSE`, `NOTICE` | hyperbutler's own |
| `THIRD-PARTY/` | License texts of every Go module linked into `hyperbutler.exe`, the guest binaries or the bundled clients, of the Go standard library, and of every guest package (from the upstream sources), with an index in `README.txt`. The docker/cli and docker/compose LICENSE and NOTICE files (Apache-2.0 §4(a), (d)) and the docker/buildx LICENSE and AUTHORS files (it has no NOTICE) are in `THIRD-PARTY/clients/<name>/` |
| `SOURCE-OFFER.txt` | Names the source bundle by file name, SHA-256 and URL |
| `README.txt`, `BUILDINFO.txt`, `SHA256SUMS` | Quick start; versions, flags, commit and hashes; checksums of every file in the zip |

**Size (REQ-UX-002, ≤ 150 MB):** `package.ps1` fails above 150 MB. The first dry run
(2026-10-30, commit `326f048`, prototype image) gave **79.7 MB zipped** (83,541,023 bytes;
87.6 MB unpacked): initramfs 65.8 MB, `hyperbutler.exe` 13.3 MB, `vmlinuz-virt` 12.6 MB. The
initramfs is already gzip, so zipping saves almost nothing. Record the size of every
release here.

| Release | Zip size | Notes |
|---|---|---|
| (dry run) | 79.7 MB | prototype A2a image, snapshot |
| (dry run, 2026-10-31) | 84.9 MB | A2b image with the Alpine engine, snapshot (89,026,173 bytes; 113.1 MB unpacked) |
| (dry run, 2026-11-01) | 106.7 MB | A2b image (local build, 88 MiB system disk) plus the docker CLI 29.9.2 and compose v5.6.1 built from source (30.4 and 30.0 MB), snapshot (111,857,104 bytes; 173.7 MB unpacked). Docker's prebuilt `docker.exe` would have been 44.9 MB |
| v0.1.0-preview.1 | 116.4 MB | release run (116,415,311 bytes; MSI 121,729,372 bytes) |
| v0.1.0-preview.2 | 120.3 MB | release run, with `hyperbutler-broker.exe` (120,298,176 bytes; 196.7 MB unpacked; MSI 125,358,540 bytes) |
| (dry run, 2026-11-07) | 143.2 MB | the v0.1.1 image plus buildx v0.38.2 from source (69.0 MB, 23.8 MB deflated), snapshot without guest license texts (143,225,514 bytes, 256.1 MB as `package.ps1` counts it; MSI 145,087,564 bytes). The same commit without buildx: 118,635,119 and 125,577,558 bytes, so buildx adds 24.6 MB to the zip and 19.5 MB to the MSI. The v0.1.1 release was 2.0 MB over its image's snapshot (guest license texts), so expect about 145 MB for both: under the limit, 5 MB short of 150,000,000 bytes |
| v0.1.1 | 120.7 MB | release run (120,660,201 bytes; MSI 125,628,960 bytes) |
| v0.2.0-rc.1 | 146.1 MB | release run, with buildx (146,079,649 bytes; MSI 146,219,592 bytes) |
| v0.2.0 | 146.1 MB | release run (146,074,210 bytes; MSI 146,223,688 bytes) |
| v0.3.0-rc.1 | 145.4 MB | release run, non-PIE dockerd and containerd (145,370,513 bytes; MSI 145,379,912 bytes) |
| v0.3.0 | 145.4 MB | release run (145,364,697 bytes; MSI 145,384,008 bytes) |
| v0.4.0-rc.1 | 147.8 MB | release run (147,779,783 bytes; MSI 147,751,456 bytes) |
| v0.4.0-rc.2 | 147.8 MB | release run (147,783,028 bytes; MSI 147,792,416 bytes; 271,272,702 bytes unpacked, the same as installed without the sandbox image) |
| v0.4.0-rc.3 | 148.5 MB | release run (148,517,901 bytes; MSI 148,505,132 bytes; 272,548,007 bytes unpacked). 1.5 MB under the limit |
| v0.4.0 | 148.5 MB | release run (148,516,111 bytes; MSI 148,501,036 bytes; 272,559,231 bytes unpacked) |
| v0.5.0-rc.1 | 149.0 MB | release run (149,005,688 bytes; MSI 149,959,224 bytes; 273,648,745 bytes unpacked) |
| v0.5.0-rc.2 | 149.0 MB | release run (149,010,341 bytes; MSI 149,975,608 bytes; 273,660,009 bytes unpacked) |

The sandbox image's MSI is a separate download, so REQ-UX-002 does not apply; the release's limit
is 1 GiB (`build-sandbox-msi.ps1`, `sandboxmsi.MaxPinBytes`). Record it here too. On a machine it
takes the image files plus the MSI again, which Windows Installer keeps in `C:\Windows\Installer`.

| Release | Sandbox MSI | Image files | Notes |
|---|---|---|---|
| (dry run, 2026-11-07) | 228.1 MB (239,230,976 bytes) | 400,493,520 bytes, of which `system.vhd` 386,925,056 | a local image (snapshot 20261105T000000Z), `CompressionLevel="high"`, about 3 minutes to build on the reference laptop |
| v0.2.0-rc.1, v0.2.0 | 271.5 MB (271,527,936 bytes) | | release runs |
| v0.3.0-rc.1, v0.3.0 | 271.5 MB (271,532,032 bytes) | | release runs |
| v0.4.0-rc.1, v0.4.0-rc.2 | 271.6 MB (271,630,336 bytes) | 442,489,626 bytes installed, of which `system.vhd` 428,868,096 | release runs; the same image, so an rc.1 install matches rc.2 |
| v0.4.0-rc.3 | 271.6 MB (271,609,856 bytes) | 442,502,000 bytes unpacked, of which `system.vhd` 428,868,096 | release run, on linux-virt 6.18.70 |
| v0.4.0 | 271.6 MB (271,609,856 bytes) | 442,501,995 bytes unpacked | release run |
| v0.5.0-rc.1 | 271.6 MB (271,638,528 bytes) | `system.vhd` 428,868,096 bytes | release run, on linux-virt 6.18.71 |
| v0.5.0-rc.2 | 271.6 MB (271,638,528 bytes) | `system.vhd` 428,868,096 bytes | release run; the same system disk as rc.1 |

The release is x64 only. Docker publishes no Windows arm64 docker CLI; since it is built
from source here, an arm64 release would only need `GOARCH=arm64`, but the guest image is
x86_64 and does not boot on ARM64, so there is no arm64 release yet (on ARM64 Windows the
x64 programs would run under emulation; the VM would not).

There is no installer and nothing needs admin rights to install: unzip, add the folder to
the user PATH, run `hyperbutler start` (REQ-PLAT-003). The one-time prerequisites (the Virtual
Machine Platform feature, and Hyper-V Administrators membership, since the zip installs
no ADR 0004 broker service; the MSI does, and needs no membership) do need an
administrator; the README says so.

## How the pipeline works

`release.yml` runs only on a pushed tag matching `v*.*.*`. Its jobs:

1. **guest-image** (`guest-image.yml`, reusable, also run by `ci.yml` on every PR):
   - `ubuntu-latest`, inside `alpine:3.24.3` pinned by index digest. The container's
     `/etc/apk/keys` is the trust root.
   - `fetch-verify.sh` downloads every entry of the lock file (https only), checks its
     SHA-256 pin, and runs `apk verify` on every `.apk`. That checks the RSA signature
     against the Alpine keys and the hash chain over the package contents. It also checks
     that the signed `.PKGINFO` names the pinned file.
   - **Strict mode** rejects any input that is not a signed Alpine package, because
     neither its signature nor its source can be verified, with one exception:
     `engine-nonpie`, dockerd, docker-proxy, containerd and the shim rebuilt without PIE by
     this project's CI from the pinned packages' aports commits (ADR 0005, "The engine
     without PIE"). Its trust is its sha256 pin, which `nonpie-engine.yml` checks by
     rebuilding it; its BUILDINFO.txt only ties it to the pinned packages, so a stale pin
     fails. Strict mode is the workflow's default, and both `ci.yml` (every PR and push)
     and `release.yml` set it; a PR that adds another kind of input fails.
   - The build script (input `build-script`, default `scripts/guest-image/build-system.sh`)
     builds the A2b image: `vmlinuz-virt`, `initramfs-stage1.gz`, `system.vhd` and
     `image.json`. Its contract is in that file. It is the Linux port of
     `guest/prototype/build.ps1` and runs the same `mkfs-erofs.sh`, with `erofs-utils`
     at the version both pin.
   - `fetch-sources.sh` takes each package's origin and aports commit from its signed
     `.PKGINFO`, fetches that aports directory (the commit hash pins its content), and
     runs `abuild fetch verify`, which downloads the upstream archives and checks the
     APKBUILD's sha512sums. The result is the source bundle and the license texts.
   - Outputs: image files, `guest-inputs.tsv`, `BUILDINFO.txt`, `licenses/`,
     `guest-sources.tar`, `guest-inputs.tar`, `SHA256SUMS`. The job passes the digest of
     `SHA256SUMS` to the next job as a job output.
   - `kernel-modules.tar` (`modules/<kver>/...`, sorted, fixed time and owner) is for the
     next job. `package.ps1` copies only its `-ImageFiles`, so it stays out of the zip.
   - **sandbox-image** (`sandbox-image.yml`, reusable, also run by `ci.yml`; needs
     guest-image) checks that artifact against the job's digest, then runs
     `scripts/guest-image/build-sandbox.sh`: the kernel version in the bzImage header must
     name the one directory in `kernel-modules.tar`, and the Debian system comes from the
     digest-pinned container and snapshot in `guest/sandbox/debian.lock`. Outputs:
     `vmlinuz-virt`, `initramfs-stage1.gz`, `system.vhd`, `image.json`,
     `sandbox-packages.tsv`, `BUILDINFO.txt`, and with sources `sandbox-sources.tar`,
     `sandbox-sources.tsv`, `SANDBOX-SOURCES.txt`; `SHA256SUMS` over all of them. The artifact
     (`sandbox-image-release`, 14 days) goes to package for the image and to publish for the
     source bundle, so a failure here stops the release.
2. **package** (`windows-latest`):
   - Checks that the tag is a semver tag, that it is HEAD, and that it is on `origin/main`.
   - Checks the guest and sandbox artifacts against the digests from job 1, then runs
     `dist/package.ps1` without `-Snapshot`, so every check is fatal. It builds the sandbox
     image's MSI with WiX, links the SHA-256 of the checked `image.json`s into `hyperbutler.exe`
     and `hyperbutler-broker.exe` and the MSI's SHA-256, name and size into `hyperbutler.exe`,
     and fails unless both report them, so the release fails without the sandbox image or its
     pin. It builds the docker CLI, compose and buildx from the
     source modules in `dist/clients.lock` (through the Go module proxy, checked against
     sum.golang.org and the lock).
3. **sbom** (`ubuntu-latest`, no permissions at all): syft, installed from the release
   tarball checked against its pinned SHA-256, scans the unpacked zip.
4. **publish** (`ubuntu-latest`, environment `release`):
   - The only job with write permissions (`contents`, `id-token`, `attestations`). It does
     not check out the repository and runs no repository code.
   - It checks every asset against the digests from the earlier jobs, the sandbox MSI also by
     the name `hyperbutler.exe` will ask for, takes the sandbox source bundle from the
     sandbox-image artifact after checking that against its digest, writes
     `SHA256SUMS`, attests it, and creates a **draft** release with `gh release create
     --draft --verify-tag`.

Supply-chain rules the workflows follow:

- Every action is pinned by full commit SHA, with the version in a comment. Downloaded
  tools (golangci-lint, syft, shellcheck for local checks) are pinned by SHA-256. The
  bundled docker CLI, compose and buildx are built from source modules pinned by their `h1:`
  hash (`dist/clients.lock`), never downloaded as binaries.
- Top-level `permissions: {}` in `release.yml`, `contents: read` elsewhere. Write
  permissions only in `publish`.
- `persist-credentials: false` on every checkout.
- No caches in the guest-image, sandbox-image and release jobs, so a PR run cannot poison a release
  build. `setup-go` runs with `cache: false` there.
- Workflow inputs reach shell code only through environment variables, and
  `ci-entry.sh` validates them (relative paths inside the repository, plain file names).
- Artifacts are only exchanged within one run, and each consumer checks them against a
  digest from a job output.

Known limits of the image build:

- The build tools in the container (`curl`, GNU `tar`, `gzip`, `xz`, `git`, `abuild`)
  come from the pinned Alpine release's current index, signed but not version-pinned.
  Their versions are recorded in `BUILDINFO.txt`. The image inputs themselves are
  pinned; the tools are not, so the build is not hermetic across days. `erofs-utils`,
  whose output is the system disk, is version-pinned (`1.9.1-r0`, signed, not
  hash-pinned; ADR 0005 Follow-up 8): when Alpine drops that revision the build fails
  instead of changing.
- Go comes from `actions/setup-go` on the runner (glibc host) and is mounted into the
  musl container. The official toolchain binaries are statically linked and the guest
  binaries are built with `CGO_ENABLED=0`; the first CI run confirms it.

Maintainer settings that the files cannot enforce:

- Give the `release` environment required reviewers and restrict it to tags `v*`.
- Protect `v*` tags (a tag ruleset) so only maintainers can create them.
- Keep "Allow GitHub Actions to create and approve pull requests" off.

## Checklist

Tick every item in the release PR or issue, with a link to the evidence. A gate that is not
met blocks the release. Changing a gate needs an ADR change, not a waiver here.

**Preview releases** (`vX.Y.Z-preview.N`, decided 2026-11-02) are published as GitHub
pre-releases before every gate is met, so people can try hyperbutler while the gates run.
For a preview: sections 2 (licenses) and 3 (cut the release) apply in full; section 1's
gates that are not met yet are listed by name in the release notes and in the README's
status, never left out. The release `vX.Y.Z` itself still needs every gate below; the 24 h
soak runs separately and its result goes here.

### 1. Release gates from the ADRs

**ADR 0003 (implementation language: leak guardrails)**
- [x] The **24 h soak** (`bench/soak`) passed on self-hosted Hyper-V hardware against the
  release candidate, with the diag endpoint on: no positive trend in private working set,
  handles, threads or goroutines. Attach the report. Since 2026-11-01 the engine's
  private working set and private bytes are judged with `heap_released` added back
  (`ws_private_adj`, `private_bytes_adj`; ADR 0003, guardrail 3).
  - 1 h main gate, 2026-11-01, engine built from main at 0012298 (the commits after it to e232f5c change only benches, tests and docs), local A2b image, with bind mounts and a
    published port: 12327 docker commands, 0 failed. **FAIL on the raw private working
    set** (`ws_private`, judged at the time: +3.4 MiB over the 50 min window against an
    allowed 2.0 MiB). The adjusted metric was flat: re-judged from the CSV
    (`soak -judge`), `ws_private_adj` grew +0.70 MiB against an allowed 2.24 MiB and
    `private_bytes_adj` +0.49 MiB against 4.65 MiB, so the run **passes** under the
    current gate. Private
    bytes, handles, threads, goroutines, heap in use, vmmem and vmwp passed. The Go heap
    profiles at the end of the warm-up and of the run are the same (diff ≈ 0), and Go
    `Sys` is flat at 41.3 MiB from minute 35. About 2.4 MiB of the rise is Go reusing
    pages it had returned (`heap_released` 7.2 → 4.8 MiB), which is bounded by the heap
    size; private bytes outside Go grew about 2 MiB/h in the second half and were
    flattening. Explained afterwards: Go `Sys` and the Windows heaps
    (1.27 MiB) were flat after the warm-up, the growth was inside Go's heap arenas being
    recommitted, and `private_bytes + heap_released` went from 93.77 to 93.80 MiB over
    the window. Not a leak; the 24 h run is still the release gate.
  - 45 min run, 2026-11-01, the same engine build and image, with bind mounts and a published port, 10 min warm-up (35 min window): 9160 docker commands, 0 failed.
    **FAIL on the raw private working set** (+3.6 MiB against an allowed 2.0 MiB), the
    rest passed. Re-judged from the CSV: `ws_private_adj` +0.54 MiB against 2.25 MiB,
    `private_bytes_adj` +0.07 MiB against 4.69 MiB: **pass**.
  - **24 h run**, 2026-11-03 20:25 to 2026-11-04 20:25 KST, installed v0.1.0-rc.1 (MSI),
    1 h warm-up (23 h window), bind mounts and a published port: 261338 docker commands,
    0 failed. The soak tool reported **FAIL on two metrics**; both are explained below and
    the maintainer accepted the run for v0.1.0 on 2026-11-04. Every other metric passed:
    `ws_private_adj` -0.66 MiB, `private_bytes_adj` +0.08 MiB, engine handles, threads
    and goroutines +0, vmmem +5.7 MiB against 64 MiB, vmwp and broker private bytes flat.
    - `heap_inuse`: fitted growth +3.2 MiB against an allowed 1.7 MiB. Hourly samples
      swing between 11 and 23 MiB with no trend, and private bytes (adjusted) stayed at
      97.2 MiB from hour 3 to the end, so the Go heap is reused, not leaked.
    - `broker_handles`: +53.8 against an allowed 20. The count was flat at 400 except a
      +44 step at 13.5 h, when a second engine used the broker at the same time.
      Afterwards, 93 start/stop cycles of a second, isolated engine took the broker from
      439 to 461, and it stayed at 461 for the last 13. A per-type handle count showed only
      Thread (+3) and Event (+5) handles growing. The Windows RPC runtime (rpcrt4, used by
      the HCS client) keeps one thread handle and one or two events for each OS thread that
      makes its first RPC call, until that thread exits. Go never retires its OS threads.
      300 broker sessions in-process added no handles beyond one new Go thread. The cost is
      one-time per thread and bounded by the size of the thread pool (about 50 handles), so
      this is not a per-session leak. Follow-up: judge the broker's handles by the slope
      after the last concurrency change, or make every HCS call on one fixed thread.
  - **24 h run for v0.2.0**, 2026-11-08 13:25 to 2026-11-09 13:25 KST, installed
    v0.2.0-rc.1 (both MSIs), 1 h warm-up (23 h window), bind mounts and a published port:
    283947 docker commands, 0 failed. The soak tool reported **FAIL on `heap_inuse`**
    (+3.6 MiB against an allowed 1.9 MiB); every other metric passed, with
    `ws_private_adj` +1.5 MiB against 2.4 MiB, `private_bytes_adj` +0.02 MiB, engine and
    broker handles, threads and goroutines +0. Unlike v0.1.0 this growth was a leak: the
    heap profile at the end has 2.1 MiB in the share server's map of names it answered
    "missing" (`lookupBody`) and 1 MiB in the names, none of it at the end of the
    warm-up. Entries were removed only when the name was created, so every bind mount
    left its entries behind, up to `MaxNodes`. Fixed on main in 6b731b0 (entries older
    than twice the negative TTL are pruned). A 1 h run of the fix (2026-11-09, 11825
    docker commands, 0 failed) passed with no share allocations in its end profile, but
    1 h is too short to tell this growth from noise (rc.1 grew about 1200 entries in its
    first hour, below the profile's sampling). **Accepted for v0.2.0** (2026-11-09): this
    run plus the fix, which a unit test covers (`TestNegativePruned`); the share server's
    other maps were checked for the same pattern and are bounded. The next 24 h soak
    runs against v0.2.0 itself and gates v0.3.
  - **24 h run of v0.2.0 itself**, 2026-11-10 23:25 to 2026-11-11 23:25 KST, installed
    v0.2.0 (both MSIs), started by a one-shot scheduled task under a headless console,
    1 h warm-up (23 h window), bind mounts and a published port: 292074 docker commands,
    0 failed. (Two earlier attempts ended early: one when the engine stopped on a
    session-end query during an app update, fixed on main in 5c61db3 and ADR 0010; one
    from a console close event at 9 h 52 min.) The soak tool reported **FAIL on
    `ws_private_adj`** (+10.6 MiB against an allowed 3.1 MiB); every other metric
    passed: `private_bytes_adj` +0.17 MiB, `heap_inuse` -0.08 MiB, goroutines +0,
    handles +10.8 against 21.3, threads +1.3 against 2.0, vmmem, vmwp and the broker flat.
    The heap profile at the end has the same owners as at the end of the warm-up, 1 MiB
    smaller. The share server leak of rc.1 is gone.
    - `ws_private_adj` is not a trend: the working set stayed at 42 MiB for 10.8 h, then
      at 10:16:38, 26 s after a Defender security intelligence update was installed, it
      dropped to 37 MiB and refaulted to 56 MiB, where it stayed for 13 h. A second
      Defender update at 23:10 was followed by a drop to 9 MiB. The engine's
      working-set guard counted exactly these two trims (`working_set_trims` 0 → 2).
      Private bytes did not move at either point, so no memory was allocated: pages the
      engine had already committed were made resident by an outside reader. Re-judged
      from the CSV, the 10 h before the step and the 13 h after it each pass every metric.
    - Handles (+8) and threads (+1) stepped once at 11:05, a few minutes after another
      antivirus product's services started, and stayed flat afterwards. Go keeps the OS
      thread it adds for a blocking call; one step in 23 h is not a trend. Not traced.
    - **Accepted for v0.2.0** by the maintainer (2026-11-12) as the 24 h gate, with this
      exception recorded. Follow-ups: record `working_set_trims` in every sample and have
      the judge flag a step that coincides with a trim; consider judging commit
      (`private_bytes_adj`) as the primary memory metric; the working-set guard does not
      restore the earlier level after a partial outside read. The first two are done
      (2026-11-14): the CSV has `ws_trims` and the table notes each trim, and the engine's
      memory is judged on its commit, held to the working set's allowance (ADR 0003,
      guardrail 3). Re-judged that way this run passes. For the third, the guard now
      checks again from five minutes after a trim and trims again (at most twice) if the working set is
      still 8 MiB above the pre-read low with the commit flat (2026-11-16,
      docs/research/mem-reclaim.md, section 3); not yet seen working in a soak.
  - **24 h run for v0.3.0**, 2026-11-25 10:01 to 2026-11-26 10:01 KST, installed
    v0.3.0-rc.1 (both MSIs, the engine through the broker service), started by a one-shot
    scheduled task under a headless console, 1 h warm-up (23 h window), bind mounts and a
    published port: 303833 docker commands, 0 failed. The soak tool reported **PASS** on
    every judged metric: `private_bytes_adj` +0.07 MiB against an allowed 2.1 MiB,
    `heap_inuse` +0.10 MiB against 1.6 MiB, goroutines, handles and threads +0, vmmem
    +12.5 MiB against 64 MiB, vmwp, broker private bytes and broker handles flat. The
    working-set guard trimmed three times (2 h 24 min, 7 h 41 min, 15 h 5 min), each time
    with private bytes unchanged, and the working set came back to 37 to 47 MiB; none
    needed the second check's extra trim. The heap profile at the end is 1.6 MiB smaller
    than at the end of the warm-up, with no new owner. **Accepted for v0.3.0**
    (2026-11-26).
  - **24 h run for v0.4.0**, 2026-12-20 22:30 to 2026-12-21 22:30 KST, installed
    v0.4.0-rc.2 (the engine through the broker service), started by a one-shot scheduled
    task under a headless console, 1 h warm-up (23 h window), bind mounts and a published
    port: 262334 docker commands, 0 failed. The soak tool reported **FAIL on `threads`**
    (fitted growth +2.2 against an allowed 2.0); every other judged metric passed:
    `private_bytes_adj` +0.13 MiB against 2.1 MiB, `heap_inuse` +0.19 MiB against
    1.6 MiB, goroutines +0, handles +17.9 against 21.2, vmmem +6.7 MiB against 64 MiB,
    vmwp, broker private bytes and broker handles flat.
    - The count went from 29 to 30 at 5 h 28 min and to 31 at 14 h 29 min, and stayed
      there. In the runs of v0.2.0 and v0.3.0-rc.1 it also settled at 31, but had got
      there by 11 h 44 min and 4 h 34 min, so the fit saw less of a slope. The goroutines
      blocked in a system call are the same seven at the end of the warm-up and of the run.
      That fits the Go runtime keeping a thread it added when several calls blocked at
      once, and does not prove it: nothing recorded who owned the two threads.
    - Measured afterwards on the same build (2026-12-22, one 35 s run on an isolated
      engine): 152 containers with a bind mount and a published port, in bursts of 1, 8
      and 16 at a time. The engine had 21 threads idle, 24 one at a time, 25 at 8 and 28
      at 16, and stayed at 28 through four more bursts of 16. The count follows the
      highest concurrency so far, not the number of containers.
    - **Not accepted; v0.4.0 waits for another 24 h run.** The next candidate also takes
      the Docker 29.10 security fixes, a guest change that needs its own soak. The soak
      now records how many threads the Go runtime owns (`go_threads`) and the
      thread-creation profile, to settle the question.
  - **Second 24 h run for v0.4.0**, 2026-12-22 16:46 to 2026-12-23 16:46 KST, v0.4.0-rc.3
    from its release zip, not installed: the engine ran through rc.3's own broker in the
    foreground, not the installed service. Started by a one-shot scheduled task under a
    headless console, 1 h warm-up (23 h window), bind mounts and a published port: 259143
    docker commands, 0 failed. The soak tool reported **PASS** on every judged metric:
    `private_bytes_adj` +0.81 MiB against an allowed 2.3 MiB, `heap_inuse` +0.20 MiB against
    1.6 MiB, goroutines and threads +0, handles +12.3 against 21.7, vmmem +6.1 MiB against
    64 MiB, vmwp and broker handles flat, broker private bytes +0.32 MiB against 5.4 MiB.
    - The threads were 31 from the end of the warm-up and 32 from 11.3 h on; at that point
      the Go runtime's own count (`go_threads`) went from 30 to 31. So the one that stayed is
      the runtime's, as assumed after the first run.
    - The working set is reported, not judged. It was 41 to 44 MiB for 12 h and 50 to 52 MiB
      after the guard's second trim (12 h 53 min). Private bytes (89 to 92 MiB) and the heap
      did not move with it, and the heap profile has no new owner. The trims came at
      2 h 10 min, 12 h 53 min and 20 h 31 min.
    - **Accepted for v0.4.0** (2026-12-23), which is rc.3 with two fixes in the agent
      sandbox; the engine, the broker and the guest are the same. The engine through the installed broker service had its 24 h in the first run.
  - **24 h run for v0.5.0**, 2026-12-25 15:41 to 2026-12-26 15:41 KST, v0.5.0-rc.1 from its
    release zip, not installed: the engine ran through rc.1's own broker in the foreground,
    not the installed service. Started by a one-shot scheduled task under a headless console,
    1 h warm-up (23 h window), bind mounts and a published port: 258100 docker commands,
    0 failed. The soak tool reported **FAIL on three metrics**: `private_bytes_adj` (level
    +4.66 MiB against an allowed 2.30 MiB), handles (+24 against 21.8) and threads (+3 against
    2.0). Every other judged metric passed: goroutines +0, `heap_inuse` +0.25 MiB against
    1.65 MiB, vmmem +7.4 MiB against 64 MiB, vmwp, broker private bytes and broker handles
    flat.
    - Threads went from 28 to 32 in four steps (2.05, 4.66, 5.54 and 7.71 h) and stayed at 32
      for the last 16 h. The Go runtime's own count (`go_threads`) made the same four steps, 27
      to 31, so all four are the runtime's. The last two runs ended at 31 and 32; this one had
      fewer at the end of its warm-up (28, against 29 and 31). What made the runtime add each
      one is not recorded.
    - Handles rose with the threads, 402 to 435, and were flat after the last one. The second
      run for v0.4.0 ended at 436.
    - `private_bytes_adj` rose almost all at once, at 4.89 h, when the Go runtime added 4 MiB to
      its heap's address space, its smallest unit. Of that, 3.4 MiB showed up in
      `heap_released`, which this metric adds back, while private bytes rose 0.6 MiB. Private
      bytes without the adjustment rose 1.46 MiB over the window, within the allowance, to
      90.8 MiB (91.2 MiB at the end of the second v0.4.0 run). The heap profile has no new
      owner.
    - Re-judged from the CSV without the first 8 h, the remaining 16 h pass every metric, with
      `private_bytes_adj` +0.30 MiB and handles and threads +0. That window was chosen after
      seeing the data: it shows that the growth stopped, and is not a pass of the gate.
    - **Accepted for v0.5.0** by the maintainer (2026-12-26) as the 24 h gate, with this
      exception recorded.
- [ ] The 45 MB working set seen under the soak workload is profiled and explained
  (ADR 0003, Consequences) before any memory budget is claimed.
- [x] `go test -race ./...` and the goleak meta-test pass on Windows and Linux (CI).
  2026-11-03, v0.1.0-rc.1: CI on 9ae259c, d54b020 and a12c89a green: `go test -race ./...`
  on Windows (every TestMain runs goleak), `./guest/... ./internal/leaktest/...` on Linux.

**ADR 0002 (HCS backend)**
- [ ] **Host disk full:** the free-space guard test (`docs/research/disk-reclaim.md`,
  "Free-space guard") is repeated with the released `hyperbutler` CLI on a small test volume:
  the guest gets `ENOSPC`, no ext4 errors, no lost files, and the VM pauses at the floor
  (REQ-DISK-004/005).
- [ ] **Deferred commit under host memory pressure** is tested (ADR 0002, Consequences).
- [ ] The integration tests (`go test -tags integration ./...`) pass on real hardware with
  the current Windows 11 build, on Home, and on Pro if available, because the HCS schema
  fields hyperbutler uses are undocumented.
- [ ] REQ-MEM-002 (`bench/mem-reclaim`, 12 GB guest) is measured against the release
  candidate and recorded in `docs/research/mem-reclaim.md`, with the engine and VM split
  the bench prints. 2026-10-31 to 11-01, release configuration (the engine's
  working-set guard): 5 of 5 runs with `-sampler nt` passed (441.8 to 457.3 MiB at
  +60 s, at most 461.5 MiB from +60 s on, against 476.8 MiB); 2 of 3 with `-sampler cim`,
  which provokes an outside read of the engine's memory: the read puts the total over the
  limit for about 4 s until the guard trims, and one trim landed at +60.1 s. Run it
  several times, with both samplers, and record every run, not the best one. Check the
  engine log for `working set emptied` lines in the `-sampler nt` runs (none so far) and
  that the engine logs `partialRule=true` at start.

**ADR 0006 (guest networking)**
- [ ] `bench/net-perf` against the release candidate: bulk paths not below the ADR's
  2026-10-31 numbers by more than run-to-run noise, connections per second with no
  errors.
- [ ] **LAN registry pull** (manual, `bench/net-lan`, when a second machine on a wired
  link is available): a large image from `registry:2` on that machine, through the stack
  and through HNS NAT, within 20% of each other (the gate ADR 0006 deferred to here).
  It blocks the release.
  - Partial run (2026-10-31), not the gate: `registry:2` on a Raspberry Pi 5 (1 Gbit wired),
    the Windows host on a 100 Mbit USB adapter. Three 100 MB blobs fetched in parallel over
    HTTP, three runs each: host `curl.exe` 94.5 Mbit/s, a container through the stack
    94.0 Mbit/s (99.5%). Both hit the 100 Mbit link, so this only shows the stack costs
    nothing at that speed. Not a `docker pull`: there is no way yet to set
    `insecure-registries` for the guest's dockerd. The gate still needs a 1 Gbit host link
    and the HNS NAT comparison.
  - 1 Gbit run (2026-11-01): the same Pi, the Windows host on a 1 Gbit USB adapter
    (Realtek USB GbE, link 1 Gbps), an amd64 image of three 256 MiB random layers in
    `registry:2`, the Pi's page cache warmed. Three blobs in parallel, three runs each:
    host `curl.exe` 916-941 Mbit/s, a container through the stack (busybox `wget`)
    929-931 Mbit/s (99% of the host). A real `docker pull` through the stack
    (`insecure-registries` in daemon.json; download, digest check and extraction):
    735-861 Mbit/s over 30 back-to-back pull/rmi cycles, 0 failed. HNS NAT was not run:
    it needs an HNS network created on the host, a system change. HNS NAT is a VM path
    too, so it cannot beat the host's own rate, and the stack is within 1% of that.
    This meets the gate's intent against an upper bound of NAT, and on 2026-11-01 the
    maintainer accepted the host's own rate as the baseline (ADR 0006, "Gate
    amendment"). **Met.** Repeat the 30-cycle pull loop against the release candidate.
  - The same run found a silent corruption bug in the host-to-guest link: about 1 in 10
    back-to-back pulls failed with "unexpected commit digest" until it was fixed
    (036c062; [guest-networking.md](research/guest-networking.md), "Layer digest
    mismatches on LAN pulls (2026-11-01)"). The 30 clean cycles above are after the fix.

**ADR 0005 (guest image)**
- [x] The image comes from the release run's guest-image job in strict mode, so every
  input is a signed Alpine package or the `engine-nonpie` rebuild of two of them (since
  2026-11-16; check its last `nonpie-engine.yml` run matched the pin). Since 2026-10-31 the engine is Alpine's
  `docker-engine`, `containerd`, `runc` and `tini-static` (ADR 0005, "Docker Engine from
  Alpine"), and CI runs strict on every PR, so this holds unless that job was skipped.
  2026-11-03, v0.1.0-rc.1: the release run 41620846473 built it with `strict: true` /
  `HYPERBUTLER_STRICT: 1`.
- [x] Moby, containerd and runc LICENSE and NOTICE files are in `THIRD-PARTY/guest/`
  (Apache-2.0 §4(a) and (d)): `guest/docker/moby-<ver>/`, `guest/containerd/...`,
  `guest/runc/...`. `fetch-sources.sh` takes them from the upstream tarballs.
  2026-11-03, v0.1.0-rc.1: the zip has `THIRD-PARTY/guest/docker/moby-29.9.2`,
  `docker/cli-29.9.2`, `containerd/containerd-2.3.7` and `runc/runc-1.4.3`, each with
  LICENSE and NOTICE.
- [x] The Alpine `docker`, `containerd` and `runc` packages in the lock are not behind an
  upstream security release by more than 7 days (ADR 0005, revisit rule). Bump the lock
  if they are; move to building from source if Alpine has not caught up.
  2026-11-03, v0.1.0-rc.1: checked against upstream releases and advisories:
  moby/docker-cli 29.9.2 (latest), containerd 2.3.7 (fixes the 2026-10-13 advisories),
  runc 1.4.3 (no advisory since 2026-06-13, fixed in 1.4.3) are current; Alpine v3.24
  ships exactly these. Not in this rule but found with it: linux-virt 6.18.59 is one point
  release behind 6.18.60 (2026-10-30, in v3.24); Alpine drops superseded kernels from the
  mirrors (6.18.58 went that way): bumped to 6.18.60-r0 the same day, for rc.2.
  Since 2026-11-12 a dropped package no longer breaks the build (the `guest-inputs`
  copy, ADR 0005), so check the release's guest-image log: a "gone upstream; using the
  guest-inputs copy" warning means Alpine has replaced that pin, and the rule above
  decides whether to bump it before the tag.
- [ ] After a `docker-engine` bump, dockerd still honours hyperbutler's build cache policy
  (ADR 0011; an older or newer dockerd may ignore unknown `builder.gc` keys without an
  error): with no user daemon.json, `docker buildx inspect` lists a rule with
  "Max Used Space: 8GiB" (or the bytes of 8 GiB).
- [ ] After a `docker-engine` or `containerd` bump, the `engine-nonpie` pin is rebuilt
  (ADR 0005, "The engine without PIE"): run `nonpie-engine.yml`, upload the tar it makes
  to guest-inputs, and pin the line it prints. The guest-image build refuses a pin whose
  BUILDINFO.txt names other aports commits, and the workflow fails when a rebuild does
  not give the pinned bytes.
- [ ] `hyperbutler.exe` checks the guest image files against hashes embedded at build time
  (Decision 4): `hyperbutler version --json` of the released binary says
  `"imagePinned": true` with the `image.json` SHA-256 from the guest-image job, and a
  start with one byte of `image.json` changed is refused. Implemented 2026-11-01
  (`internal/engine/imagepin.go`); `package.ps1` fails when the pin is missing.

**Bundled clients (`dist/clients.lock`)**
- [x] `docker-cli` follows the guest's Docker Engine version and `docker-compose` is the
  current release, neither behind an upstream security release by more than 7 days.
  2026-11-03, v0.1.0-rc.1: docker-cli 29.9.2 = the guest engine; compose v5.7.0 is the
  latest (2026-11-02).
- [x] `clients\docker.exe version` and `docker compose version` from the zip print the
  pinned versions, against the release candidate.
  2026-11-03, v0.1.0-rc.1: `Docker version 29.9.2, build a82e528`, `Docker Compose version
  v5.7.0` from the zip.
- [ ] `docker-buildx` is the current release, and `docker buildx version` from the zip
  prints the pinned version, against the release candidate. So far a snapshot only,
  2026-11-07: `github.com/docker/buildx v0.38.2 3c4cbd3...`, the latest (2026-11-03).
- [x] REQ-MEM-001: idle memory ≤ 400 MB (`bench/mem-idle`) against the release candidate.
  2026-11-01, main at 0012298 with a local A2b image: median 313.9 MiB (329 MB; engine 19.1,
  vmmem 289.3, vmwp 5.5 MiB), PASS. The engine's working set rose from 7.3 to 19.8 MiB over
  the window (+21.7 MiB/h); the 24 h soak must show whether that levels off.
  2026-11-03, v0.1.0-preview.2 from its MSI, through the broker service, `bench/mem-idle`
  counting the broker: median **360.8 MiB (378 MB)**, PASS (engine 20.1, vmmem 296.5,
  vmwp 5.4, broker service 38.8 MiB). The broker is a third of the margin left. The same
  broker binary in the foreground holds 3.5 MiB (5 MiB with a VM): as a service its
  untouched 32 MiB FIPS buffer had become resident, the outside-read signature the
  engine's working-set guard already handles. Changed: the service empties its working
  set once at start (a scan as it is created would otherwise set the guard's cold level)
  and then runs that guard; it logs the guard's starting readings to the Application
  event log. To verify with the release candidate: the broker's private working set at
  idle, and any "working set emptied" events.
  2026-11-03, v0.1.0-rc.1 from its MSI (upgrade over preview.2), same bench: median
  **319.3 MiB (335 MB)**, PASS (engine 20.5, vmmem 286.9, vmwp 5.0, broker service
  6.9 MiB). Verified: the service logged "working-set guard started (partial rule true;
  trimmed first true: private working set 430080, …, data section 114688)", and the
  broker went from 38.8 to 6.9 MiB.
- [ ] REQ-START-001 is re-measured with the release image (20 runs, warm), and the first
  start after a host reboot is reported separately. 2026-11-01, same build and image:
  median 1.48 s, p95 1.49 s over 20 runs (1 warm-up discarded), stop median 1.28 s, PASS.
  Not a first start after a reboot (host up 48 h).
  2026-11-03, v0.1.0-preview.2 from its MSI, through the broker service: median **1.94 s**,
  p95 1.96 s over 20 runs (1 warm-up discarded), stop median 1.66 s, PASS. The broker adds
  about 0.46 s to the start and 0.38 s to the stop against the in-process start, with
  almost no spread (1.93 to 1.96 s). Explained the same day: not the broker (a
  foreground broker and the service gave the same 1.86 s), but `start` waiting for the
  new VM's first guest file-system report for the REQ-DISK-009 warning, about 0.42 s on
  every start (hyperbutlerd's report at connect predates the guard's first budget and is
  not published; the next comes a second later). Fixed: a fresh start judges the warning
  from the previous run's last report of the same data disk, which cannot change while
  no VM runs; with no such report for an existing disk it still waits. Re-measure with
  the release candidate.
  2026-11-03, v0.1.0-rc.1 from its MSI, through the broker service: median **1.44 s**,
  p95 1.45 s over 20 runs (1 warm-up discarded), stop median 1.56 s, PASS. The 0.42 s
  wait is gone; the start through the broker now matches the in-process 1.48 s.

**ADR 0006 (guest networking)**
- [x] Every row of the ADR 0006 acceptance gate reads "Yes" ("Gate results"), or ADR 0006
  is changed to the HNS NAT fallback. The rows are: guest-to-host TCP ≥ 50% of raw hvsock
  on the same boot, under the shipped buffer bound; host CPU ≤ 1 core per Gbit/s; a LAN
  registry pull within 20% of HNS NAT; idle stack memory within REQ-MEM-001; split DNS,
  public DNS and a VPN-only address in one run with the VPN connected; p99 small-request
  latency recorded idle and under load next to raw hvsock (the open p99.9 tail of about
  11 ms explained). On 2026-11-01 every row but the p99.9 tail explanation reads "Yes":
  the throughput row since the 2026-10-31 work (median 69% of raw hvsock), and the LAN row
  against the host's own rate. The tail of about 11 ms under a reconnecting load is still
  an open item in ADR 0006.
  2026-11-03: the tail row is changed from "explained" to "recorded" (ADR 0006, after
  "Gate results"): measured on the host side alone it does not occur (p99.9 0.6-0.9 ms
  with 35 reconnects), so it is inside the VM; the guest-side experiments come after
  v0.1.0. One request in a thousand is delayed by about 10 ms while a bulk connection
  starts, which no person notices; p50 and p99 meet the gate. Every row now reads "Yes"
  or "Recorded". **Met.**
- [ ] `bench/net-vpn`, `bench/coexist` and `bench/noadmin` have run (ADR 0006,
  "What stays unverified").
  - `bench/noadmin`, 2026-11-03, v0.1.0-preview.2 from its MSI, the owner's engine on a
    test home through the broker, `hbtest` (standard, not in Hyper-V Administrators,
    medium integrity) through `runas`: 40 checks, 39 passed at the time. Every way into
    the owner's engine was refused with access denied, before and after `hbtest`'s own
    run: the Docker API pipe and the per-user broker endpoint (open and adding an
    instance), the engine's stop, daemon and settings events, and AF_HYPERV to the
    owner's VM on 2375, 2380, 1024 and 2385. `hbtest`'s own `hyperbutler start --backend
    broker` worked on its own pipe and VM, `hello-world` ran, doctor said `hcs` and
    `hyperv-admins` info and `broker` ok, stop and uninstall passed. The one FAIL was the
    bench's own matcher: `docker -H` to the owner's pipe was refused, but the docker CLI
    says "permission denied while trying to connect" instead of Windows' text; the check
    accepts both since. **noadmin: met.**

**Requirements**
- [x] REQ-UX-002: the zip is ≤ 150 MB (`package.ps1` enforces it). Record the size in the
  table above.
  2026-11-03, v0.1.0-rc.1: zip 120,645,009 bytes (115 MiB), MSI 125,600,284 bytes.
- [ ] REQ-UX-010: `bench/uninstall` passes with the released `hyperbutler.exe` and image,
  against a test installation (it sets its own HYPERBUTLER_HOME, data directory, pipe and
  DOCKER_CONFIG under `%TEMP%\hb-dev\uninstall`):
  `powershell -File bench\uninstall\run.ps1 -Hyperbutler ... -Docker ... -ImageDir ...`.
  Afterwards `uninstall --dry-run` lists nothing and the docker context is gone.
  2026-11-01, development build on Windows 11 Home 26200: all 28 checks passed.
- [ ] REQ-UX-001: on a clean Windows 11 Home account, the README Quick Start works as
  written: unzip, PATH (with `clients\`, since a clean account has no docker CLI),
  `hyperbutler start`, `docker run --rm hello-world`, `docker compose version`,
  `hyperbutler stop`.
  2026-11-02, snapshot zip of e42d435 (CRC guest image) on a new local standard account,
  Windows 11 Home 26200, no docker CLI and no `~\.docker`: install, first start (2.3 s,
  data disk and context created, bundled compose registered), hello-world, nginx on
  8080, compose nginx+redis on 8081, a bind mount from the profile, status, doctor (all
  OK), restart and stop all passed; the GUI opened in Korean from Explorer. Before the
  account joined Hyper-V Administrators, `start` failed at once, as expected; its
  message was not captured. Recheck with the release zip. Found on the way: the image
  files (`system.vhd`) sat next to `hyperbutler.exe`, and a double-click on
  `system.vhd` asked Windows to mount it. Fixed: they are in `image\` now.
  2026-11-09, v0.2.0 draft, both MSIs installed: on a second local standard account, in
  neither Administrators nor Hyper-V Administrators (so through the broker service), with
  its earlier `%LOCALAPPDATA%\hyperbutler` and `~\.docker` moved aside: first `start` 2.7 s,
  hello-world, a bind mount read and write, `-p 127.0.0.1:18080:80` (HTTP 200), `docker
  build` with BuildKit, Compose with a loopback port (HTTP 200), `stop` 1.6 s all passed.
  Not a new account, and from the MSI rather than the zip.
- [ ] REQ-UX-005: `bench/no-telemetry` passes against the release candidate (default
  5 minute idle, fresh `-home`), and `internal/notelemetry` is green in CI. 2026-11-01:
  PASS on two runs, nothing seen outside the bench's own pull.
- [x] REQ-UX-004: no feature needs an account (review of the release's changes; the
  2026-11-01 review is in [requirements.md](requirements.md)).
  2026-11-03, v0.1.0-rc.1: reviewed the changes since 2026-11-01 (broker service, MSI,
  MCP, start notes): nothing signs in anywhere; the only login-related code is doctor's
  check of docker's own credential helpers.
- [ ] REQ-PLAT-005 (from the second release on): upgrading from every release since the
  last minor keeps images, volumes and containers.
- [ ] REQ-API-001, REQ-API-002 ([ADR 0012](adr/0012-conformance-runs-on-a-local-schedule.md)):
  the nightly conformance run (`bench/conformance`) passed on the release commit, or on an
  earlier `main` commit after which only `docs/`, `bench/`, `.github/`, `*.md` and
  `*_test.go` files changed. A change to `go.mod`, `dist/clients.lock` or anything the
  binaries or the guest image are built from needs a new run (`Start-ScheduledTask
  hb-conformance`). The run
  is in `%USERPROFILE%\hb-conformance\results\last-pass.json`. Copy its `summary.md`
  table into the release notes. A `skipped` row in compat-tools names a runtime the
  machine lacks, and the release notes list it as not tested.
- [x] The README "Current status" table matches the measured numbers for this release.
  Nothing in the README claims a target that is not met.
  2026-11-03, v0.1.0-rc.1: README and status.md carry the rc.1 numbers (319 MiB idle, 1.44
  s start).

### 2. GPL and license obligations

The guest image contains GPL-2.0 code (Linux, BusyBox, e2fsprogs, iptables, libnftnl) and LGPL
code (libblkid, parts of e2fsprogs, libseccomp, libmnl). hyperbutler distributes it, so hyperbutler owes the source.

- [x] `hyperbutler-<tag>-guest-sources.tar` is attached to the same release as the zip. GPLv2
  §3 lets us meet the source duty by "equivalent access to copy the source code from the
  same place"; that is why the bundle is a release asset and not a link to Alpine's
  servers. Never delete it while the zip is offered.
  2026-11-03, v0.1.0-rc.1: attached to the draft, 232,192,000 bytes, SHA-256 matches
  SHA256SUMS.
- [x] The bundle holds, for every package in `MANIFEST.tsv`, the aports directory at the
  commit in the package's signed `.PKGINFO` (APKBUILD, patches, the kernel config) and
  every upstream archive it names. Spot-check: the kernel tarball for the `linux-virt`
  version, the BusyBox tarball, e2fsprogs, util-linux, iptables and libseccomp.
  2026-11-03, v0.1.0-rc.1: 396 entries; MANIFEST.tsv present; spot-checked the aports
  directory and upstream archive for linux-lts (APKBUILD, linux-6.18.tar.xz),
  busybox-1.37.0, e2fsprogs-1.47.4, util-linux-2.42.3, iptables-1.8.13 and
  libseccomp-2.6.1.
- [x] `SOURCE-OFFER.txt` names the bundle with the right SHA-256 and URL.
  2026-11-03, v0.1.0-rc.1: names `hyperbutler-v0.1.0-rc.1-guest-sources.tar`, sha256
  5deb0f70…, the release URL; matches SHA256SUMS.
- [x] `THIRD-PARTY/README.txt` lists every Go module and guest package, and each one has
  its license text. `package.ps1` fails on a Go module without one; `fetch-sources.sh`
  fails on a guest origin without one unless `dist/licenses/<origin>/` supplies it.
  2026-11-03, v0.1.0-rc.1: lists the 16 Go modules of hyperbutler.exe, the docker CLI and
  compose modules, WebView2Loader and 15 guest origins, each with its license files.
- [x] `NOTICE` is current: new Go modules, new guest packages.
  2026-11-03, v0.1.0-rc.1: every module `go version -m hyperbutler.exe` prints is in NOTICE.
- [x] No GPL code is linked into `hyperbutler.exe` (the SBOM lists its modules).
  2026-11-03, v0.1.0-rc.1: no GPL/LGPL/AGPL license text among the license files of the
  modules linked into hyperbutler.exe, the broker (golang.org/x/sys only) or the clients.
- [x] "Docker" is used only descriptively ("Docker Engine (Moby)"), with the trademark
  note in the README.
  2026-11-03, v0.1.0-rc.1: README uses "Docker" for the API, CLI and Docker Desktop only,
  with the trademark note.

The sandbox image (ADR 0009) contains GPL and LGPL code from Debian, and these apply as well:

- [ ] `sandbox-sources.tar` is attached to the same release as the image, with
  `SANDBOX-SOURCES.txt` and `sandbox-sources.tsv`, and stays there while the image is
  offered. A tar of 2 GiB or more arrives as `sandbox-sources.tar.000`, `.001`, ...: attach
  every part. These keep their artifact names, which `SANDBOX-SOURCES.txt` uses. The first
  bundle was 941,281,280 bytes (448 source packages).
- [ ] The bundle comes from the same run as the image. Spot-check that
  `sandbox-sources.tsv` has `glibc`, `bash`, `coreutils`, `gcc-14` and `linux` at the versions
  in `sandbox-packages.tsv`, and that the tar's SHA-256 matches `SANDBOX-SOURCES.txt`.
- [ ] `SHA256SUMS` lists these files, and `hyperbutler version --json` reports the image's pin
  (`sandboxImageManifestSha256`, the SHA-256 of `image.json` from the sandbox-image job in the
  same run) and the MSI (`sandboxMsi`, `sandboxMsiSha256`, `sandboxMsiBytes`, the asset's own, and
  `sandboxMsiProductCode`).
- [ ] The sandbox MSI carries `SANDBOX-SOURCES.txt`, which names this bundle.

### 3. Cut the release

1. Merge everything for the release into `main`, CI green (including the guest-image job).
2. Tag the release commit on `main` and push the tag (maintainer only):
   `git tag -s vX.Y.Z -m "hyperbutler vX.Y.Z"`, then `git push origin vX.Y.Z`.
3. Wait for `release.yml`. Approve the `release` environment when asked.
4. Check the draft:
   - [ ] Download all assets; `sha256sum -c SHA256SUMS`.
   - [ ] `gh attestation verify <each asset> --repo Higangssh/hyperbutler`.
   - [ ] `hyperbutler version` prints the tag.
   - [ ] The zip size and the sandbox MSI's are recorded above.
   - [ ] Run the Quick Start on a clean Windows 11 Home account.
   - [ ] Install the draft's MSI, then its sandbox MSI as [install.md](install.md#test-procedure-the-agent-sandbox-images-msi)
     says, and start a session through the broker service. A draft's assets are not public,
     so the download itself is first seen working when the release is published: run `hyperbutler
     sandbox install` right after, and if it fails, delete the release and tag a new version.
     Also right after, run the `Installed release` workflow on the tag (`gh workflow run
     installed.yml -f tag=vX.Y.Z`): it installs both MSIs on a clean Windows machine and uses
     docker, Compose, an agent sandbox task and MCP there. It is Windows Server with an account
     that UAC does not apply to, so it does not replace the two checks above, nor ADR 0016's from
     an administrator's terminal.
5. Write the release notes: what changed, the measured status, and the known gaps.
6. Publish the draft.
7. The winget manifest: copy the previous version's folder under `dist/winget/`, set the
   version, URL and SHA-256, and submit it. Since the MSI installs the broker service (ADR
   0004, Installer (M4)) it has no `InstallerSwitches` `Custom: ADDHYPERVADMIN=1`, which
   v0.1.0-preview.1's had: winget users need no group membership. The sandbox image needs no
   second package: `hyperbutler sandbox install` fetches it for the version it is, while a package
   of its own could put a version there that the installed `hyperbutler.exe` refuses. `winget
   uninstall` of hyperbutler fails (1603) while the sandbox product is installed, as any uninstall does.

If a gate fails after tagging, delete the draft, fix on `main`, and tag a new version.
Never move a published tag.

## Local dry run

`dist/package.ps1 -Snapshot` builds the same zip from a local image
(`guest/prototype/build.ps1`). It marks the zip as a snapshot that must not be
redistributed (no source bundle, no image provenance), and relaxes the clean-tree and
version checks. The size limit still applies. See [development.md](development.md#packaging).

## Adversarial review

The adversarial reviewer reviewed the workflows, the scripts, `package.ps1`, the
README, NOTICE and this file on 2026-10-30. It confirmed every action SHA, the syft
checksum and the Alpine digest against upstream, found no script injection, token exposure
or cache poisoning, and checked the README numbers against the research documents. Its
findings:

| # | Sev | Finding | Resolution |
|---|---|---|---|
| 1 | High | `publish` downloads `release-*`, which also matched the guest artifact `release-guest-image`, so the asset whitelist failed on the first run. | **Fixed:** the guest artifact is `guest-image-release`. |
| 2 | High | `fetch-sources.sh` took the file name of a `name::url` source from the URL, but abuild saves it under `name`, so e2fsprogs and libeconf had no license texts (and Moby's would be missed later). | **Fixed:** the local name is used. |
| 3 | High | The ca-certificates upstream archive has no license file, and `dist/licenses/` did not exist, so every release run would fail. | **Fixed:** `dist/licenses/ca-certificates/` holds the MPL-2.0 text (from mozilla.org) and a note on which part is MIT. |
| 4 | High | `Exec` might emit `$null` for no output, so a clean tree would count as dirty. | **Fixed defensively** (`Exec` drops nulls). A non-snapshot run on a clean tree had already passed locally, so it was not reproducible. |
| 5 | Med | The strict and with-sources paths ran only on a tag. | **Fixed:** `ci.yml` builds the source bundle on every push to main. Strict mode stayed release-only while the Docker static tarball was in the lock; since 2026-10-31 CI runs it on every PR too. |
| 6 | Med | Partial clone with anonymous URL remotes was fragile. | **Fixed:** named remotes, a plain shallow fetch of one commit. |
| 7 | Med | The README claimed one guest configuration for all rows. | **Fixed:** the spike rows say which harness and guest size. |
| 8 | Med | This file listed two of the six ADR 0006 gate rows. | **Fixed:** all six. |
| 9 | Low | Container build tools are not version-pinned. | **Accepted and documented** above ("Known limits"). They are signed and recorded in `BUILDINFO.txt`. |
| 10 | Low | NOTICE and the zip README describe a compliant image, but a snapshot zip carries the Docker static binaries. | **Fixed:** `package.ps1` refuses non-Alpine inputs outside `-Snapshot`, and NOTICE says snapshots are not releases. |
| 11 | Low | `$env:USERNAME` in the admin's shell adds the wrong account when the admin is another user. | **Fixed:** the README uses `<user>` from `whoami`. |
| 12 | Low | A versioned folder on PATH goes stale on upgrade. | **Fixed:** the Quick Start installs into a fixed folder and documents the upgrade. |
| 13 | Low | The glibc Go toolchain mounted into Alpine is unverified. | **Accepted and documented** ("Known limits"). The official toolchain is static; the first CI run confirms it. |
| 14 | Low | This section was a placeholder. | **Fixed:** this table. |

### Review of the image pin and the bundled clients (2026-11-01)

A self-review, then an independent adversarial review, of the embedded image hash
(`internal/engine/imagepin.go`, `image_windows.go`), the bundled clients
(`dist/clients.lock`, `package.ps1`, `cmd/hyperbutler/dockercli_windows.go`,
`internal/engine/dockerctx/plugins.go`) and these docs.

| # | Sev | Finding | Resolution |
|---|---|---|---|
| S1 | Med | HCS opens the kernel, initrd and system disk by path after the check. With a junction or directory symlink on that path, the link could be retargeted while the checked files stay open (the open handles block a rename of the real directories, not a change of the link). | **Fixed:** the engine hands HCS the final path of each held handle (`GetFinalPathNameByHandle`), so links are resolved before the check is done. Tests: `TestOpenImageResolvesJunction`, `TestOpenImageHoldsDirectory` (the image directory and its parent cannot be renamed while held). Booted on Hyper-V with it. |
| S2 | Low | `image.json` was read by path, not held, while the other files were. | **Fixed:** opened deny-write and kept open like the others; the pinned hash is over the same bytes that are parsed. Reparse points are refused as before. |
| S3 | Low | Case, 8.3 names, streams, hard links. | **Checked:** manifest names are `[A-Za-z0-9._-]`, so no `:` streams; every check is over content, so case and short names cannot swap a file; a hard link shares the deny-write state. |
| S4 | Low | A renamed `pinnedManifest` would make `-X` a silent no-op and ship an unpinned build. | **Fixed:** `package.ps1` runs `hyperbutler.exe version --json` and fails unless it reports the pin; `TestImagePinDefault` keeps the variable a plain string. |
| S5 | Info | Whoever can write the install folder can replace `hyperbutler.exe` itself. | **Accepted** (ADR 0005, A2b): the pin stops a replaced or half-copied image, not an attacker who owns the folder. |
| M5 | Med | After a side-by-side upgrade, `restart` passed the old folder (state.json's `imageDir`) to the new pinned build, which refused it and blamed the user. | **Fixed:** a pinned build uses its own image unless `--image-dir` is given, and says so; the refusal names both folders. Test: `TestRestartImageDir`; run with two unpacked copies. |
| M6 | Med | Is "too old" really below 19.03? (Moby 29 was thought to require API 1.44.) | **Checked against the source:** moby `docker-v29.9.2`, `daemon/config/config.go`: `defaultMinAPIVersion = "1.40"`; the running guest reports `MinAPIVersion 1.40`. The warning uses 19.03 (API 1.40). The guest's dockerd environment is unchanged. |
| M7 | Med | `docker.exe` next to `hyperbutler.exe` would shadow a docker CLI installed later, since that folder is on PATH. | **Fixed:** the clients are in `clients\`, which the README adds to PATH only when there is no docker CLI; `start` and `status` print the path in use and mark it `(bundled)`. |
| M8 | Med | Docker's prebuilt Windows CLI zip has no published checksum, signature or provenance and `docker.exe` is not Authenticode-signed, so a SHA-256 pin was trust on first use; compose's checksum file comes from the same release as the binary. | **Fixed:** both are built from source in `package.ps1`: the docker/cli and docker/compose modules through the Go module proxy, checked by go against sum.golang.org and by `package.ps1` against the lock's `h1:` hash and commit, dependencies against the source's own `go.sum`, upstream tags and version flags, `CGO_ENABLED=0 -trimpath`. No binary is downloaded, so no Sigstore check is needed. Upstream's Windows docker CLI is built with cgo (only for the `osusergo` tag); this one is not. |
| L6 | Low | Windows ARM64 was not mentioned. | **Fixed:** README, above and compat.md: x64 only; the x64 programs would run under emulation, the x86_64 guest image would not boot. |
| C1 | Low | `cliPluginsExtraDirs` comes first in the CLI's plugin search, so registering the bundled compose there could shadow Docker Desktop's or the user's. | **Fixed:** it is listed only while no other `docker-compose.exe` is in the search, and taken out when one appears; `delete` removes it. Test: `TestSyncPluginDir`. |
| C2 | Low | Docker Desktop side by side: `stop` leaves the `hyperbutler` context selected and `delete` resets to `default`, not to `desktop-linux`. | **Open** ([compat.md](compat.md#the-docker-cli-and-docker-desktop), "Not covered"); not tested with Docker Desktop installed. |
| C3 | Low | After a side-by-side upgrade the old folder's `cli-plugins` stays registered until it disappears (the CLI skips missing directories, and the next `start` registers the new one). | **Accepted;** the README upgrades in place. |

### Review of diagnose, uninstall, redaction, the telemetry scan and packaging (2026-11-01)

An adversarial review of `hyperbutler diagnose` and `uninstall`, `internal/redact`,
`internal/notelemetry`, `bench/no-telemetry`, the image pin's restart path and
`package.ps1`. After the fixes `bench/uninstall` passed all 29 checks on a test
installation (Windows 11 Home, real VMs; the runtime id recorded before the grant was
the one the VM got), and `bench/no-telemetry -idle 1m` passed (vmwp identified, no
request of hyperbutler's own; the bench's pull is the user's traffic).

| ID | Finding | Outcome |
|---|---|---|
| H-1 | `files.json` in the diagnose zip carried the SHA-256 of the unredacted daemon.json and docker config.json: an offline oracle for a guessed proxy or registry password. | **Fixed:** size, BOM and CRLF stay; the hash is of the redacted copy. Test: `TestDiagnose` (no zip entry contains the original's hash). |
| M-1 | Text redaction missed `password='x'`, `export DOCKER_PASSWORD='x'`, `password = x`, `PASSWORD : x`, `token:x`, `docker login -p x`, `--password -x` and a JSON member split across lines. | **Fixed.** `-p` and `-u` are redacted only on lines with the word `login` (elsewhere `-p 8080:80` is a port), documented in the package. FuzzString has templates for each and base64 secrets. Tests: `TestString`, `FuzzString`, `TestLongLines`; `BenchmarkLog` 16.8 MB/s before, 16.3 after. |
| M-2 | The uninstall ACL sweep removed every VM account entry without a live compute system, including that of a VM another installation sharing system.vhd has granted access but not yet created (grant comes before Create), and another Windows user's VMs. | **Fixed:** the engine learns the runtime id before the first grant (a probe grant on a scratch file), records it in state.json `pastRuntimeIds` (last 16); uninstall removes only those and the last engine's, and keeps the rest with a note. Tests: `TestUninstallStaleVMAccess`, `TestGranterRecordsBeforeGrant`, `TestRecordRuntimeID`, `TestAccountSID`; `bench/uninstall`. Entries an engine from before this change left stay. |
| M-3 | An invalid settings.json made uninstall (and its dry run and `--json`) impossible. | **Fixed:** treated like a missing one; the data disk is found through state.json and the state directory; settings.json is listed. Test: `TestUninstallInvalidSettings`. |
| M-4 | Uninstall released both locks before settings.json and the directories went. | **Fixed:** only the lock files and the directory holding them go after unlock. Test: `TestUninstallRemovesSettingsUnderLock`. |
| L-1 | A dry run while the engine runs left out the access entries. | **Fixed:** listed, as checked again after the engine stops. Test: `TestUninstallDryRunWhileUp`. |
| L-2 | Uninstall removed an empty data directory the user had made (`--data D:\docker-data`). | **Fixed:** start records a data directory it creates (`createdDataDir` in settings.json, where the data directory is recorded); only that one goes. Older installs keep theirs, and the output says so. Tests: `TestUninstallCreatedDataDir`, `TestUninstallFindsDataFromState`. |
| L-3 | A read-only data.vhdx waited the full 3 minutes. | **Fixed:** fails at once and says how to clear the attribute, which it never clears. Test: `TestUninstallReadOnlyDisk`. |
| L-4 | A log tail could start mid-line. | **Fixed:** the partial first line is dropped. Test: `TestReadTail`. |
| L-5 | docker-config.json and daemon.json over 64 KiB were left out of the zip. | **Fixed:** both are read up to 1 MiB; a larger file is listed in `missing` and summary.txt with its size. Test: `TestDiagnoseLargeConfig`. |
| L-6 | The notelemetry scan missed dot imports, network tools in exec arguments (`cmd /c curl`), UDP listeners and `net.Resolve*Addr`, ws2_32.dll and dnsapi.dll, and cgo; one allowlist line covered every use in a file. | **Fixed:** each rule has a synthetic-source test; allowlist lines carry an exact use count. Tests: `TestScanGoEvasions`, `TestAllowlistCounts`, `TestNoUnreviewedNetworkUse`. |
| L-7 | `bench/no-telemetry` passed when the VM's vmwp was not found. | **Fixed:** a FAIL unless `-allow-no-vmwp`. Test: `TestNoVMWP`. |
| L-8 | settings.md's uninstall kinds lacked `docker-plugins`. | **Fixed:** the kinds are pinned, and checked against settings.md. Test: `TestUninstallKinds`. |
| L-9 | A pinned restart dropped an explicit `--image-dir` that matched the pin. | **Fixed:** an image directory that passes the pin is kept; the fallback says why. Tests: `TestRestartImageDir`, `TestCheckImageDirPin`. |
| L-10 | `TestUninstallStaleVMAccess` skipped whenever a compute system could not be opened. | **Fixed:** the live VM list and HCS revocation are test seams; the test needs no HCS. |
| L-11 | The diagnose zip's private ACL is lost on FAT32 and exFAT. | **Fixed:** diagnose checks `FILE_PERSISTENT_ACLS` on the new file and says the zip is not private; the doc comment is conditional. Test: `TestPersistentACLs` (the NTFS side; the FAT side is not tested here). |
| L-12 | `package.ps1` took GOPROXY, GOSUMDB, GONOSUMDB, GOPRIVATE, GOINSECURE and GOFLAGS from the caller for the client builds and go-winres; a `-Snapshot -Version vX` zip had a release's name. | **Fixed:** those steps run with `GOENV=off`, proxy.golang.org and sum.golang.org, the bypass variables cleared; a snapshot zip's name ends in `-snapshot`. Checked by a `-Snapshot -NoClients -Version v9.9.9` run under `GOSUMDB=off` (no test harness for the script). |
| L-13 | start recorded only the first context it replaced. | **Fixed:** every replacement of another context is recorded, and the dry run says which one is restored. Test: `TestSelectContextRecordsLatest`. |
