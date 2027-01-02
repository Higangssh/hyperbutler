# bench/conformance: the nightly conformance run

[ADR 0012](../../docs/adr/0012-conformance-runs-on-a-local-schedule.md). Every night a
scheduled task on the reference machine tests the tip of `main` against real client tools.
The same command can run by hand:

| Suite | Requirement | What it checks |
|---|---|---|
| [bench/compat](../compat) | REQ-API-001 | the docker CLI: run, exec, logs, pull, build (BuildKit), volumes, cp, networks, ports, bind mounts |
| [bench/compose](../compose) | REQ-API-001 | `docker compose` up, build, healthcheck order, service DNS, a bind mount, a named volume, down |
| [bench/compat-tools](../compat-tools) | REQ-API-002, REQ-API-003 | Testcontainers (Go, Python, Node, Java, .NET), the Docker SDKs for Go and Python, the Dev Containers CLI |

CI does not run these suites on a commit. The `Installed release` workflow
(`.github/workflows/installed.yml`) runs the first two against a published release, on a
GitHub-hosted `windows-2025` runner, which can start a Hyper-V VM (seen 2027-01-02).

## Setting it up

The account must be in Hyper-V Administrators. `git`, `go` and `gh` (signed in) must be on
PATH. A release of hyperbutler must be installed, because the docker CLI, compose and buildx
come from its `clients\` folder.

```powershell
powershell -File bench\conformance\register-task.ps1            # daily at 03:30
Start-ScheduledTask -TaskName hb-conformance                     # one run now
powershell -File bench\conformance\register-task.ps1 -Unregister
```

The task runs as you, only while you are signed in. It stores no password and never
elevates. If the machine was off or asleep at 03:30, it runs at the next chance, and it is
stopped after four hours.

## What a run does

1. **Skips** (exit 2, `results\last-skip.json`) in three cases:
   - an `hb-soak-*` task or a `soak` process is running;
   - another run holds `run.lock`;
   - CI for the commit has not finished, so there is no guest image to match it yet.

   A soak that starts after a run has begun is not noticed, so start soaks in the
   morning.
2. **Checks out** the tip of `origin/main` in `%USERPROFILE%\hb-conformance\src`. The tree
   is reset, detached and cleaned. The run then starts that commit's copy of `run.ps1`, so a
   change to the scripts takes effect the same night. Only commits on `main` ever run.

   If this step fails (no network, a broken checkout), the run writes `results\latest.json`
   with `fail` and `results\bootstrap.log`.
3. **Gets the guest image.**
   - It takes the `guest-image` artifact of the commit's CI run and checks it against the
     artifact's `SHA256SUMS`.
   - It keeps that image until a commit changes `guest/`, `internal/`, `go.mod`, `go.sum`,
     `scripts/guest-image/` or `guest-image.yml`.
   - When no artifact can be used (they are kept 14 days), it falls back to `-ImageDir`,
     by default the installed release's image. The summary says which image ran and why.
4. **Builds** `hyperbutler.exe` from the checkout. First it stops an engine that a killed
   earlier run left behind.
5. **Starts an isolated engine** on `\\.\pipe\hb_conformance`, with its own
   `HYPERBUTLER_HOME` and `DOCKER_CONFIG`.
   - There is no `DOCKER_HOST`: `start` creates and selects the `hyperbutler` context in that
     `DOCKER_CONFIG`, and the CLI goes through it, as a user's does.
   - The run checks that the engine is the binary it just built.
   - It runs `bench/compat` (30 min limit) and `bench/compose` (20 min), then stops the
     engine.
   - The home is kept between runs. Its image cache spares Docker Hub's anonymous pull
     limit, and the suites remove what they create.
6. **Runs `bench/compat-tools`** (90 min limit) on its own engine,
   `\\.\pipe\hb_conformance_tools`.
   - The run leaves out the opt-in step, which would take `\\.\pipe\docker_engine` away
     from the machine.
   - A runtime the machine lacks gives `skipped`, not `fail`.
7. **Notifies on failure.** A failed run shows a Windows notification to the signed-in user.

None of this reads or writes `%LOCALAPPDATA%\hyperbutler`, `~\.docker` or Docker Desktop.

The clients under test (docker, compose, buildx) are the installed release's. The summary
lists them next to the commit's `dist/clients.lock`, so a newer lock on `main` is visible.

## Results

Each run writes to `%USERPROFILE%\hb-conformance\results\<time>\`:

- `summary.md` and `summary.json`: the commit, the guest image's source, the versions, and
  each suite with its result;
- `run.log`;
- the suites' own reports (`compat\compat.json`, `compat-tools\results.md`).

`results\latest.json` is always the last run. `results\last-pass.json` is the last run that
passed, which the release gate in [docs/release.md](../../docs/release.md) reads. Only the
newest 30 runs are kept (`-Keep`). Task Scheduler's last run result is the exit code:
0 pass, 1 fail, 2 skipped.
