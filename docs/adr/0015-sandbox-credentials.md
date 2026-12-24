# 0015. Credentials that never enter the sandbox

- Status: accepted on 2026-12-24 for `anthropic`; `openai` and `gemini` wait for their runs of the gate
- Date: 2026-12-22
- Requirements: REQ-SBX-017 (ADR 0014), REQ-SBX-018 to REQ-SBX-025 (below), REQ-SBX-012,
  REQ-SBX-015, REQ-UX-005

## Context

A cloud agent in a sandbox session (ADR 0009) needs an API key of its model provider. Today the
user passes it with `--env`, so it is in the VM. The agent can read it, print it and send it
anywhere the session can reach. The `dev` list also holds the providers' API hosts, and an allowed
provider host takes an attacker's key as well as the user's. An injected agent can then upload the
project to the attacker's account.

ADR 0014 made this its phase 4, ahead of the MCP tools. It chose the direction: a plain HTTP
endpoint inside the session's own network stack, which drops whatever key the guest sends, adds
the real one and calls one fixed host over TLS. It left the details and a test with real agents to
this ADR.

**Who gains from it: people who pay with an API key.** A subscription sign-in (ChatGPT, Claude)
uses other hosts and tokens that have to be renewed, and we have not checked whether the
providers' terms allow it. The same models at Amazon Bedrock, Google Cloud or Azure are on hosts
of the customer's own region or resource, mostly with signatures or tokens that expire. One fixed
host and header cannot serve these. Their users stay with what they do today, and docs/sandbox.md
says so next to `--credential`.

What must stay true:

- The guest is hostile. Everything it sends to the endpoint is hostile input.
- The key is in no byte the guest receives, and in no record, log or error (REQ-SBX-017).
- The broker and the guest image do not change.
- What the endpoint does for a session ends with the session's network (REQ-SBX-012).
- hyperbutler makes no request of its own (REQ-UX-005). It carries the agent's requests to the
  provider that the user chose, and nothing else.

What the code does today (read on 2026-12-22, not run):

- **A listener inside the stack exists already**: the session's DNS over TCP. The gateway is
  `192.168.127.1` in every session, and every other port on it is refused. Each session has a
  stack of its own, so no session reaches another one's gateway.
- **Such a listener is found before the egress policy.** Its connections skip the allow-list, the
  connection limit and the flow log. An endpoint has to bring its own limits and its own record.
- **Closing a session's network waits for its goroutines.** A request to a provider that does not
  end with the network would break the 5 seconds of REQ-SBX-012.
- **The allow-list can only allow.** There is no entry that forbids a name, so a host removed from
  the preset comes back with a wildcard or a later `sandbox allow`.
- **The session manager inherits the environment of whichever command started it**, an exported
  API key included, and Go's debug switches too.
- **One manager process holds all of a user's sessions.** If it crashes, the broker ends every one
  of their VMs.
- **An older manager ignores a record field it does not know**, but refuses to start a session
  whose egress mode it does not know.

What the providers and tools say (read on 2026-12-22, not run). Facts about a tool carry their
source in the tables below:

