# 0012. Conformance suites run on a local schedule, not in GitHub Actions

- Status: accepted
- Date: 2026-12-11
- Requirements: REQ-API-001, REQ-API-002

## Context

REQ-API-001 (P0) says the stock `docker` and `docker compose` CLIs pass `bench/compat`, and
REQ-API-002 says Testcontainers, the Docker SDKs and the Dev Containers CLI pass their
samples (`bench/compat-tools`). Until now:

- `bench/compat` did not exist. The CLI paths were checked by hand (docs/compat.md).
- `bench/compose` and `bench/compat-tools` existed, but someone had to remember to run them.
  The last run was on 2026-11-07, on one machine.

So a change could break `docker compose` or Testcontainers, and nobody would notice until a
user reported it. The market notes of 2026-11-24 rank "Docker API, Compose and
Testcontainers conformance, checked continuously" as the first item for v0.4. It is what we
can claim and WSL containers cannot.

The suites need a running hyperbutler: a Hyper-V VM through HCS. GitHub's hosted Windows
runners cannot start one (ci.yml: "Tests tagged `integration` need a hypervisor"). The 24 h
soak has the same limit, and it already runs on the maintainer's machine through Task
Scheduler (docs/release.md).

The repository is public, and anyone can open a pull request.

## Options

1. **A self-hosted GitHub Actions runner on the maintainer's machine.** Results would show in
   the Actions tab next to the rest of CI.
   - On a public repository, a workflow that a fork's pull request can trigger runs that
     fork's code on the runner. GitHub's own guidance is not to use self-hosted runners with
     public repositories.
   - Restricting the workflow to `schedule` and `workflow_dispatch` on `main` closes that
     path. It is still one misconfigured `on:` away from running a stranger's code on a
     machine that has the maintainer's credentials and is in Hyper-V Administrators.
   - Installing the runner needs an administrator, a service account and a registration
     token. It also keeps a long-lived process connected to GitHub.
2. **A scheduled task on the maintainer's machine** (chosen). Every night,
   `bench/conformance/run.ps1`:
   1. checks out `origin/main` in a folder of its own;
   2. builds hyperbutler;
   3. takes the guest image from that commit's CI run;
   4. starts an isolated engine;
   5. runs `bench/compat`, `bench/compose` and `bench/compat-tools`;
   6. writes the results to disk.

   Only code that is already on `main` runs. Nothing from GitHub can start a run. A failure
   is in the results folder and in Task Scheduler's last result.
3. **Run the suites against a Linux dockerd on a hosted Linux runner.** This would test the
   docker CLI and dockerd, which upstream already tests. It would not test what hyperbutler
   adds: the named-pipe proxy and its request filter, port publishing on Windows, bind mounts
   of Windows folders, the bundled clients and the context. It tests the wrong thing.
4. **Run them by hand before each release only.** This costs nothing, but a break shows up
   weeks after the change that caused it, mixed in with everything else in the release.

## Decision

Option 2. The suites run every night as a scheduled task on the reference machine, against
the commit at the tip of `main`. `docs/release.md` makes the latest passing run a release
gate.

Mechanics (details in bench/conformance/README.md):

- The run never touches the user's own hyperbutler or docker configuration. It has its own
  pipe, `HYPERBUTLER_HOME`, `DOCKER_CONFIG` and tool homes under `-Root`, like
  `bench/compat-tools`. The CLI reaches the engine through the `hyperbutler` context that
  `start` creates in that `DOCKER_CONFIG`, which is the path a user's CLI takes.
- It does not run while a soak is running, whether started as an `hb-soak-*` task or by
  hand. A soak needs the machine quiet.
- The guest image comes from the `guest-image` artifact of that commit's CI run, which `gh`
  downloads, so the guest matches the code. If that CI run has not finished, the night is
  skipped. If no artifact can be used (they are kept 14 days), the run falls back to
  `-ImageDir`, and the summary says so.
- The docker CLI, compose and buildx are the ones bundled with the installed release. The
  summary records their versions next to the commit's `dist/clients.lock`.
- Each suite has a time limit. An engine left over by a killed run is stopped before the
  next start, and a start that finds an engine running fails instead of passing.
