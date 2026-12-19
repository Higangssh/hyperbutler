# bench/policy: the managed policy, end to end

REQ-POL-002, -003 and -004, [ADR 0013](../../docs/adr/0013-enterprise-policy.md). The VM
tests in `internal/engine` hand the VM a policy document directly. This bench goes the
whole way: a policy in `HKLM`, the broker that hashes it, the engine that sends it, and the
VM that enforces it.

It runs everything twice on a test installation of its own:

1. **Without a policy**, every attempt must work. So a refusal later is the policy's.
2. **With the policy** (`RegistryAllowList` of five registries, and `BlockImageLoad`), every
   attempt must be refused with the policy's name.

| Attempt | Who could refuse it |
|---|---|
| `docker pull`, `docker create`, `docker load`, `docker import` | hyperbutler.exe or the VM |
| `FROM` and `ADD <url>` in a build | only the VM |
| `docker pull`, `load` and `import` from a container with the Docker socket | only the VM |
| A registry mirror and an insecure registry in the user's `daemon.json` | hyperbutler.exe or the VM |
| A CA certificate in `ca.extraFile` | only the VM |

Pulls from the five allowed registries must work both times, with the download hosts they
redirect to, and so must a build whose `RUN` step uses the network. At the end the policy is
removed while the VM runs: the VM must keep it.

## Running it

It needs Hyper-V Administrators, the internet, and an installed release for the docker CLI.
Stop hyperbutler first. The PC must have no hyperbutler policy; the bench stops if it has.

Build the tree into one folder (the guest image needs a Docker engine; see
`guest/prototype/build.ps1`):

```powershell
go build -o C:\hb-test\hyperbutler.exe ./cmd/hyperbutler
go build -o C:\hb-test\hyperbutler-broker.exe ./cmd/hyperbutler-broker
powershell -File guest\prototype\build.ps1 -Out C:\hb-test\image
powershell -File bench\policy\run.ps1 -Bin C:\hb-test
```

Windows asks for administrator rights at the start. The elevated part only writes
`HKLM\SOFTWARE\Policies\hyperbutler` for the second half and removes it: when the half is
over, when the bench dies, or after 30 minutes. Only a power cut in between leaves it
behind; `reg delete HKLM\SOFTWARE\Policies\hyperbutler` as an administrator removes it.
While it is there it also applies to an installed hyperbutler. `-BaselineOnly` runs the
first half and needs no rights.

## What it does not cover

- The broker runs in the foreground as the user, not as the installed service. The code that
  reads and hashes the policy is the same.
- Getting root in the VM, which undoes the policy (docs/policy.md).
- Spoofed DNS and a man in the middle: `TestHCSRegistryGate` has those.
- The nightly conformance run does not include it, because of the prompt.

## Last run

2026-12-19, Windows 11 Home 26300, the tree at 5d49f63: 52 checks, all passed.
