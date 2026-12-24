# Managed policy for IT departments

hyperbutler reads a machine policy that IT sets with Group Policy or Intune
(ADR 0013, REQ-POL-001..005). It covers the same ground as Docker Desktop's
Registry Access Management: which registries images come from, the proxy and
certificates dockerd uses, and a few switches.

> **What holds (ADR 0013).** The registry allow-list, the mirrors, insecure registries
> and CA certificates dockerd uses with it, and `BlockImageLoad` are enforced inside the
> VM, whatever the user changes in hyperbutler's files and settings on Windows. Docker
> itself can give a container root in the VM, and a user who sets out to do that can
> undo them. `DisableSandbox` is enforced by the broker service, which starts the VMs.
> The other policies are applied by the program the user runs: they keep honest users on
> the approved path, and do **not** stop a user who means to get around them. See
> [What is enforced](#what-is-enforced).

## Install the template

The Group Policy template is in the repository under `dist/admx/`:

1. Copy `hyperbutler.admx` to `%SystemRoot%\PolicyDefinitions` (or your domain's
   central store, `\\<domain>\SYSVOL\<domain>\Policies\PolicyDefinitions`).
2. Copy `en-US\hyperbutler.adml` to the `en-US` folder there.
3. In the Group Policy editor the policies are under *Computer Configuration >
   Administrative Templates > hyperbutler*.

With Intune, import the ADMX as a custom template (*Devices > Configuration >
Import ADMX*), or set the registry values below with a script or OMA-URI.

## Policies

Values live under `HKLM\SOFTWARE\Policies\hyperbutler`. A policy there is
**mandatory**: the user cannot change the setting, and `hyperbutler config`, the
window and `daemon.json` refuse it, naming the policy. The same value under
`...\hyperbutler\Recommended` is **recommended**: it is the default while the user
sets nothing of their own. Only HKLM is read; per-user policy is ignored.

| Policy | Type | Recommended? | What it does |
|---|---|---|---|
| `RegistryAllowList` | list | no | Only these registries may be pulled from, pushed to, used for plugins or built `FROM`. See [The registry allow-list](#the-registry-allow-list). Entries are `host`, `host:port` or `*.domain`. Docker Hub is `docker.io` (`index.docker.io` and `registry-1.docker.io` mean the same). |
| `RegistryMirrors` | list | no | dockerd's `registry-mirrors`, as `https://` URLs. |
| `InsecureRegistries` | list | no | dockerd's `insecure-registries`, as `host:port` or a CIDR. |
| `ProxyHttp`, `ProxyHttps` | string | yes | dockerd's proxies (`proxy.http`, `proxy.https`). Empty means no proxy. The update check and, after v0.4.0, `hyperbutler sandbox install` go through `ProxyHttps` too. |
| `ProxyNoProxy` | string | yes | Proxy exceptions (`proxy.noProxy`), comma separated. |
| `ImportWindowsCA` | DWORD 0/1 | yes | Trust the Windows root certificate store in dockerd (`ca.import`). |
| `BlockImageLoad` | DWORD 0/1 | no | Refuse `docker load` and `docker import`. This also turns off copying images from Docker Desktop (`hyperbutler import`) and `docker buildx build --load` with a container builder, which use `docker load`. API clients that send a pull as an HTML form are refused, and so are API requests with more than 4 MiB of JSON. |
| `DisableSandbox` | DWORD 0/1 | no | Refuse the `hyperbutler sandbox` commands. The broker service also refuses to start a sandbox session. One that already runs goes on until it stops, and a background task in it until its time limit, or without end if it has none (`--time-limit 0`). Signing out ends both. No new task starts in it. The sandbox tools of `hyperbutler mcp` are refused too. It also refuses `sandbox credential add`; `credential ls` and `credential rm` still work, so that a user can clean up. |
| `DisableUpdateCheck` | DWORD 0/1 | yes | Do not check GitHub for new releases (`updateCheck`). |

A list is written the way the ADMX writes it: a DWORD of the policy's name, `1`
when enabled and `0` when disabled, and a subkey of the same name whose string
values are named `1`, `2`, `3`... in order. Up to 64 entries of up to 512
characters each.

```
HKLM\SOFTWARE\Policies\hyperbutler
    RegistryAllowList   REG_DWORD  1
    BlockImageLoad      REG_DWORD  1
HKLM\SOFTWARE\Policies\hyperbutler\RegistryAllowList
    1   REG_SZ  registry.corp.example
    2   REG_SZ  *.mirror.corp.example
```

### The registry allow-list

With `RegistryAllowList` set, dockerd reaches only the listed hosts. That covers
`docker pull`, `run`, `push`, plugins, and `FROM` and `ADD <url>` in a build. Containers,
and the `RUN` steps of a build, are not limited.

- **Download hosts.** Registries send image layers from other host names. hyperbutler
  knows them for `docker.io`, `ghcr.io`, `quay.io`, `mcr.microsoft.com` and other
  well-known registries. For any other registry, list its download hosts too.
  `registry.k8s.io` needs `*.pkg.dev` and `cdn.registry.k8s.io`; anyone can publish on
  `pkg.dev`, so hyperbutler does not add it for you. The error of a refused pull names the
  host that is missing.
- **Insecure registries** must be in the allow-list as well. Mirrors need not be.
- **Mirrors and insecure registries** are only the ones `RegistryMirrors` and
  `InsecureRegistries` set. A CIDR in `InsecureRegistries` covers registries named by IP
  address, not by host name.
- **Certificates.** dockerd trusts the standard public roots and the roots of the
  computer's store (Local Machine). It ignores the user's own store and `ca.extraFile`.
  Push the CA of an internal registry or of a TLS-inspecting proxy to the computer's
  *Trusted Root Certification Authorities* with Group Policy. With `ImportWindowsCA` set
  to 0 only the standard roots count.
- **Remote log drivers** that use TCP, such as `fluentd`, connect from dockerd, so they
  do not work with a server outside the VM.

### daemon.json

While `RegistryMirrors`, `InsecureRegistries` or `RegistryAllowList` is set, a user's own `daemon.json`
that sets `registry-mirrors` or `insecure-registries` otherwise is set aside **whole** (its other settings too) until the user
removes the key; `hyperbutler config daemon validate` names it. If dockerd refuses
the policy's own values, it runs without them and `hyperbutler doctor` warns; with an
allow-list, the engine does not start instead.

### Values that do not parse

A mandatory value hyperbutler cannot use (a malformed host, a wrong registry
type, an enabled allow-list with no entries) stops the engine: `hyperbutler start`
refuses with the policy's name and the problem. Running without a value IT set
would be silently weaker than the policy. A recommended value that does not parse
is ignored, with a warning in the engine's log. `hyperbutler doctor` lists both.

### Changes

The engine reads the policy when it starts. After a change, users run
`hyperbutler restart`; `hyperbutler doctor` says when the running engine started
with another policy.

## What is enforced

The registry allow-list with its locks, and `BlockImageLoad`, are enforced in the VM.
`DisableSandbox` is enforced in the broker service, which reads the policy itself each
time it is asked to start a sandbox session. The broker does not see a new background task
in a session that already runs: hyperbutler.exe refuses that one. Every other policy is applied in
hyperbutler.exe, which runs as the user. `hyperbutler doctor` warns when the VM does not
enforce, for example with an older broker service, which does not enforce
`DisableSandbox` either.

There is no policy for the API keys that a user stores for sandbox sessions
([`--credential`](sandbox.md#an-api-key-that-stays-on-your-computer)): without them, the keys would go
into the sessions. Their requests go through `ProxyHttps` and `ProxyNoProxy`.

| Who | Effect of the policy |
|---|---|
| A user who uses `docker` and hyperbutler normally | The policy holds: pulls from other registries, `docker load`, held settings and the sandbox are refused with a message naming the policy. |
| Any user running `docker build` | `FROM` and `ADD <url>` reach only allowed registries and hosts. What a `RUN` step downloads, a tarball in the build context and `docker commit` can still make an image, also under `BlockImageLoad`: these policies control registries, load and import, not where image content comes from. |
| A user who edits hyperbutler's files (settings, the engine's state), or pulls through another Docker client | `DisableSandbox` holds. The allow-list and `BlockImageLoad` hold, except for `runtimes` in `daemon.json` (next row). One gap is known: a client written for it can hide a `docker import` from a URL from `BlockImageLoad`; with the allow-list, only from an allowed host. The proxy values without an allow-list and `DisableUpdateCheck` can be got around. |
| A user who gets root in the VM on purpose | Can get around the policies the VM enforces. Docker allows this in several ways: `--privileged`, added capabilities with `--network=host`, `--pid=host`, a bind mount of the VM's own folders (such as `-v /run:/x`), or a custom runtime in `daemon.json`. |
| A member of Hyper-V Administrators | Can run any VM without hyperbutler. `hyperbutler doctor` warns about this when a mandatory policy is set. Remove users from the group (the installer's broker service does not need it). |
| An administrator of the PC | Can change the policy itself. Out of scope. |

The proxy values set what dockerd uses, not the path of its traffic, which runs through
a program of the user's. Keep network controls (an egress proxy that allows only your
registries) if you need a hard boundary.

## Check a PC

```powershell
hyperbutler doctor
hyperbutler config list
```

`doctor` shows the policies in force, values it cannot use, and the warnings above.
`config list` marks held settings with the source `policy` and recommended ones
with `policy-recommended`.