- A failed run shows a Windows notification to the signed-in user.

## Adversarial review

The ADR and the scripts were reviewed adversarially on 2026-12-11. The findings and their
answers:

- **A killed run leaves its engine running.** The next start would report success against
  it, a false pass on the wrong binary. Fixed: leftovers are stopped first, and the
  started engine's `state.json` must name the binary just built.
- **The guest-image cache looked only at `guest/` and the image recipe.** The guest also
  links `internal/` packages and the module's dependencies. Fixed: the cache is
  invalidated by any change to `internal/`, `go.mod` or `go.sum` too.
- **The release gate's "no change since" list missed `go.mod` and `dist/clients.lock`.**
  Fixed: the gate now lists what may change (docs, benches, workflows, tests) instead of
  what may not.
- **REQ-API-001 says "through the auto-registered context", but the run used
  `DOCKER_HOST`.** Fixed: the engine starts with its context, and the suites use it.
- **The clients under test are the installed release's, not the commit's.** Accepted and
  recorded in each summary. A bump of `dist/clients.lock` is tested by the release's own
  smoke test, and by the nightly once the release with the new clients is installed.
- **No time limits; one hang costs the night.** Fixed: 30, 20 and 90 minutes per suite.
- **The soak check missed hand-started soaks and task folders.** Fixed. Still open: a soak
  that starts after a conformance run began is not stopped. Start soaks in the morning.
- **Failures before the results folder exists left `latest.json` saying "pass".** Fixed: the
  bootstrap writes a failing `latest.json` and `bootstrap.log`.
- **Several checks in `bench/compat` could pass on a broken engine** (`stats` on a stopped
  container, an isolation check with no positive control, `logs --follow` on an exited
  container, leftovers checked for containers only). Fixed.
- **Docker Hub's anonymous pull limit, made worse by a fresh disk every night.** Fixed: the
  engine keeps its home, and so its images, between runs.
- **A failure notifies nobody.** Partly fixed: a Windows notification. Not done: posting
  a commit status to GitHub, which would make the results public. That writes to GitHub
  every night with the maintainer's credentials, so it is left to the maintainer to
  decide.
- **The trust statement was incomplete.** Every commit that lands on `main` runs nightly
  as the maintainer, in Hyper-V Administrators, with `gh` and `git` signed in. That
  includes Dependabot's dependency bumps once they are merged. CI already runs those
  commits, but on GitHub's machines. Accepted: review before merge is the control, as it
  is for every release.
- **What runs is not exactly what ships**: a local build, the installed clients and the CI
  image. Accepted. The release candidate's own install test (release.md, section 3) covers
  the packaged form. The nightly exists to catch regressions between releases.
- **`-StartWhenAvailable` runs a missed night at the next sign-in, during work.** Accepted
  and documented. A run takes about ten minutes and 4 GiB.
- **REQ-API-003 was listed, but the run leaves out the `docker_engine` opt-in.** That step
  would take the machine's default pipe. Fixed: REQ-API-003 is no longer listed.

## Consequences

- Breaks in Compose, Testcontainers, the SDKs or the core CLI show up within a day, tied to
  a commit range.
- The machine must be on and signed in. A missed night runs at the next sign-in, and
  `last-pass.json` carries a date that the release gate checks.
- Nobody outside sees the results unless we publish them. docs/compat.md takes the dated
  table of the last run, as it does today.
- Revisit if GitHub offers hosted runners with nested Hyper-V for Windows, or if
  hyperbutler gets a second maintainer machine that a shared, isolated runner would serve
  better.

## Update, 2027-01-02: hosted runners can start the VM

The Context says that GitHub's hosted Windows runners cannot start a Hyper-V VM. On 2027-01-02
`windows-2025` runners did: `.github/workflows/installed.yml` installs a published release there and
runs compat, Compose, a sandbox task and the MCP server against it, by hand or from a branch named
`ci/installed*`. It runs no pull request's code. The nightly run stays as decided: it tests `main`
before a release, runs compat-tools too, and on Windows 11, which is what we support. Whether it
should move to a hosted runner is open.