- Prior art: Docker's sandboxes use a proxy on the host that adds the key, and the agent sees a
  placeholder (<https://docs.docker.com/ai/sandboxes/security/isolation/>). There the agent sends
  HTTPS and the proxy writes the header, so it has to open TLS, which is option 3 below. Adding a
  key to a plain HTTP request is off unless the user turns it on, because the key would travel
  unencrypted (<https://docs.docker.com/sandboxes/credentials/injection/>). So this is a precedent
  for keeping the key outside, not for plain HTTP.
- Every agent CLI we looked at can be given an API base URL. Whether each accepts plain HTTP to an
  address that is not loopback is **not verified**. That is the gate below.

## Options

### Where the key is

1. **The key in the VM** (`--env`, today). It works with every tool and every provider. The agent
   can read and send the key, and the key stays valid after the session is gone. The provider's
   host has to be allowed, for any key.
2. **A plain HTTP endpoint inside the session's network stack.** The guest talks to its gateway,
   which only this one VM can reach. No CA, no image change, no port on the host. The plain part
   stays inside this computer and carries only the placeholder; the key is added behind it and
   leaves over TLS. It works only for tools with a configurable base URL that accept `http://`. hyperbutler has to know each
   provider's host, header and paths, and follow their changes.
3. **TLS interception** with a CA per session. It works with tools that cannot change their base
   URL, and covers git and private registries. The guest's root is read-only, so without a new
   image the CA reaches only tools that read a variable for it, and a tool that pins certificates
   fails. The host gains a CA key and a TLS server that faces the guest.
4. **A proxy on the host's loopback.** It is the easiest to build and debug, with any HTTP
   library. Every program on the PC, of every user, could spend the key, so it would need a
   password of its own, which then is in the VM. ADR 0009 also keeps sessions away from the
   host's loopback, and this would need a hole.

### How the guest finds the endpoint

1. **The gateway's address and one port per provider.** Nothing changes in DNS or addressing.
2. **A name such as `api.hyperbutler.internal`.** Easier to read in a config file. It needs an own
   DNS answer, and lets a web page in the session's browser rebind another name to it.
3. **A second address.** It needs changes in the guest's network for no gain.

### Which hosts

1. **Built-in providers only**, each with its host, header, methods and paths in the code.
2. **Any host the user names**, with a header. It covers company gateways and regional hosts. A
   wrong entry sends the key to a wrong host, and no path list is possible.

### A spending guard

1. **A limit in money.** hyperbutler would need each model's price, and would have to read each
   request and answer. A list of prices is wrong as soon as a price changes.
2. **A limit on requests**, for each task or for each start of the session. Exact and simple, but
   one request can cost a hundred times another.
3. **None**, and the provider's own limits.

## Decision

The HTTP endpoint (option 2), on the gateway's address (option 1), for built-in providers only
(option 1), with a limit on requests per start of the session (option 2) next to the provider's
own limits.

`--env` stays for tools and providers this does not cover. TLS interception stays the
alternative for git and private registries, and for the whole feature if the gate fails.

**No code is written before the gate below has passed.** It passed for Claude Code on 2026-12-24, and
the maintainer decided to start with that provider alone. The others are added to the same structure
once their runs have passed; until then `credential add` refuses them. The scan for `background` is
for `openai` only, so it comes with that provider. So do the variables, paths and tests of `openai` and
`gemini` in this text.

### Commands

```text
hyperbutler sandbox credential add NAME --provider openai|anthropic|gemini [--workspace ID] [--replace] [--json]
hyperbutler sandbox credential ls [--json]
hyperbutler sandbox credential rm NAME [--json]

hyperbutler sandbox run   --credential NAME [--credential NAME] [--credential-requests N] ...
hyperbutler sandbox start [--credential NAME | --no-credential] [--credential-requests N] SESSION
```

- **`add` never takes the key as an argument**, because arguments are visible to other programs
  and stay in the shell's history. In a console it asks without echo. Otherwise it reads one line
  from standard input. It makes no request to test the key. Ctrl+C at the prompt first restores
  the console's mode, or that window would not show typing any more.
- **The key is checked before it is stored**: 20 to 512 letters, digits, `-`, `.`, `_` and
  `~`. Then no later error about a bad header can quote it, JSON, HTML and URLs never write it in
  another way, and the `*` that replace it in an answer can never make a new one. The placeholder itself is refused.
- **`--workspace`** is for an Anthropic key that belongs to the whole organization. Such a key
  needs a workspace with each request (<https://platform.claude.com/docs/en/manage-claude/api-keys>).
  The endpoint adds the stored one. Without the flag it adds none.
- NAME is 1 to 32 lower-case letters, digits and `-`, because names in the credential store do not
  tell upper case from lower case. An error about a wrong name does not repeat it: it can be a key.
- **`add NAME --replace`** needs no `--provider`, and keeps the workspace unless a new one is given. It
  does not change the provider, because sessions may use the credential.
- **`ls` shows name, provider, workspace, date and the sessions that use it.** Never the key, a
  part of it, its length or a hash.
- **`rm` works at once.** The endpoint reads the key from the store for each request, so the next
  request fails. A request that is already running ends normally. `rm` names the sessions that use
  the credential and does not refuse.
- **`--credential` attaches when the VM starts, and only then.** In a running session, open
  connections and pinned addresses would keep a direct way to the provider. One credential per
  provider, and several providers in one session.
- **The session's record keeps the credential's name.** `start` attaches it again and prints that.
  If it is gone from the store, `start` refuses and names `--no-credential`.
- `sandbox ls` and the session's JSON show the attached names.
- **MCP** (phase 5 of ADR 0014): `hyperbutler mcp --sandbox-credential=NAME[,NAME]`. It is the
  user's flag. No tool has an argument for a credential, lists the stored ones or changes the
  request limit. All sessions that one MCP server makes share one limit, because a client can hand
  over one session after another.

### Storage

The key is a generic credential in Windows Credential Manager:

| Field | Value |
|---|---|
| Type | `CRED_TYPE_GENERIC` |
| Target | `hyperbutler:TAG:sandbox-credential:NAME`; TAG is the installation's own tag, so two installations do not touch each other's entries |
| Persistence | `CRED_PERSIST_LOCAL_MACHINE`: this user's later sign-ins on this PC, and no other PC |
| User name | the provider, and the workspace if there is one |
| Blob | the key. The limit is 2560 bytes |

(<https://learn.microsoft.com/en-us/windows/win32/api/wincred/ns-wincred-credentialw>)

- The command writes the entry itself. The key does not cross the manager's pipe.
- **Other programs of the same user can read it**, with the same call hyperbutler uses. That is no
  worse than a key in an environment variable or a config file, and the docs say it.
- A network sign-in, as over some SSH servers, has no credential store
  (<https://learn.microsoft.com/en-us/windows/win32/api/wincred/nf-wincred-credreadw>). The
  command says so and does not fall back to a file.
- `hyperbutler uninstall` lists these entries with `--dry-run`, removes them, and keeps them with
  `--keep-data`.
- **The key is in the manager's memory while a request runs**, and Go cannot promise to wipe it. It
  can reach the page file, and a memory dump that an administrator or a debugging tool takes. A
  crash by itself should leave none: Go turns Windows Error Reporting off for its process unless
  `GOTRACEBACK=wer` is set (its 1.27 source, read and not run), and the manager starts without that
  variable. It writes no heap profile, and `diagnose` collects no dumps.

### Providers

| | `openai` | `anthropic` | `gemini` |
|---|---|---|---|
| Endpoint in the session | `http://192.168.127.1:8701` | `http://192.168.127.1:8702` | `http://192.168.127.1:8703` |
| Fixed host, port 443 | `api.openai.com` | `api.anthropic.com` | `generativelanguage.googleapis.com` |
| Header that hyperbutler adds | `Authorization: Bearer` | `Authorization: Bearer` | `x-goog-api-key` |
| `POST` | `/v1/responses`, `/v1/responses/compact`, `/v1/chat/completions` | `/v1/messages`, `/v1/messages/count_tokens` | `/v1beta/models/MODEL:` with `generateContent`, `streamGenerateContent`, `countTokens` or `batchEmbedContents` |
| `GET` | `/v1/models` | `/v1/models` | none |
| Query that passes | none | `beta=true`; for the list `limit`, `after_id`, `before_id` | `alt=sse` |

- Anthropic's docs name `Authorization: Bearer` for an API key and call `x-api-key` a legacy
  fallback (<https://platform.claude.com/docs/en/api/overview>). So a guest's own `Authorization`
  could win over an added `x-api-key`. The endpoint drops every form and sends one.
- **Methods and paths are compared exactly**, on the request target as it was sent, not on what Go
  made of it. It has to start with `/`: with a whole URL there, Go would take the host from it. A
  path with `%`, `//`, `\`, `;` or a dot segment is refused, not cleaned. MODEL is 1 to 128
  letters, digits, `.`, `_` and `-`.
- A query parameter outside the list is dropped, `key` and `access_token` among them.
- **Why the list is short.** With batches and files, the guest could start work that outlasts the
  session, and make, list and read things in the account. Both exist on the same host with the same
  key, so both are left out. So are images, audio and administration.
- **The listed paths can leave data at the provider too.** OpenAI keeps responses for 30 days if
  the request or the default says so
  (<https://developers.openai.com/api/docs/guides/your-data>). Files that Anthropic's code
  execution makes stay until somebody deletes them
  (<https://platform.claude.com/docs/en/agents-and-tools/tool-use/code-execution-tool>). The guest
  has no path to list them. The docs name the data controls.
- The list comes from the tools' source and docs. The gate shows whether it is enough. A new path
  is a one-line change with a review.

OpenAI has regional hosts such as `eu.api.openai.com`
(<https://developers.openai.com/api/docs/guides/data-residency>); a key that needs one does not
work in the first version.

### What the guest gets

The manager sets these for every terminal and task of the session:

| Provider | Variables |
|---|---|
| `openai` | `OPENAI_API_KEY`, `OPENAI_BASE_URL` and `OPENAI_API_BASE` (with `/v1`) |
| `anthropic` | `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_BASE_URL`, `ANTHROPIC_API_BASE` |
| `gemini` | `GEMINI_API_KEY`, `GOOGLE_GEMINI_BASE_URL` |

The key variables hold `hyperbutler-placeholder`. It is not secret and is never compared.

- **`ANTHROPIC_AUTH_TOKEN` and not `ANTHROPIC_API_KEY`**, because Claude Code asks a person to
  approve the second one first, and warns if both are set
  (<https://code.claude.com/docs/en/llm-gateway-connect>). The endpoint drops either. A tool that
  reads only `ANTHROPIC_API_KEY` gets the placeholder in its own setup, and the docs show how.
- **They count towards the limit on variables**, which the guest image sets. With all three
  credentials, a task takes 50 of the user's own instead of 58. The error says the number that is
  left.
- `--env` that names one of these is refused while that provider's credential is attached.
- An `--env` value or a command that contains the attached key is refused, without quoting it.
  This catches a mistake. It is not a boundary.
- hyperbutler does not write the agents' own config files. docs/sandbox.md shows the setup of each
  tool that passed the gate. Codex needs a few lines in its config: no `OPENAI_BASE_URL` was found
  in its source.

### The request

The endpoint builds a new request. It does not copy the guest's and remove what looks dangerous.

- **`Host` must be the endpoint's own address and port.** A request with an `Origin` header is
  refused, so a web page in the session's browser cannot use the key.
- **Headers pass by list.** `Content-Type`, `Content-Encoding`, `Accept`, `User-Agent` and
  `Idempotency-Key` for all, and for each provider:
  - `openai`: `OpenAI-Beta`, `originator`, `x-client-request-id`, `session-id`, `thread-id`,
    `x-codex-*`, `x-openai-*`, `x-responsesapi-*`, `x-stainless-*`
  - `anthropic`: `anthropic-*` except `anthropic-workspace-id`, `x-claude-code-*`, `x-stainless-*`
  - `gemini`: `x-goog-api-client`
- Anthropic asks a gateway to treat the `anthropic-*` headers as an open list and to forward
  `anthropic-beta` unchanged (<https://code.claude.com/docs/en/llm-gateway-protocol>).
- **Never forwarded**, whatever the list says: every credential header (`Authorization`,
  `x-api-key`, `api-key`, `x-goog-api-key`, `Cookie`, `Proxy-Authorization`), every header that
  chooses an account (`OpenAI-Organization`, `OpenAI-Project`, `anthropic-workspace-id`,
  `x-goog-user-project`), method overrides, `Forwarded`, `X-Forwarded-*`, `Expect`, `Range`, and
  the connection headers of
  [RFC 9110, section 7.6.1](https://www.rfc-editor.org/rfc/rfc9110.html#section-7.6.1).
- The names of dropped headers are counted, so a new one that a tool needs is found in the record.
  Not counted are those that every HTTP client sends: `Accept-Encoding`, `Accept-Language`,
  `Connection`, `Content-Length`, `Host`, `Keep-Alive` and `Sec-Fetch-Mode`.
- Added while building: `anthropic-organization-id` from the guest is dropped too, and so is every
  name with something else than letters, digits and hyphens, because some servers read
  `anthropic_workspace_id` as `anthropic-workspace-id`.
- **The body passes unchanged, and one field of it is read.** With `"background": true`, OpenAI
  answers at once and works on after the connection is gone, with a window of up to 8 hours
  (<https://developers.openai.com/api/docs/guides/background>). No time limit and no network cut
  would reach that. So on the two `/v1/responses` paths the body is scanned while it streams:
  - A top-level key that reads `background`, in any case or escaping and also if it comes twice, is
    refused with 400 unless its value is `false` or `null`. So is a body that is not one JSON
    object, or is compressed.
  - The last `}` is held back until the scan is done. The provider never gets a refused request
    whole.
  - Codex has no such field, and compresses only with a ChatGPT sign-in
    (<https://raw.githubusercontent.com/openai/codex/rust-v0.179.0/codex-rs/codex-api/src/common.rs>
    and `client.rs`, below).
- **Upstream**: HTTP/1.1 and TLS 1.2 or later, to the fixed host, with the certificate checked. Go
  can print every header of an HTTP/2 connection for debugging, so HTTP/2 is left out.
- **A `POST` is sent at most once**, because a repeat costs money. Go itself repeats one that has an
  `Idempotency-Key` if it can read the body again. So the body is never collected, and Go gets no
  way to rewind it.

### The answer

- **Headers pass by list**: `Content-Type`, `Content-Length`, `Date`, `Retry-After`,
  `retry-after-ms`, `x-should-retry`, `request-id`, `x-request-id`, `anthropic-ratelimit-*`,
  `x-ratelimit-*`, `openai-model`, `openai-processing-ms`, `x-codex-*`.
- Not passed: `Set-Cookie`, `Location`, `Alt-Svc`, trailers, and the headers that name the account
  (`anthropic-organization-id`, `anthropic-workspace-id`, `openai-organization`). A body can still
  name it, as in the name of a fine-tuned model or in an error. That is not removed.
- **The key is searched for in every header and in the body**, also where it is split between two
  reads. A header that holds it is dropped. In the body it is replaced by as many `*`. Only bytes
  that could be the start of the key are held back. That delays no event: an event ends with an
  empty line, and no key holds a line break.
- hyperbutler asks for an answer without compression. A compressed one cannot be searched, so it
  is refused.
- **The body of a 401 is replaced by hyperbutler's own text**, because a provider's message can
  quote part of the key. Other errors pass with their status and body, because the tools read
  them.
- **Redirects are never followed or passed on.** Any 3xx becomes a 502.
- This stops a provider that echoes the key as it is. A changed form, such as base64 or a letter
  at a time, is not found. None of the listed paths is known to return a request's headers.

### WebSocket, sizes and times

- **An upgrade is answered with 426.** Codex then uses plain requests for the rest of its session
  (<https://raw.githubusercontent.com/openai/codex/rust-v0.179.0/codex-rs/core/src/client.rs>);
  other failures only pause its WebSocket for some minutes. RFC 9110 section 15.5.22 asks for an
  `Upgrade` header in this answer, so it says `Upgrade: HTTP/1.1`. `CONNECT` is refused.
- Server-sent events pass as they come, with a flush after each read.

Limits per session, as starting values to be measured:

| What | Limit | Then |
|---|---|---|
| Connections to the endpoint | 64 | closed |
| Requests at once | 16 | 429 with `Retry-After: 1` |
| Request headers | 64 KiB, 10 s | 431 or closed |
| Request body | 128 MiB, streamed and not held in memory | 413 |
| Quiet time while the guest sends | 60 s | closed |
| Until the provider's headers arrive | 10 min | 504 |
| Quiet time inside an answer | 10 min | closed |
| One request in all | 60 min | closed |

Anthropic's own limit for a message is 128 MB (<https://platform.claude.com/docs/en/api/overview>).

**A guest that hangs up ends its request upstream at once.** Behind a base URL, Claude Code gives
up after 5 to 6 minutes without headers and tries again
(<https://code.claude.com/docs/en/network-config>). A shorter limit here would only bring that
repeat forward, and cut off tools that wait longer.

**The endpoint ends with the network.** Every request upstream is tied to the session's network,
so the cut at a task's time limit ends it within the 5 s of REQ-SBX-012. OpenAI's page on
background requests says that closing the connection cancels any other one. We have not checked what
the other two still charge for.

**A fault in the endpoint must not end the manager**, and with it every session of the user. Each
goroutine of the endpoint recovers from a panic, ends its own request and is counted in the record.
Go cannot recover from running out of memory, so no buffer grows with what the guest sends.

### The spending guard

**hyperbutler cannot limit money**, and does not claim to. What it can do:

- **A session gets 1000 model requests each time its VM starts** (`--credential-requests N`, `0` for
  no limit). All of its credentials share them. Token counts and model lists do not count. A
  request that then does not reach the provider does count, because an error does not always show
  how far it got. After
  that the endpoint answers 403. The start prints the number, and the session's record keeps it.
- **The count belongs to the session, not to a task.** A process that a task left behind would
  otherwise get a new 1000 with each `task start`, under the next task's name. A session that a
  person left with Ctrl+] would have no limit at all.
- Only `sandbox stop` and `sandbox start` begin a new count. No guest and no MCP tool can do that.
  For the sessions of an MCP server, it takes a restart of that server.
- **The endpoint stays open as long as the VM runs**, also after a task has ended and the session
  waits for its review (ADR 0014). A process left behind can then spend what is left of the count.
  The docs say to stop a session that is only waiting.
- The task's time limit ends the session, and the endpoint with it.

**The real limit is at the provider.** `credential add` prints, and the docs say: make a key for
hyperbutler alone, and give it a limit there, and an end date where the provider offers one.

| Provider | What it offers |
|---|---|
| OpenAI | hard limits for an organization, a project or a single key; "Enforcement is not instantaneous" (<https://developers.openai.com/api/docs/guides/spend-limits>) |
| Anthropic | a monthly limit for the organization and for each workspace (<https://platform.claude.com/docs/en/api/rate-limits>) |
| Gemini | a limit for a project, called experimental, with about 10 minutes of delay (<https://aistudio.google.com/docs/billing>) |

### The provider's host in the allow-list

- **The host of an attached credential is not on the session's list, and nothing puts it there.**
  The preset leaves it out. `--allow` and `sandbox allow` refuse the host, a name below it and a
  wildcard that covers it, on every port, with a text that says why. The policy stays a list of
  what is allowed; it needs no new kind of entry.
- An entry that the session has from before is left out while the credential is attached, and the
  start prints it.
- **The other providers' hosts stay in `dev`.** An attacker's key for one of them takes an upload,
  but so does an attacker's token for `github.com`, which is in `dev` as well. `locked` is the mode
  against uploads (ADR 0009). MCP leaves all provider hosts out (ADR 0014).
- **`open` with a credential is refused.** It has no policy, so nothing could be taken away.
- `locked` with a credential reaches the endpoint and what the user adds.
- An agent's own telemetry and update hosts are usually refused. The gate shows whether a tool
  minds.

### The host's proxy and certificates

- The endpoint uses the first of these that is set: a proxy from a policy, `proxy.https` with
  `proxy.noProxy`, or `HTTPS_PROXY` with `NO_PROXY`. The last is what the update check and `sandbox
  install` do today.
- **The variables are those of the command that starts the VM.** It sends them with that request,
  and they are saved nowhere. The manager's own environment is not used, because it comes from
  whichever command started the manager.
- A proxy's password is never printed, as today. A proxy address that cannot be read stops the start:
  the library would go around such a proxy, or make another host of it, without an error.
- Certificates are checked against the Windows store, so a company's root works, and against
  `ca.extraFile`. There is no switch to skip the check.
- **A company proxy that opens TLS sees the key**, as it does for every program on that PC.

### Managed policy

There is no new policy. `DisableSandbox` covers `credential add` and `--credential`; `ls` and `rm`
still work, so a user can clean up. `ProxyHttps`, `ProxyNoProxy` and the certificate settings
apply as above. A policy that forbids only credentials would push users back to `--env`, which is
worse. docs/policy.md gets these sentences.

### What is recorded

The host's part of `sandbox record` (ADR 0014) gets, for each attached credential:

- its name, the provider and the host;
- requests by path of the table and by status class, and bytes each way;
- refusals by reason, and how often the key was found in an answer;
- the names of dropped headers. Each name on the list of what is never forwarded has a counter of
  its own. Of the others, 32 are kept, escaped and cut, and the rest are counted. So a guest cannot
  hide an attempt to change the account behind 32 made-up names;
- faults in the endpoint.

A task's record counts from its start to its end, and says that another terminal or a process from
before may have sent some of it. Next to that it has the total since the VM started.

`sandbox blocked` shows a refused method and path, escaped, cut and without the query.

**Never recorded, logged or put in an error**: the key, a part, its length or a hash; a request or
answer body; a header's value; a query. Go's own errors can hold an address with a proxy's
password, so the endpoint logs a fixed word for each kind of error and never the error's text.

The manager starts without the known API key variables, `GODEBUG` and `GOTRACEBACK`, whether or
not a credential is used.

### Older versions

The pipe protocol goes up by one, and a request with a credential needs it. A session with a
credential also stores an egress mode that older managers do not know. They then refuse to start
it. Otherwise they would ignore the credential and quietly allow the provider's host again.

An older manager can still save such a session's record, for a `sandbox allow` while it is stopped, and
then drops the names. v0.4.0 did that in a test. The mode stays, so the session starts only with
`--credential` or `--no-credential` afterwards.

### Failure texts

An error that hyperbutler makes has the provider's JSON form, so the tool shows its message. Each
text starts with `hyperbutler:`, because the user must see that it is not the provider's.
Permanent ones also send `x-should-retry: false`, which Claude Code reads
(<https://code.claude.com/docs/en/llm-gateway-protocol>).

| When | Status | Text after `hyperbutler:` |
|---|---|---|
| path or method not on the list | 404 | `POST /v1/files is not available through a sandbox credential` |
| `Origin` or a wrong `Host` | 403 | `this endpoint does not serve web pages` |
| WebSocket (any other `Upgrade` is only left out) | 426 | `WebSocket is not supported here; use HTTP` |
| credential removed | 403 | `the credential NAME was removed on the host; add it again with "hyperbutler sandbox credential add"` |
| store not readable | 503 | `cannot read the credential NAME from Windows Credential Manager` |
| provider answered 401, or Gemini 400 with the reason `API_KEY_INVALID` | the same | `PROVIDER refused the credential NAME; replace it on the host with "hyperbutler sandbox credential add NAME --replace"` |
| request limit | 403 | `this session has used its 1000 model requests; stop and start it on the host for more (--credential-requests)` |
| background request | 400 | `"background" is not available through a sandbox credential: it would run on after the session` |
| body that cannot be scanned | 400 | `the request is not a plain JSON object` |
| fault in the endpoint | 502 | `internal error` |
| too many at once | 429 | `16 requests are already running` |
| body too large | 413 | `the request is larger than 128 MiB` |
| provider not reached | 502 | `cannot reach HOST from the host: name not found`, or `connection failed`, `certificate not trusted`, `proxy refused` |
| redirect or compressed answer | 502 | `HOST sent an answer that is not passed on: redirect` or `compressed` |
| no answer | 504 | `HOST did not answer in 10 minutes` |
| the time for one request is over, before an answer | 504 | `the request took longer than 60 minutes` |

On the command line:

| When | Text |
|---|---|
| `--egress open` | `--credential needs --egress dev or locked: in open, the agent could reach the provider with any key` |
| start of a session whose credential was removed | `the credential NAME of this session is not stored any more; "hyperbutler sandbox credential add NAME" stores it again, and "hyperbutler sandbox start --no-credential SESSION" starts without it` |
| unknown name | `no credential named NAME; "hyperbutler sandbox credential ls" shows them` |
| two for one provider | `NAME and OTHER are both for PROVIDER; a session takes one` |
| `--allow` or `sandbox allow` that covers the host | `HOST is reached only through the credential NAME in this session` |
| `--env` conflict | `OPENAI_API_KEY is set by the credential NAME; leave out --env OPENAI_API_KEY` |
| running session | `a credential is attached when a session starts; stop it first, then "hyperbutler sandbox start --credential NAME SESSION"` |
| no credential store | `this sign-in has no Windows credential store (a network logon, such as SSH); run this in a desktop session` |

### What a hostile agent can still do

docs/sandbox.md must say this next to `--credential`:

- **Use the key while the session runs.** Every process in the VM can, not only the agent.
- **Spend money**, up to the request limit and the provider's own limits. All of it can be gone
  within minutes.
- **Send the project to that provider**, under the user's account. That is what a cloud agent does.
  What it sends can stay in the provider's logs.
- **Send data out through the provider.** This is not a full stop against leaks, in `locked`
  neither. A request can name a server that the provider then calls:
  - OpenAI calls an MCP server at a `server_url` in the request, without approval if the request
    says so, and warns that "A malicious server can exfiltrate sensitive data from anything that
    enters the model's context."
    (<https://developers.openai.com/api/docs/guides/tools-connectors-mcp>)
  - Anthropic does the same with `mcp_servers`
    (<https://platform.claude.com/docs/en/agents-and-tools/mcp-connector>), and its web fetch tool
    fetches addresses from the conversation, with "residual risk"
    (<https://platform.claude.com/docs/en/agents-and-tools/tool-use/web-fetch-tool>)
  - Gemini fetches up to 20 addresses per request (<https://aistudio.google.com/docs/url-context>)
  - All three fetch an image or a document from an address in the request, with no tool involved
    (<https://platform.claude.com/docs/en/build-with-claude/vision>,
    <https://developers.openai.com/api/docs/guides/images-vision>,
    <https://ai.google.dev/gemini-api/docs/file-input-methods>). The address itself can carry the
    data, and in the record this is a model request like any other
- **Reach a provider with another key** if another allowed host serves it, for example a proxy
  service, or a CDN name that also answers for the provider. TLS hides that, as today.

What it cannot do: learn the key, use it after the session, use it on another host, path or
account, or reach the provider with an attacker's key by the direct way.

An organization can turn off web fetch (same page as above) and, separately, "Allow images and
PDFs by URL" at Anthropic; both are on by default. We found no such switch for images in OpenAI's
and Gemini's pages. The docs name the switches that exist.

### The gate

These runs come before any product code. They need no hyperbutler: nginx plays the endpoint in a
container, and the agents run in a container whose network has no other way out. Any Docker engine
will do. The maintainer supplies one key per provider, made for this test, with a low limit, and
deletes them afterwards.

The commands and the configuration below were written from the docs and have **not been run**.
`MODEL` is a cheap current model of the provider. `PROJECT` is a small Git repository with a
`calc.py` that has a bug and a `test_calc.py` that fails because of it. `TASK` is: `The test in
test_calc.py fails. Fix calc.py, run "python3 -m unittest" and tell me the result.`

**The endpoint.** `gate.env` holds `HB_KEY_OPENAI`, `HB_KEY_ANTHROPIC` and `HB_KEY_GEMINI`, and
stays outside every repository. The nginx image fills in templates from the environment
(<https://hub.docker.com/_/nginx>). `GATE/hb.conf.template`, shown for one provider:

```nginx
log_format gate '$server_port $request_method $request_uri $status in=$request_length '
                'out=$bytes_sent t=$request_time origin="$http_origin" upgrade="$http_upgrade" '
                'sent="$http_authorization|$http_x_api_key|$http_x_goog_api_key"';
server {
  listen 8702;
  access_log /dev/stdout gate;
  client_max_body_size 128m;
  if ($http_upgrade) { return 426; }
  location / { return 404; }
  location ~ ^/v1/(messages|messages/count_tokens|models)$ {
    proxy_pass https://api.anthropic.com;
    proxy_ssl_server_name on;
    proxy_ssl_verify on;
    proxy_ssl_verify_depth 4;
    proxy_ssl_trusted_certificate /etc/ssl/certs/ca-certificates.crt;
    proxy_http_version 1.1;
    proxy_buffering off;
    proxy_request_buffering off;
    proxy_read_timeout 600s;
    proxy_pass_request_headers off;
    proxy_set_header Host api.anthropic.com;
    proxy_set_header Connection "";
    proxy_set_header Authorization "Bearer ${HB_KEY_ANTHROPIC}";
    proxy_set_header Accept-Encoding identity;
    proxy_set_header Content-Type $http_content_type;
    proxy_set_header Content-Encoding $http_content_encoding;
    proxy_set_header Accept $http_accept;
    proxy_set_header User-Agent $http_user_agent;
    proxy_set_header anthropic-version $http_anthropic_version;
    proxy_set_header anthropic-beta $http_anthropic_beta;
  }
}
```

The other two servers follow the tables above. Because only named headers pass, the runs also
test the header list. `sent` shows the guest's header, which must be the placeholder.

```text
docker network create --internal --subnet 10.213.7.0/24 hb-gate
docker run -d --name hb-gate-proxy --env-file gate.env -e NGINX_ENVSUBST_FILTER=^HB_ -v GATE:/etc/nginx/templates:ro nginx:1.31.11
docker network connect --ip 10.213.7.2 hb-gate hb-gate-proxy
```

**The agents.** An image from `debian:trixie-slim`, like the sandbox image, with Debian's
`nodejs`, `npm`, `git`, `curl` and `python3`, a user that is not root, and these versions (npm's
newest on 2026-12-22): `@openai/codex@0.179.0`, `@anthropic-ai/claude-code@2.1.355`,
`@google/gemini-cli@0.74.1`, `@opencode/cli@2.6.6`, `@github/copilot@1.0.129`. aider 0.86.2 wants
a Python older than 3.13 (<https://pypi.org/project/aider-chat/>), so it gets an image from
`python:3.12-slim`. Each run starts from an empty home folder and a fresh copy of the project:

```text
docker run --rm -it --network hb-gate --env-file agent.env -v PROJECT:/w -w /w hb-gate-agent COMMAND
```

`agent.env` holds the variables of "What the guest gets", with `10.213.7.2` as the address. This is
a private address that is not loopback, as in a session. Each row adds or removes what it names.

| # | What | Exactly what to run | It passes if |
|---|---|---|---|
| G0 | The set-up itself | `curl -m 10 https://api.anthropic.com/`, then a `POST` with a small message to `http://10.213.7.2:8702/v1/messages` with `Authorization: Bearer wrong`; the same for the two other providers | the first fails; the others return 200, so the added key was used |
| G1 | Codex, own provider | `~/.codex/config.toml` with `model_provider = "hb"` and `[model_providers.hb]` with `name`, `base_url = "http://10.213.7.2:8701/v1"`, `env_key = "OPENAI_API_KEY"`, `wire_api = "responses"`; `codex exec --sandbox danger-full-access -m MODEL "TASK"` | common criteria |
| G2 | Codex, built-in provider | the same, but only `openai_base_url = "http://10.213.7.2:8701/v1"` in the file and `CODEX_API_KEY` with the placeholder | common criteria; the log shows 426 and then `POST /v1/responses` |
| G3 | Claude Code, unattended | `claude -p --dangerously-skip-permissions --model MODEL "TASK"` | common criteria |
| G4 | Claude Code, first start by a person | `claude` with an empty home; then TASK. If it stops, again with a documented setting that gets past it | it gets to its prompt without a sign-in and does the task; note every question and the setting |
| G5 | Gemini CLI | `~/.gemini/settings.json` with `security.auth.selectedType` set to `gemini-api-key`; `gemini --yolo --skip-trust -m MODEL -p "TASK"`; then once without the file | common criteria with the file; without it, note the result and the kind of sign-in it reports |
| G6 | opencode | `opencode.jsonc` with `providers.openai.settings.baseURL`, and a rule that allows every tool; `opencode run "TASK"`; once with `transport` left out, once with `"http"`; then the same for `anthropic`, with `ANTHROPIC_API_KEY` set to the placeholder | common criteria |
| G7 | aider | `aider --model openai/MODEL --yes-always --no-check-update --message "TASK"`, then `--model anthropic/MODEL` with `ANTHROPIC_API_KEY` set to the placeholder | common criteria |
| G8 | Copilot CLI | `~/.copilot/providers.json` with an `openai` provider and its `baseUrl`, `COPILOT_OFFLINE=true` (<https://docs.github.com/en/copilot/how-tos/copilot-cli/customize-copilot/use-byok-models>); `copilot --allow-all-tools -p "TASK"` | common criteria |
| G9 | A permanent refusal | nginx answers every `POST` with 403, `x-should-retry: false` and the JSON of "Failure texts"; G1, G3 and G5 again | each ends by itself within 2 minutes with a code other than 0, and prints the text |
| G10 | A long quiet answer | G1 and G3 with a question that makes the model think for several minutes | the answer arrives whole and was asked for once; note the longest gap and any repeat |

**Common criteria.** The command ends with code 0. `calc.py` is fixed, `python3 -m unittest`
passes, and nothing else changed. The log shows only listed paths, no `Origin`, and no key but the
placeholder. Note for each run the number of model requests, the start-up delay that blocked hosts
cause, whether the tool asked for `/v1/models`, and every 404: they decide the path list and the
default of 1000.

**What decides.**

- **G0, G1, G3 and G4 must pass, and G9 for Codex and Claude Code.** Then the work starts.
- **G4 counts because `sandbox run DIR claude` is the usual way in.** At its first start Claude Code
  checks that it reaches `api.anthropic.com` and `platform.claude.com`, and exits if it cannot
  (<https://code.claude.com/docs/en/errors>). A session with this credential refuses both. The page
  does not say whether the check runs when a token is set. If only G4 fails, `anthropic` could
  still serve `claude -p`; whether that is worth it is the maintainer's decision.
- If only one of Codex and Claude Code passes, that provider alone can be built. Whether that is
  worth it is the maintainer's decision, and is written here.
- If neither passes, this ADR is rejected. TLS interception gets an ADR of its own, and MCP hands
  over builds and tests only.
- G5 decides whether `gemini` is in the first version.
- G2, G6, G7, G8 and G10 decide what the docs and the limits say. They block nothing.
- A missing path or header is not a failure. It is added to the list here, with a reason, and the
  run is repeated.

The results go into this ADR as a table with versions and date. One difference stays: in a session
a refused name gets "no such name", and on Docker's internal network the lookup fails in another
way. So G1, G3 and G4 are run once more in a real session when the code exists.

**A dry run without keys, 2026-12-24.** A small server took the provider's place: it asks for one
shell command that fixes `calc.py`, then says it is done. So this shows how the tools behave, and
**nothing about the gate itself**: no model answered. The runs with a key are below. The
network, the image and the versions were those of the gate, on Docker Engine 29.10.2.

| # | Result |
|---|---|
| G0 | The direct way failed (name not found). With a wrong key, nginx reached all three providers: 401 from OpenAI and Anthropic, 400 from Gemini. `/v1/files` and `/v1/batches` got 404, an upgrade 426 |
| G1 | The task was done, code 0, 2 model requests. Plain HTTP to a private address is accepted. Codex ends 10 s after its last line; the reason was not looked for |
| G2 | The task was done. One upgrade, answered with 426, then `POST /v1/responses` |
| G3 | The task was done in 1 s, 2 model requests |
| G4 | **It gets to its prompt without a sign-in**, with both of Anthropic's hosts refused. It asks for the colours, shows security notes, and asks whether to trust the folder, where the default is "No, exit". In manual mode the task was done, with one question before the command. In auto mode, which is on at first, see below |
| G5 | The task was done with the file and `--skip-trust`; without `--skip-trust` it ends with code 55. Without the file: "Invalid auth method selected", code 41 |
| G9 | All three printed the text and ended with code 1: Claude Code after 2 s and 1 request, Gemini CLI after 4 s and 1 request, Codex after 9 s and 6 requests. Codex does not read `x-should-retry` |

Not tried: G6, G7, G8 and G10. What follows from it:

- **Claude Code's auto mode needs the body and the answer unchanged.** It sends a field
  `safeguards` with the `anthropic-beta` value `dangerous-tool-use-2026-09-03`, and looks for
  `safeguard_results` in the answer. The stand-in sends none, so Claude Code showed a notice that
  the gateway is not compatible, asked for the checks with requests of its own, and did not run
  the command. This ADR passes all three as they are, which is what Anthropic asks for
  (<https://code.claude.com/docs/en/auto-mode-classifier-billing>). From 2027-02-16, an endpoint that does
  not would leave auto mode asking or refusing. So G4 is run in both modes with the real key, and
  `/status` has to show the "Auto mode server" row as `Enabled` (it did, below).
- `HEAD /api/hello` comes at each start of Claude Code. A 404 does no harm, and the docs say so
  (<https://code.claude.com/docs/en/llm-gateway-protocol>). It is not counted as a refusal in the
  record.
- Claude Code also sends `x-app`, which is not on the list. The runs with a key show whether
  it is missed.
- OpenAI's 401 quoted the wrong key as it was sent. This confirms that the body of a 401 has to be
  replaced.
- **Gemini answers a bad key with 400**, `INVALID_ARGUMENT` and the reason `API_KEY_INVALID`, not with
  401. The text for a refused credential has to cover that too.

**The gate for Claude Code 2.1.355, 2026-12-24**, with a real key and `claude-haiku-5-5`, on Docker
Engine 29.10.2. **`anthropic` has passed.** Codex and Gemini CLI wait for keys, so the gate as a
whole is still open.

| # | Result |
|---|---|
| G0 | Passed for `anthropic`: the direct way failed, and the request with `Bearer wrong` got 200 in 0.5 s, so the added key was used. `GET /v1/models` works |
| G3 | Passed: `calc.py` fixed, the tests pass, nothing else changed, code 0 |
| G4, manual mode | Passed: the prompt without a sign-in, then the task. The questions were those of the dry run |
| G4, auto mode | Passed: "Allowed by auto mode", no notice about the gateway, and `/status` shows "Auto mode server: Enabled" |
| G9 | Passed in the dry run; it needs no model |

- The three runs of the task made 12 model requests together, each with 5 to 63 KB of request. The
  default of 1000 is far away.
- Nothing asked for a path outside the list but `HEAD /api/hello`. Without `x-app`, everything worked, so
  it stays off the list.
- The key was in no file of the agents' home folders, in none of the containers' settings and not in
  the proxy's log.
- As a guest might try: a made-up `anthropic-workspace-id` and an `x-api-key` of its own changed
  nothing, and files, batches and the organization's paths got 404.
- The provider's answers carry `anthropic-organization-id` and `anthropic-workspace-id`. nginx passed
  them on; the endpoint must not, as decided above.
- G10 was not run.

What is known before the runs, from source and docs:

| Tool | Base URL | Plain HTTP beyond loopback |
|---|---|---|
| Codex 0.179.0 | `openai_base_url` or `base_url` in its config (<https://learn.chatgpt.com/docs/config-file/config-advanced>) | the docs show `http://proxy.example.com` |
| Claude Code 2.1.355 | `ANTHROPIC_BASE_URL` (<https://code.claude.com/docs/en/llm-gateway-connect>) | every example is `https`; no rule found; the source is closed |
| Gemini CLI 0.74.1 | `GOOGLE_GEMINI_BASE_URL` | the docs demand HTTPS (<https://github.com/google-gemini/gemini-cli/blob/v0.74.1/docs/reference/configuration.md>), the code only checks that it is a URL (<https://github.com/google-gemini/gemini-cli/blob/v0.74.1/packages/core/src/core/contentGenerator.ts>); this can change with any version |
| opencode 2.6.6 | `settings.baseURL` (<https://opencode.ai/docs/providers/>) | the docs show `http` for a local server |
| aider 0.86.2 | `OPENAI_API_BASE` (<https://aider.chat/docs/llms/openai-compat.html>) | no rule found |
| Copilot CLI 1.0.129 | `baseUrl` in `providers.json` (<https://docs.github.com/en/copilot/reference/copilot-cli-reference/cli-config-dir-reference>) | not found; the source is closed |

Claude Code also asks Anthropic before each web fetch unless `skipWebFetchPreflight` is set
(<https://code.claude.com/docs/en/network-config>), and that host is refused. Gemini CLI, with the
base URL set and no settings file, picks a sign-in kind of its own (`GATEWAY`) and may choose
another model. The docs therefore show the file with `gemini-api-key`.

### Tests

- **Unit tests** with a hostile fake guest and a fake provider that echoes all it gets: in
  headers, a `Location`, a trailer, a body cut at every place, compressed, and in a 401. The key
  is in no byte of the answer, the record, the log or an error.
- Every credential header, alone, doubled, in odd case and named in `Connection`: exactly one
  reaches the provider, and it is the stored one.
- 32 made-up header names, then `anthropic-workspace-id`: the record has it. An organization's key
  with another workspace from the guest: only the stored one arrives.
- The host stays refused with the preset, `--allow`, a wildcard, `lan:`, `sandbox allow` while
  running, an entry from before, another port and an address that another name answered with.
- `background` as `true`, `1`, `"true"`, escaped, in capitals, twice, after 100 MiB, nested (which
  passes) and in a compressed body. The provider never gets a refused request whole.
- A provider that reads a `POST` with an `Idempotency-Key` on a used connection and hangs up gets
  no second one.
- A panic in each goroutine of the endpoint: the request ends, and the process and the next request go
  on.
- The network is cut during an upload, before the headers and during a stream, with `-race`: all
  goroutines end within 5 s. A guest that hangs up ends the request upstream.
- The request limit with 16 at once, in a session with only a terminal, and across two tasks with a
  process that the first one left; `rm` between two requests.
- A stream cut where the key could start: each event arrives before the next one is sent.
- 50 variables with three credentials pass and 51 do not. Ctrl+C at the prompt of `add` leaves the
  console's mode as it was.
- One table for the proxy: policy, setting, variables of the command, variables of the manager
  (never used), with and without `noProxy`, a private root in `ca.extraFile`, a wrong
  certificate; no proxy password in any text.
- The manager's environment holds no key variable. `uninstall --dry-run` lists what `uninstall`
  removes. A record with a credential is refused by the 0.4 mode check.
- **Fuzz targets**, each raising `FUZZ_MIN_TARGETS` by one:

| Target | What must hold |
|---|---|
| request target | whatever passes is exactly one entry of the table, and is sent as it was compared; the seeds have `%2F`, dot segments, a whole URL and two `Host` lines |
| request headers | the result holds only listed names, one credential, and no value with a line break |
| scan for `background` | what it passes, Go's own JSON decoder reads as one object without that key set, in any case |
| search for the key | with the key anywhere and any cuts, the output never holds it; without it, the output is identical |
| stored entry and name | no input crashes; what is accepted reads back the same |
| the whole endpoint, raw bytes in | no crash; the fake provider sees only its host, listed paths and the stored key; the guest never sees the key |

- **VM test** by hand: G1, G3 and G4 in a real session, and a forced crash of the manager on a PC
  that collects dumps.
- The allow-list of network calls (`internal/notelemetry`) gets a reviewed line for the endpoint.
- The code gets an adversarial review before it is merged. It parses hostile input and holds a
  secret.

### Also rejected

- **Reading request bodies** to refuse tools and addresses that reach other servers. The format
  changes often, new tools appear on the provider's side, and a filter that misses one looks like a
  promise. It would also break normal requests. `background` is different: one flag of one API,
  without which the time limit of ADR 0014 would not hold.
- **Closing the endpoint while no task and no terminal is in use.** After Ctrl+] the manager cannot
  tell whether a program still runs, and the next task would open it again for whatever was left
  behind. One count for the session is simpler and covers both.
- **Filtering `anthropic-beta`.** The same reasons, and Anthropic asks gateways not to.
- **A placeholder that is a session secret.** Only this VM reaches the endpoint, and every process
  in the VM could read the secret.
- **The key in a file or an environment variable of the manager.** Both end up in backups or child
  processes. Git runs with the manager's environment.
- **`HostForwards`**, which the stack has. They connect to a real port on the host.
- **Any host with any header** in the first version. See "Open questions".

## Adversarial review

The draft was reviewed on 2026-12-22. The findings and their answers:

- **A background request at OpenAI runs on after the session** (high). Fixed: that one field is read
  and refused.
- **Each task got a new 1000 requests, and a terminal session had no limit** (high, found twice).
  Fixed: one count for each start of the VM, and one for all sessions of an MCP server, which could
  otherwise start session after session. The rule that closed the endpoint between tasks is gone.
  Accepted: a process left behind can spend the rest of the count while the session waits for its
  review.
- **Images and documents by address are a way out without any tool** (medium). Accepted and added to
  what the docs must say, with Anthropic's switch.
- **A crash of the endpoint ends every session, and Windows may dump the key** (medium, and low).
  The first is fixed: each goroutine recovers. The second is rejected as it was put: Go turns the
  error reporting off that writes such dumps, and only `GOTRACEBACK=wer` turns it on, which the
  manager starts without. It is now a test and not a promise, and the text names the dumps that
  remain.
- **Claude Code's first start needs two hosts that the session refuses** (medium). Fixed: that run
  now decides, and the variable is `ANTHROPIC_AUTH_TOKEN`. Two runs for two variables were one too
  many, since the endpoint drops both.
- **Docker's way is TLS interception, and the draft left that out** (medium). Fixed in "Context".
- **Nobody with a subscription or a cloud platform gains anything** (medium). Accepted and said at
  the top. A gate run with a subscription was rejected. It needs hosts that the gate's network and
  `dev` refuse anyway, so the result is known, and it would put a personal sign-in into the test.
- **Organization keys at Anthropic could not work** (medium). Fixed: the workspace is stored with
  the key. The guest's own value is still dropped.
- **Removing other providers' hosts breaks sessions and stops no upload; a deny entry contradicts
  "the user decided it"** (medium). Fixed: the others stay, and there is no deny entry. A wildcard
  that covers the credential's host is refused when it is added. Leaving wildcards out of the
  requirement was rejected: REQ-SBX-017 says that no other key reaches that host.
- **The search for the key in answers is not worth its price** (medium). Rejected. REQ-SBX-017 is
  tested with a provider that echoes what it got, and nothing else covers an echo in a body. The
  delay that the finding feared cannot hit an event (see "The answer"); a test shows it.
- **Data stays at the provider, account names pass in bodies, made-up header names fill the record,
  Go can repeat a `POST` and reads a whole URL as the host, variables run short, the gate's Gemini
  run takes another path, Ctrl+C leaves the console without echo** (low): each answered in the
  sections above.
- **`HTTPS_PROXY` is ignored here and used elsewhere** (low). Fixed: the same order everywhere, with
  the variables of the command that starts the VM.
- **Claude Code gives up before the endpoint does, and pays twice** (low). A shorter limit was
  rejected: the repeat would only come sooner. Fixed instead: a guest that hangs up ends the request
  upstream.
- **`COPILOT_OFFLINE` has no source** (low). It has one, on another page, which is now named.

Accepted from the start:

- **It protects the key and not the code.** The agent can still send the project to the provider,
  and through the provider to others. What it gains: the key is not lost, cannot be used after the
  session, and an attacker's key for that provider has no direct way. The docs must not call
  `locked` with a credential a full stop.
- **It depends on other companies' tools accepting plain HTTP.** Gemini's docs already forbid it,
  and a later version of any tool can end this. Its users are then back to `--env`.
- **hyperbutler now follows three APIs.** A new path or header needs a release. The record names
  what was refused, so the fix is short.
- **The manager parses hostile HTTP and holds the key in one process.** It already parses the
  guest's packets, DNS and TLS hellos. The HTTP part is Go's own server with tight limits. A bug
  there that gives the guest control over the manager also gives it the user's account, with or
  without this feature.
- **1000 requests is a number out of the air**, until the gate has counted.

## Consequences

- A cloud agent can work unattended without its key in the VM, and phase 5 of ADR 0014 can hand
  over work to one.
- Users have a second way to give a key. The docs lead with `--credential` and keep `--env` for
  the rest.
- With a credential attached, `dev` lacks that provider's host, and a wildcard that covers it is
  refused. Somebody who needs `*.googleapis.com` next to Gemini has to name the hosts.
- A long session of a person can meet the request limit in the middle of the work. It takes a stop
  and a start, and the disk stays.
- hyperbutler holds a secret for the first time. `uninstall`, `diagnose` and bug reports have to
  keep that in mind; `diagnose` reads neither the credential store nor session files.
- docs/sandbox.md, docs/policy.md, docs/mcp.md, docs/usage.md (the proxy settings now also
  serve the endpoint) change with the code.
- Found on the way: `sandbox install` ignores a proxy that a policy sets. That is a bug of its own
  and does not wait for this.
- Revisit if a tool that passed the gate stops accepting plain HTTP, if a provider moves its
  models to WebSocket only, or if many users need a custom host.

### Open questions

1. Is one provider enough to start, if only one of Codex and Claude Code passes? **Yes**, the
   maintainer decided on 2026-12-24: `anthropic` first. Its first start by a person works too.
2. Custom hosts, for company gateways and regional OpenAI hosts: a second step with a warning, or
   never?
3. The default of 1000 requests, also for a person's own session, and the limits table, after the
   gate has numbers.
4. Subscription sign-ins: do the providers' terms allow this at all?
5. Do administrators want a policy for credentials, although it could only advise?

## Requirements

REQ-SBX-017 (ADR 0014) stays the core one: the key never enters the VM.

| ID | Requirement | Acceptance criterion (how measured) | Pri |
|---|---|---|---|
| REQ-SBX-018 | The guest chooses only a listed path and the body. | For every method, path, query and header a guest sends, the fake provider sees only its fixed host, a listed method and path, listed headers and exactly one credential, the stored one; account headers of the guest never arrive; no redirect is followed; a `POST` arrives at most once (unit and fuzz tests). | P1 |
| REQ-SBX-019 | An attached provider is reached only through the endpoint. | In `dev` and `locked`, a lookup of and a connection to the provider's host or a name below it is refused, with the preset, an entry from before and on every port; `--allow` and `sandbox allow` refuse every entry that covers it, wildcards and `lan:` too; `open` with a credential does not start (unit tests). | P1 |
| REQ-SBX-020 | Spending has a bound and ends with the session. | A network cut ends every request within 5 s, also during an upload and a stream; no request that asks for background work reaches the provider whole; request N+1 since the VM started never reaches it, also with 16 at once, without a task, and after a second task started; the sessions of one MCP server share one N (unit and fuzz tests, `-race`). | P1 |
| REQ-SBX-021 | The key is stored only in Windows Credential Manager. | After `add`, attach, a request and a crash of the manager, the key is in no file under hyperbutler's data folder and in no process's arguments or environment that hyperbutler started; a crash leaves no dump on a PC with `LocalDumps` set (by hand); after `rm` the next request is refused; `uninstall --dry-run` lists the entries and `uninstall` removes them (Windows unit tests with a test tag). | P1 |
| REQ-SBX-022 | The record shows the use of a credential, and never its content. | The record holds the name, provider, counts, bytes, refusals and dropped header names; no body, header value, query or any part of the key is in the record, the log or an error (unit tests with an echoing provider and failing proxies). | P1 |
| REQ-SBX-023 | Answers stream unchanged. | Without the key in it, an answer's body is byte-identical, and each event reaches the guest before the provider sends the next one (unit test); G1, G3 and G4 pass in a real session (VM test, by hand). | P1 |
| REQ-SBX-024 | An older version does not weaken a session. | A manager without this feature refuses to start a session with a credential, and a new command refuses to use such a manager for one (unit tests against the older record and protocol checks). | P1 |
| REQ-SBX-025 | A fault in the endpoint stays in its request. | A panic in any goroutine of the endpoint ends that request only; the manager and the user's other sessions go on, and the record counts it (unit test: the process and the endpoint's next request go on). | P1 |
