# 0013. Enterprise policy: read by the broker, enforced in the guest

- Status: accepted
- Date: 2026-12-12
- Requirements: REQ-POL-001, REQ-POL-002, REQ-POL-003, REQ-POL-004, REQ-POL-005

## Context

A company that lets developers run containers wants a few things fixed on every machine: which
registries images come from, which mirror and proxy dockerd uses, that the corporate CA is
trusted, and which optional features are on. IT sets these centrally, with Group Policy or
Intune, and expects a standard user not to be able to undo them. Without that, hyperbutler is a
tool for individuals, and a company that wants these controls buys Docker Desktop Business.
Docker sells this as Settings Management, Registry Access Management (RAM) and Image Access
Management, all in its paid Business tier.

How the others do it (checked 2026-12-12):

- **Docker Desktop** reads `C:\ProgramData\DockerDesktop\admin-settings.json`. Each setting has
  a `value` and a `locked` flag. The file applies only while the user is signed in to a
  Business organization, so enforced sign-in comes first.
  - RAM is "DNS-level filtering" by registry host. It covers pull, push, build and `ADD <url>`.
  - Bypasses it documents itself: signing out (unless sign-in is enforced), local proxies,
    and DNS changes.
  - `docker load` needs a separate `blockDockerLoad` setting.
  - There are no ADMX templates. Enforced sign-in alone uses a registry value,
    `HKLM\SOFTWARE\Policies\Docker\Docker Desktop\allowedOrgs`.
- **Rancher Desktop** reads `HKLM\Software\Policies\Rancher Desktop\{Defaults,Locked}`.
  - Almost every preference can be locked. A profile it cannot parse stops the app from
    starting.
  - Its allowed-images list is enforced by a proxy inside the VM that dockerd's pulls go
    through.
- **Podman Desktop** reads `%ProgramData%\Podman Desktop\default-settings.json` and
  `locked.json`. It has no registry or ADMX support.
- **Windows practice** (Microsoft):
  - Policy goes under `HKLM\Software\Policies\<vendor>\<product>`, which standard users
    cannot write.
  - Policy beats the user's preference without overwriting it.
  - "Not Configured" writes nothing.
  - Enforcement belongs as low in the code as possible, not in the UI.
  - Intune imports custom ADMX (en-US ADML only, no combo boxes). Writing under
    `Software\Policies\<vendor>` is allowed.

What hyperbutler has today, and why that is not enough:

- Settings, `daemon.json` and the CA copy live in the user's profile, and the user owns them.
- The Docker API proxy runs in the user's engine process (ADR 0004, rule 8). So does the
  code that sends dockerd its configuration.
- The broker gives the owner the VM's secret, so the user can also reach the guest's Docker
  relay with their own client.
- A policy check in `hyperbutler.exe`, the GUI or the host proxy is therefore advisory. A
  user who edits a file, or runs their own build of the client, skips it.
- The SYSTEM broker is the only part the user cannot change. It boots only the pinned image
  in Program Files (ADR 0004), and it renders the kernel command line itself.
- Nothing reads `Software\Policies` today. The MSI's `HKLM\SOFTWARE\hyperbutler\UpdateCheck`
  is a default that the user's settings override.

Constraints:

- Every feature is free (requirements.md: non-goals exclude account sign-in, features gated
  by plan, and forced or silent updates).
- No admin rights after setup (REQ-PLAT-003).
- A user's Docker API access is root in the guest. Any guest-side control can be undone by a
  `--privileged` container. Docker answers this with Enhanced Container Isolation, which is
  also a Business feature.

## Options

### 1. Advisory settings: the client reads policy and locks settings

`hyperbutler.exe` reads `HKLM\SOFTWARE\Policies\hyperbutler`. It refuses `config set` on
locked keys and greys them out in the GUI. It then sends the policy's dockerd settings to the
guest, as it sends the user's today.

- Pros: small. It touches only `internal/config`, the GUI's editable map, and the code that
  sends daemon.json. It stops honest mistakes, which is most of what IT asks for.
- Cons: a user who edits `settings.json` or `daemon.json`, sets `HYPERBUTLER_HOME`, or runs
  their own client skips all of it. Calling that "enforced" would mislead IT.

### 2. The broker reads policy; the guest enforces what touches dockerd

The broker is the trusted reader, and the guest image is the trusted enforcer.

