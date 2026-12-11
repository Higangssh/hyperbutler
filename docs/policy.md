# Managed policy for IT departments

hyperbutler reads a machine policy that IT sets with Group Policy or Intune
(ADR 0013, REQ-POL-001..005). It covers the same ground as Docker Desktop's
Registry Access Management: which registries images come from, the proxy and
certificates dockerd uses, and a few switches.

> **This release is advisory (ADR 0013 phase 1).** hyperbutler applies the policy
> itself, in the program the user runs. It keeps honest users on the approved path
> and makes the settings consistent across a fleet. It does **not** stop a user who
> means to get around it: see [What is enforced](#what-is-enforced). Enforcement
> inside the VM, which the user cannot change, is phase 2.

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
| `RegistryAllowList` | list | no | Only these registries may be pulled from, pushed to or used for plugins (not yet build `FROM`, see below). Entries are `host`, `host:port` or `*.domain`. Docker Hub is `docker.io` (`index.docker.io` and `registry-1.docker.io` mean the same). |
| `RegistryMirrors` | list | no | dockerd's `registry-mirrors`, as `https://` URLs. |
| `InsecureRegistries` | list | no | dockerd's `insecure-registries`, as `host:port` or a CIDR. |
| `ProxyHttp`, `ProxyHttps` | string | yes | dockerd's proxies (`proxy.http`, `proxy.https`). Empty means no proxy. |
| `ProxyNoProxy` | string | yes | Proxy exceptions (`proxy.noProxy`), comma separated. |
| `ImportWindowsCA` | DWORD 0/1 | yes | Trust the Windows root certificate store in dockerd (`ca.import`). |
| `BlockImageLoad` | DWORD 0/1 | no | Refuse `docker load` and `docker import`. This also turns off copying images from Docker Desktop (`hyperbutler import`) and `docker buildx build --load`, which use `docker load`. |
| `DisableSandbox` | DWORD 0/1 | no | Refuse the `hyperbutler sandbox` commands. |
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

### daemon.json

While `RegistryMirrors` or `InsecureRegistries` is set, a user's own `daemon.json`
that sets the same key is set aside **whole** (its other settings too) until the user
removes the key; `hyperbutler config daemon validate` names it. If dockerd refuses
the policy's own values, it runs without them and `hyperbutler doctor` warns.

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

Phase 1 applies the policy in hyperbutler.exe, which runs as the user. This table
says what each kind of user can do about it.

| Who | Effect of the policy |
|---|---|
| A user who uses `docker` and hyperbutler normally | The policy holds: pulls from other registries, `docker load`, held settings and the sandbox are refused with a message naming the policy. |
| Any user running `docker build` | Base images a build pulls (`FROM`) are fetched inside dockerd and are **not** checked in phase 1. Neither is content a build step, `ADD` or `docker commit` brings in. |
| A user who edits hyperbutler's files (settings, the engine's state) or runs an older hyperbutler | Can get around it. The files are the user's own. |
| A user who sends Docker API requests to the guest another way, or runs another engine | Can get around it. The registry check is in hyperbutler's API proxy on the user's side. |
| A member of Hyper-V Administrators | Can run any VM without hyperbutler. `hyperbutler doctor` warns about this when a mandatory policy is set. Remove users from the group (the installer's broker service does not need it). |
| An administrator of the PC | Can change the policy itself. Out of scope. |

Phase 2 (ADR 0013) moves the registry check and the locked daemon settings into
the guest, where the broker service, not the user, decides what the VM runs with.
Until then, use the policy for consistency and as a guard rail, and keep network
controls (an egress proxy that allows only your registries) if you need a hard
boundary.

## Check a PC

```powershell
hyperbutler doctor
hyperbutler config list
```

`doctor` shows the policies in force, values it cannot use, and the warnings above.
`config list` marks held settings with the source `policy` and recommended ones
with `policy-recommended`.