- **Reading.** The broker (SYSTEM) reads `HKLM\SOFTWARE\Policies\hyperbutler` when it boots a
  VM. It renders the policy to canonical JSON.
- **Integrity.** The broker puts the SHA-256 of that JSON on the kernel command line, which
  it alone builds (ADR 0004, rule 1).
- **Delivery.** The JSON itself reaches the guest the way configuration does today: the
  user's engine fetches it from the broker and passes it on. The channel need not be
  trusted, because the guest agent accepts only JSON whose hash matches the command line.
  If the hash is present and no matching JSON arrives, dockerd does not start.
- **Enforcement in the guest agent**, which comes from the pinned image:
  - Policy keys for dockerd (mirrors, proxy, CA, registry allow-list) override what the
    user's engine sends.
  - The allow-list is enforced by a registry gate. It is a CONNECT proxy in the guest that
    dockerd, and the BuildKit inside dockerd, must use. An nftables rule lets dockerd's
    cgroup reach the network only through the gate. This covers pull, implicit pulls by
    `run`/`create`, build `FROM`, and push. The idea is Rancher's.
  - The guest refuses `POST /images/load` and `/images/create?fromSrc=` (import) when the
    policy blocks them.
- **Features.** The broker refuses to boot a sandbox VM when the policy turns the sandbox
  off. The client refuses MCP, Docker Desktop import and the update check. That part stays
  advisory, and is documented as such: those tools are only API clients, and the API stays
  open to the user.
- **Locks.** `config set` and the GUI show policy-held keys as locked, as in option 1.
- Pros: the registry path dockerd uses is controlled by code the user cannot change.
- Limits: it controls which registries dockerd talks to, not where image content comes from.
  The review found the gaps listed under "What it does not stop" below.
- Cons: new broker code, which is mandatory-review territory. The guest gets new parts (the
  gate and the rules). A policy change needs a VM restart, as it does in Docker Desktop.

### 3. Option 2, plus container restrictions (an ECI-lite)

On top of option 2, the guest relay refuses containers that could undo the guest's controls:
`--privileged`, host PID or network namespaces, added capabilities such as `SYS_ADMIN`, device
mappings, bind mounts of the guest's own `/`, `/proc` or `/sys`, and the Docker socket.
BuildKit's `security.insecure` entitlement is refused too.

- Pros: closes the privileged-container gap, short of a kernel escape. It does not close the
  build and commit gaps, which need no privilege.
- Cons:
  - It breaks real workloads: Docker-in-Docker, Testcontainers' Ryuk (which mounts the
    socket), kind, and some Dev Containers features.
  - It is a long tail of API fields that only grows. Docker built Sysbox for this rather
    than filtering the API.
  - It needs its own design and its own compatibility testing.

### 4. Policy files in ProgramData (Docker and Podman style)

The same as option 1 or 2, but the source is a JSON file under `%ProgramData%\hyperbutler`
instead of the registry.

- Pros: easy to read and diff.
- Cons: Group Policy and Intune deliver registry values natively, through ADMX. A file needs
  a script or a Win32 app wrapper. The ACL on ProgramData has to be set correctly, or a
  standard user can write the file. Microsoft's guidance is the registry.

## Decision

**Option 2, scoped honestly as registry access control (the scope of Docker's RAM), and
shipped in two phases.** Phase 1 is option 1 and is labelled advisory. It needs only a CLI
release. Phase 2 adds the broker and guest pieces and makes the registry policies enforced.
Option 3 gets its own ADR later. The policy source is the registry, not option 4's file.

### Policy source

- `HKLM\SOFTWARE\Policies\hyperbutler` holds mandatory policy, which the user cannot change.
  `HKLM\SOFTWARE\Policies\hyperbutler\Recommended` holds defaults that the user's own setting
  overrides. This is the layout Edge and Chrome use, which IT knows.
- Only HKLM is read. HKCU policy keys are ACL'd read-only for the user too. Two things rule
  them out: the hive can be edited offline, and the SYSTEM broker would have to choose a
  user's hive. Nothing here needs per-user policy.
- **Precedence** for each key, highest first:
  1. the mandatory policy;
  2. the user's setting;
  3. the recommended policy;
  4. the built-in default.

  The MSI's `HKLM\SOFTWARE\hyperbutler\UpdateCheck` ranks below the recommended policy. A
  mandatory list replaces the user's list; it is not merged with it.
- **A key held by mandatory policy is an owned key** in the sense of REQ-UX-007:
  - `config set` refuses it, naming the policy, and so does a `daemon.json` that sets it.
  - The GUI shows it locked.
  - Nothing is overridden silently.
- **A value that does not parse is an error, not a fallback.** Rancher Desktop refuses to
  start in this case. hyperbutler does not start dockerd, and `hyperbutler doctor` names the
  key. A "most restrictive value" fallback is not defined for lists and strings, and some
  fallbacks are less restrictive: a bad proxy would mean direct egress. IT's typo should be
  loud.
- **Templates.** `dist/admx/hyperbutler.admx` and `en-US/hyperbutler.adml` ship with every
  release, with `class="Machine"`.
  - Ordered lists such as mirrors use `list` elements with `valuePrefix`, which keeps their
    order.
  - There are no combo boxes, so Intune can import the templates as custom ADMX.
  - The ADML text of an advisory policy says "advisory" in its first line.

### Phase 1: managed settings (advisory; CLI release)

`hyperbutler.exe` reads the policy. It applies the precedence and owned-key rules above in
`internal/config`, the GUI and `daemon.json` validation, and sends the result to the guest
as it sends settings today. `hyperbutler doctor` shows the policy in force.

The docs say plainly that phase 1 stops mistakes, not a user who edits files or runs their
own client.

Policies in phase 1:
- `RegistryAllowList`, `RegistryMirrors`, `InsecureRegistries`;
- `ProxyHttp`, `ProxyHttps`, `ProxyNoProxy`;
- `ImportWindowsCA`;
- `BlockImageLoad`;
- `DisableSandbox`;
- `DisableUpdateCheck`.

`DisableMCP` and `DisableDesktopImport` are left out. Both tools are API clients, and an
ADMX switch for them would read as a control the policy cannot give. What IT wants from
them is covered by the API-level policies: the image half of a Docker Desktop import uses
`docker load`, so `BlockImageLoad` stops it (and `hyperbutler import` refuses up front
rather than fail mid-copy); its volumes go through the API like any client's.

### Phase 2: enforced registry access (broker, guest image)

- **Trust chain.** The broker hashes the policy; it never delivers it.
  - Both the policy key and `LocalMachine\Root` are world-readable. The broker and the
    user's engine each read them and canonicalize them with the same frozen, versioned
    canonicalizer. Certificates count as sorted raw DER, so the broker never parses x509.
  - The broker puts the 32-byte SHA-256 on the kernel command line, which only it builds
    (ADR 0004, rule 1). The hash input starts with a format version. The broker also returns
    the hash in its status reply.
  - The engine sends the canonical bytes over the guest control channel. The guest agent,
    from the pinned image, accepts only bytes that match the command-line hash.
  - Only a 32-byte value crosses the broker protocol. That keeps rule 7's small verbs, and
    the broker reads nothing but the registry and LocalMachine stores, never as an
    impersonated user.
- **Defined behaviour.**
  - A hash on the command line means dockerd starts only with matching policy, whatever
    feature bits the engine claims.
  - No hash means the guest ignores any policy bytes. This covers dev-mode VMs and machines
    whose policy was removed.
  - An engine that does not know the policy format, or knows another version, gets an
    explicit error code. `doctor` explains it ("update hyperbutler; the broker enforces
    policy format N").
  - A running VM keeps the policy it booted with. `doctor` flags "VM running with an older
    policy" and gives the restart command, and the IT docs say so.
- **What is locked with an allow-list,** because the review showed each one is a way around
  it:
  - **CA trust.** The guest's bundle becomes the stock roots plus the `LocalMachine\Root`
    roots. The user's `CurrentUser\Root` and `ca.extraFile` are ignored, and `doctor` says
    so. Otherwise a user CA plus a man-in-the-middle in the user's own netstack serves any
    image under an allowed name. A self-signed LAN registry then needs its CA pushed to
    `LocalMachine\Root` by GPO.
  - **Insecure registries** come only from the `InsecureRegistries` policy.
  - **Mirrors** come only from the `RegistryMirrors` policy.
  - **NO_PROXY.** hyperbutler's own additions to NO_PROXY for registry hosts are turned off,
    so the gate sees every registry connection.
  - **DNS.** dockerd itself resolves nothing. When any mirror or insecure registry is set,
    dockerd looks up the name of every registry, and one whose addresses are all loopback
    or inside an `insecure-registries` CIDR gets no certificate check. The DNS server is
    the user's own network stack, so its answers could turn the check off for any allowed
    name (reproduced on a VM: a pull from a self-signed server under an allowed name). The
    guest's `resolv.conf` names an address the firewall refuses, dockerd gets the real
    server as its `dns` default for containers, and the gate resolves names itself. As a
    result a CIDR in `InsecureRegistries` covers only registries named by address.
- **The registry gate.** It is a proxy in the guest's `hyperbutlerd`, on 127.0.0.1:1021, and
  it is the only egress for dockerd's cgroup (`hyperbutler-dockerd`, which also holds its
  containerd, BuildKit and docker-proxy). iptables rules matching the cgroup (`xt_cgroup`)
  enforce it. They replace the planned nftables `socket cgroupv2`: the image has iptables
  for dockerd anyway, and no `nft`.
  - The rules refuse new TCP connections of that cgroup over `eth0` and `lo`, except to the
    gate and to loopback ports the allow-list names. Connections to containers stay open,
    because docker-proxy serves published ports, and DNS over `eth0` stays open, because
    dockerd forwards the queries of containers on user networks.
  - It fails closed. The init starts dockerd only inside the cgroup, and the VM powers off
    if the gate cannot start or stops serving.
  - Remote log drivers that use TCP (`fluentd`, `syslog+tcp`) connect from dockerd, not
    through its proxy, so under an allow-list they reach nothing outside the VM. UDP is
    not limited: registries do not use it.
  - It handles CONNECT and absolute-URI GET (plain-HTTP insecure registries). It chains to
    the policy's corporate proxy, including that proxy's authentication.
  - **Hosts.** Registries redirect blob downloads to CDNs, so a list of hostnames alone would
    break every pull. The gate ships an alias table for the well-known registries, kept up
    to date by `bench/policy`. For example, `docker.io` means registry-1, auth, index and
    Docker's blob CDN hosts, and `ghcr.io` includes `pkg-containers.githubusercontent.com`.
    Entries may use wildcards (`*.example.com`). Other registries need their CDN hosts
    listed, and the IT docs say so. `registry.k8s.io` is one of them on purpose: it
    redirects to `*.pkg.dev`, where anyone can publish.
  - A refused connection names the policy in dockerd's error.
  - `ADD <url>` to a host that is not listed fails, which is intended.
- **Load and import.** With `BlockImageLoad`, `hyperbutlerd` is dockerd's authorization
  plugin (`authorization-plugins`). dockerd asks it about each API request and refuses
  `POST /images/load`, and `POST /images/create` without a `fromImage`.
  - This replaces the planned check in the guest agent's API relay. The relay copies bytes.
    A check there would be an HTTP/1, h2c and upgrade parser in a deny role, and it would
    not see a container that has the Docker socket mounted. dockerd asks its plugin after
    its own parsing and routing, whoever sent the request.
  - It fails closed. The policy puts the plugin first in `daemon.json`, before any of the
    user's. dockerd does not start without it. While `hyperbutlerd` restarts, API requests
    wait, and fail after about 30 seconds. The VM powers off if the plugin stops serving. A
    request it cannot read is refused.
  - dockerd looks a plugin up among the installed ones (`docker plugin`) first, so the name
    has upper-case letters, which theirs cannot have.
  - **A known gap.** dockerd reads a form in the body of `/images/create` before the query,
    but does not show it to plugins. The check refuses the form's media type. dockerd shows
    the last of several `Content-Type` headers and reads the first, so a client written for
    it can still import from a URL. `FROM scratch` with `ADD rootfs.tar /` gives the same
    with no tricks (see "What it does not stop").
  - **What it costs.** Every API request now depends on `hyperbutlerd`, and dockerd sets no
    time limit on its answer, so the plugin's handler takes no locks and does no I/O.
    dockerd refuses JSON bodies over 4 MiB while any authorization plugin is set. The plugin
    uses dockerd's older, non-managed kind; if moby drops it, dockerd will not start, and the
    check needs another home at that version bump.
  - `docker buildx build --load` with a container builder uses the same endpoint and stops
    working, which the docs say.
- **Sandbox.** With `DisableSandbox` set, the broker refuses sandbox VMs.

#### Phase 2 wire interface

This part is shared by the broker, the engine and the guest, so it lands first, on its own,
before the gate, the relay check and the guest-side locks. It was reviewed adversarially
before implementation; see "Review of the wire interface" below.

- **Guest policy document, format 1** (`internal/policy`, built on every platform).
  - The bytes are `hyperbutler-guest-policy-v1\n` followed by one JSON object, written by
    a fixed encoder: fixed field order, no whitespace, no HTML escaping. Every value is
    printable ASCII (the reader refuses anything else), so the escaping is only `\"` and
    `\\`. A golden test pins the exact bytes. A change to the format is a new version line.
  - The normalizers are part of format 1: lower-casing, the Docker Hub aliases, CIDR
    masking, NO_PROXY normalization and de-duplication all shape the bytes. The broker
    and the engine build the document with the same package, and a golden test pins
    its bytes, so a normalizer change shows up as a golden-test failure. Changing a
    normalizer means format 2.
  - Fields:
    - `allow`, `mirrors` and `insecure`: the mandatory lists, normalized as in phase 1, in
      the order IT wrote them.
    - `proxy`: the mandatory `http`, `https` and `noProxy` values.
    - `blockImageLoad`: present only when it is true.
    - `roots`: CA certificates, as base64 DER, sorted bytewise with duplicates removed.
      They are present only when the allow-list is set and mandatory policy does not
      disable `ImportWindowsCA`, since only an allow-list locks the CA bundle.
  - An absent field is not set. `[]` and `""` are set to nothing. For mirrors, insecure
    registries and the proxy that is the lock ("no mirrors", "no proxy"), so the encoder
    never folds it into absence.
  - **Which roots.** The roots come only from stores IT controls:
    - the registry `Root` store of the local machine;
    - its `.GroupPolicy` and `.Enterprise` stores;
    - minus every certificate in the local machine's and Group Policy's `Disallowed`
      stores, matched by SHA-256 of the DER.

    `AuthRoot` is left out. It is Windows' on-demand cache of public roots, filled when any
    process validates a chain, so a standard user can change it at will, and the stock
    bundle already covers it. Entries that are not X.509, or are larger than 16 KiB, are
    left out. The broker parses no certificate. The guest does not either; its
    bundle loader skips blocks that do not parse.
  - Only mandatory values count. A policy with none of these fields has no document and
    no hash. That includes `DisableSandbox`, `DisableUpdateCheck`, `BlockImageLoad=0`
    and the recommended keys.
  - The hash is SHA-256 over the whole document, version line included.
  - Limit: 1 MiB per document, counted on the encoded bytes. That is about 700 roots of
    typical size, far above an IT-managed root set.
  - The guest's decoder is strict and canonical. It refuses unknown fields, `null`, and
    any input that does not re-encode to the same bytes. It is fuzzed.
- **Who builds it.** The engine and the broker each build the document, with the same
  code, from the same world-readable sources. The engine sends its hash in the start
  request, and the broker compares it with its own before it boots anything. This keeps
  the broker protocol to 32 bytes (rule 7) and adds no file the broker writes. Because a
  mismatch is caught before boot, no VM is left waiting for a document that cannot come.
  On a mismatch the start fails (`policy-changed`) and is not retried: a retry with a
  policy read again would leave the engine's own checks on the old snapshot while the
  guest enforces the new one. Starting again reads the current policy (REQ-POL-005).
  The error says that the policy changed or that hyperbutler and the broker are from
  releases that build the document differently.
- **Kernel command line.**
  - `hyperbutler.policy=<64 lowercase hex>`, at most once.
  - `vmtemplate` refuses a developer command line that sets it.
  - Sandbox VMs never get it. A sandbox has no dockerd today. ADR 0009's phase 4 gives a
    session its own docker, and that design must give such a session the hash or keep
    `DisableSandbox` as IT's only lever. Until then the IT docs name `DisableSandbox` as
    the control for sessions.
- **Broker protocol** (still version 1; new optional tags and codes).
  - A new verb, `OpCapabilities`, answers with a `Capabilities` bitmask. `CapPolicy1`
    means the broker builds and enforces format 1. A client sets `FeaturePolicy` in a
    start request, and the policy hash tag, only when the broker advertises
    `CapPolicy1`.
  - The version reply does not change. Its bytes are pinned by a test: every older
    client must read it, and an older client refuses a reply with a tag it does not
    know. (The first draft put `Capabilities` in the version reply, which stopped every
    phase 1 client from starting against an upgraded broker.)
  - The client asks for capabilities on the shared endpoint's connection, after
    `OpOpenEndpoint`, which it closes anyway. An older broker refuses the unknown verb
    and ends that connection, and the client reads that as no capabilities. This
    costs no extra connection.
    The old broker logs a warning ("malformed request") for each such start; that
    cannot change in a broker already installed, and it stops with the upgrade.
  - The new error codes go only to a start that set `FeaturePolicy` (a sandbox start
    may set it, never with a hash). A client from before phase 2 refuses an error code
    it does not know and reports a lost broker, so a start without the bit gets every
    policy refusal as protocol 1's `CodeAccessDenied`, with the same message
    ("this machine has a managed policy; update hyperbutler").
  - Start and status replies for a VM with a hash carry the new `PolicyHash` tag. An
    older `hyperbutler status` or `doctor` run against a VM a newer engine started
    reads that as a lost broker. This needs two releases' binaries on one machine.
  - With a broker that does not advertise it, an older broker with phase 1 only, the
    engine keeps phase 1's advisory behaviour. `doctor` then says the broker cannot
    enforce the policy and that an admin must upgrade it (REQ-POL-005). Every start
    still works.
  - A start with `FeaturePolicy` carries `PolicyHash`, the engine's hash, or no hash
    when the engine found no document.
  - The broker reads the policy key, and the certificate stores when needed, as SYSTEM
    at every Docker VM start. It never impersonates the caller to read them.
  - Start and status replies carry `PolicyHash` when the VM booted with one.
  - New error codes:
    - `CodePolicyInvalid`: a mandatory value does not parse. The message names the key.
      The engine refuses the same policy, so this fails closed on both sides.
    - `CodePolicyTooLarge`: the document is over its limit. This one is not IT's typo,
      and the message says so.
    - `CodePolicyChanged`: the request's hash is not the broker's. Nothing was booted.
    - `CodePolicyUnsupported`: there is a document, but the start did not set
      `FeaturePolicy`. Only an old or modified client does that. An old client cannot
      decode the new code and fails with a decode error rather than boot a guest that
      waits forever.
    - `CodePolicyDenied`: a sandbox slot under `DisableSandbox`.
- **Guest control channel** (still version 1; a new feature bit).
  - `FeaturePolicy` in the hello reply means the image enforces format 1. The engine
    sends policy frames only when the hello says so, hash or not: an older image refuses
    the unknown type and drops the connection.
  - The engine sends the document as `TPolicyChunk` frames, then `TPolicyCommit` (size and
    SHA-256), before daemon.json and the dockerd environment. The guest answers with
    `RPolicy`. Its codes:
    - `PolicyOK`.
    - `PolicyBadTransfer`: the chunks do not match the commit's size or hash.
    - `PolicyMismatch`: the hash is not the command-line hash.
    - `PolicyNotEnforced`: there is no hash on the command line; the bytes are dropped.
    - `PolicyMalformed`: the hash matches but the decoder refuses the bytes. That would
      be a broker bug.
  - A matching document is installed once, at `/run/hyperbutler/policy` (tmpfs, root
    only). Committing the same document again is OK, which covers a reconnect. A
    different one is `PolicyMismatch`.
- **Starting dockerd with a hash on the command line.** Today the init starts dockerd 30
  seconds after boot even when no daemon.json came. That would let an engine get an
  unenforced dockerd just by never sending the document. With a hash:
  - the init has no timeout fallback, and starts dockerd only on `daemon.ready`;
  - hyperbutlerd writes `daemon.ready` only when the policy document is installed and
    the daemon.json transfer has settled, in whichever order they arrive;
  - this holds whether or not the start asked for `FeatureDaemonConfig`.

  Integration test (`TestHCSPolicyGate` in `internal/broker`, tagged `integration`; it
  needs a guest image built from the same tree):
  - With a hash, and daemon.json sent but no document, dockerd is not running after 60
    seconds.
  - A document with another hash is refused.
  - With the document sent after daemon.json, dockerd starts.

  The engine sends the document before daemon.json. In the other order, which only a
  client other than the engine uses, dockerd's first start with that daemon.json is
  not watched: a file that passes `--validate` but stops dockerd powers the VM off
  instead of being rolled back. Only that client's own VM is affected.
- **Engine.**
  - The engine keeps the document bytes it committed. It re-sends exactly those on a
    reconnect, after sleep for example, as it already does for the environment. Its
    phase 1 checks (`PolicyAdmit`, the daemon.json merge) use the same snapshot until the
    VM restarts, so the host and the guest never enforce two lists.
  - A hash with a guest that lacks `FeaturePolicy` means the image and the broker do not
    match. The engine stops with a clear error instead of starting dockerd unenforced.

### What it does not stop (in the docs, next to each policy)

- **Image content that comes in without a registry pull.**
  - A build can still download a root filesystem: `RUN wget` followed by
    `FROM scratch` / `COPY --from`. These run in containers, outside dockerd's cgroup.
  - `ADD archive.tar /` extracts a tarball from the build context.
  - `docker commit` turns a container into an image.

  This is registry access control, as Docker's RAM is, not image provenance. Provenance
  would need signature policy, which is the trend scan's candidate 7.
- **Builders and tools that run their own pulls in privileged containers:** `buildx` with
  the docker-container driver, kind, and Docker-in-Docker.
- **Any container with root in the guest.** `--privileged` is one way. Others are
  `--network=host` with `NET_ADMIN`, `--pid=host`, a bind mount of a guest path such as
  `/run`, and a `runtimes` entry in `daemon.json`, which runs a command as root. Each can undo the
  gate. Option 3 is the answer, in its own ADR.
- **An unpinned image.** The guest's refusal to start dockerd without the document is
  code in the image, so the broker's image pin is part of the enforcement. A broker run
  with `-allow-unpinned-image` (development only) can boot an older image, whose init
  starts dockerd after its 30-second fallback whatever the command line says. Release
  brokers are pinned.
- **Members of Hyper-V Administrators.** They can boot any image with any command line.
  `doctor` warns when a mandatory policy is set and the user is a member. The MSI adds
  members only with `ADDHYPERVADMIN=1`.
- **Content on a shared host.** The gate decides by host name. Where a registry's blobs
  live on a CDN name it shares, the whole name is allowed.
- **The proxy path.** The proxy policies fix dockerd's configuration, not the network
  path. The gate's CONNECT to the corporate proxy runs through the user's own network
  stack, which can answer it and go direct. The allow-list and the CA lock still hold,
  because TLS ends at the real registry with locked roots. IT's proxy logging and
  filtering do not. Likewise, an `InsecureRegistries` entry gives up the content
  guarantee for that host.
- **Proxy credentials.** Credentials in `ProxyHttp` are readable by the user, as the policy
  key is world-readable.

### Left out

- **`RequireBroker`.** Without Hyper-V Administrators the in-process backend fails anyway,
  and with it nothing holds. The doctor warning covers it.
- **A version pin.** Forced or silent updates are a non-goal, and the broker and image are
  admin-installed. IT deploys the MSI version it wants. Without the broker, and outside
  Hyper-V Administrators, a standard user cannot start a VM at all.
- **Per-user or per-group policy, and a cloud console.** Group Policy and Intune already
  target groups.

## Adversarial review

The proposal was reviewed adversarially on 2026-12-12. The first draft called the
allow-list "enforced" with a single gap. The review showed that was not honest, and the
decision above is the result. Its findings and the answers:

- **A user CA plus a man-in-the-middle in the user's own netstack serves any image under an
  allowed name.** The whole guest network, DNS included, runs in the user's process.
  Fixed: an allow-list locks the CA bundle to stock plus LocalMachine roots.
- **`insecure-registries` spoofs any allowed host.** NO_PROXY injection also routes around
  the gate. Fixed: insecure registries come from policy only, and there is no NO_PROXY
  injection.
- **"Configured mirrors are allowed implicitly" let a user mirror serve any `docker.io`
  name.** Fixed: mirrors come from policy only.
- **Image content enters through build, commit and `ADD` with no privilege.** A
  docker-container builder is a default workflow, not an edge case. Accepted: the feature
  is named and documented as registry access control. The table above lists what it does
  not stop, and option 3 and signature policy are later ADRs.
- **CDN redirects break a hostname allow-list for every registry.** Fixed: an alias table
  for well-known registries, wildcards, and a bench that pulls multi-layer images from Hub
  and GHCR.
- **Two proxies want one `HTTPS_PROXY`.** Fixed: the gate is dockerd's only proxy, and it
  chains to the corporate proxy. It also handles plain-HTTP registries. `ADD <url>` to
  unlisted hosts fails by design.
- **Trust-chain gaps:**
  - version skew between the CLI, the broker and the image;
  - a payload too large for the 512-byte broker frame;
  - an engine that never sends the policy;
  - feature bits chosen by the caller;
  - "no hash" left undefined;
  - stale policy in a long-running VM.

  Fixed: only a hash crosses the broker, the canonical format is versioned, and each of
  these cases now has a defined behaviour (see "Defined behaviour" above).
- **The load filter is a new parser in a deny role.** Fixed: it fails closed, and it gets a
  fuzz target and a differential test against dockerd's router.
- **"Unparsable means most restrictive" is undefined, or looser, for lists and strings.**
  Fixed: an unparsable value stops dockerd and `doctor` names the key.
- **Precedence and ADMX mechanics.** Fixed:
  - a mandatory list replaces the user's list;
  - ordered lists use `valuePrefix`;
  - `class="Machine"`;
  - the HKCU reason is corrected;
  - the Intune import check is manual, because it needs a tenant.
- **Silent override contradicted REQ-UX-007.** Fixed: policy keys are owned keys, refused
  with a message.
- **The broker would parse x509 and return large payloads.** Fixed: it hashes raw DER and
  returns 32 bytes.
- **`RequireBroker` means nothing; advisory ADMX switches read as enforced.** Fixed:
  `RequireBroker` is dropped, and so are `DisableMCP` and `DisableDesktopImport`. The one
  remaining advisory switch says so in its ADML text.
- **Why not ship option 1 first?** Accepted: it is phase 1.
- **Proxy credentials are readable by the user; Windows Home has no gpedit.** Accepted and
  documented. `bench/policy` writes the registry directly.

The strongest argument left standing: the user owns the network path the gate depends on.
Phase 2 holds only because the CA, the mirrors and the insecure registries are locked along
with the allow-list. Those locks break LAN-registry setups that work without a policy. That
is the trade a company makes when it turns the allow-list on, and the docs say so.

### Review of the wire interface

The wire interface was reviewed adversarially on 2026-12-12, before any of it was built.
Its findings and the answers:

- **The init's 30-second fallback started dockerd without the document.** Fixed: with a
  hash, there is no fallback, and `daemon.ready` waits for the document.
- **A new client would break every start on an installed phase 1 broker,** which rejects
  an unknown feature bit. Fixed: the `Capabilities` bitmask, with phase 1 behaviour
  against an older broker.
- **`LocalMachine\Root` includes the `AuthRoot` cache,** which any process fills. The hash
  changed on its own, and a user could change it at will. Fixed: only the stores IT
  controls, minus `Disallowed`.
- **Two canonicalizers would drift, and a mismatch would boot a VM no document could
  satisfy.** Fixed: the start request carries the engine's hash and the broker refuses
  before boot. The normalizers are frozen under format 1 by the golden test.
- **Set-but-empty would collapse into "not set" and drop a lock.** Fixed: `[]` and `""`
  are explicit.
- **Phase 2 would trust roots that phase 1 drops** (`Disallowed`). Fixed as above.
- **Oversized and non-X.509 store entries were undefined.** Fixed: left out before
  hashing.
- **A reconnect would rebuild the document and fail on a VM that is fine.** Fixed: the
  engine re-sends the committed bytes and keeps one snapshot.
- **A sandbox with its own dockerd would escape the allow-list.** Recorded as a
  constraint on ADR 0009's phase 4.
- **"Proxy enforced" overclaimed.** Fixed in "What it does not stop".
- **Policy frames sent to an older image would loop the connection.** Fixed: they are sent
  only when the image advertises `FeaturePolicy`.
- **The size limits were inconsistent, and the "invalid" message blamed IT for a size
  problem.** Fixed: one limit on encoded bytes, and its own error code.

## Consequences

- **Phase 1** gives companies managed settings with standard Windows tooling in a CLI-only
  release. It is advisory and labelled as such.
- **Phase 2** gives registry access control, the scope of Docker's RAM, plus blocked load,
  for free. It holds against a standard user outside Hyper-V Administrators who has no
  privileged container.
- The broker grows a registry and certificate-store hash. The guest grows the gate,
  nftables rules, a policy check and a deny filter. All of it is mandatory
  adversarial-review territory. The canonicalizer and the relay filter get fuzz targets.
- `bench/policy` covers the bypass attempts named in the review and the CDN alias table. It
  runs by hand, because writing the policy needs an administrator's consent; the nightly
  conformance run never elevates.
- A policy change applies at the next VM start.
- Revisit when option 3 is designed, since it may move API filtering into one place, or if
  users ask for live policy reload.
