# The agent sandbox

`hyperbutler sandbox` runs a coding agent, or any command, in a Linux VM of its own. The
agent works on a copy of your project. Nothing it does reaches your files until you read
the changes and apply them, and the network it can reach is decided by a mode you choose.

The design and the threats it answers are in [ADR 0009](adr/0009-agent-sandbox.md).

You need the same machine as for the Docker engine (Windows 11, x64, virtualization on).
The Docker VM does not have to be running, and a session does not use it.

## Installing the image

A session boots a Linux image of its own, which is not part of the main installer: it is about
twice the size of everything else, and many people never start a session. It is a second
MSI, "hyperbutler agent sandbox" in Apps, about 270 MB to download and about 680 MB on disk (the image, and Windows Installer's copy of the
package).

```powershell
hyperbutler sandbox install
```

`sandbox run` and `start` offer the same when the image is missing or does not match, and say
how much they would download; nothing is downloaded without you saying yes. Where nobody can
answer (a script, redirected input), they print the command and fail.

The command downloads the MSI of your hyperbutler's own release from GitHub, refuses it unless
its SHA-256 is the one built into `hyperbutler.exe`, and asks Windows for permission once; the
prompt says "Windows Installer". The image goes into `sandbox-image` next to the broker in
`C:\Program Files\hyperbutler`, the only place a session boots from, and the broker checks it
against its own pin at every first start. Offline, or with a copy you already have, name the
file: `sandbox install --msi FILE` (the same hash check). The proxy is `proxy.https`, or
`HTTPS_PROXY`.

It needs the installed hyperbutler: a zip has no broker service to go next to. A development
build has no pin, so it installs nothing and boots what `HYPERBUTLER_SANDBOX_IMAGE` names.

After you upgrade hyperbutler, the next `sandbox run` offers the image of the new release if it
changed. Your sessions, in your data folder, are not touched by any of this. To remove the
image, uninstall "hyperbutler agent sandbox" in Apps ([docs/install.md](install.md#the-agent-sandbox-image)).

## A session

```powershell
hyperbutler sandbox run --name work C:\src\myapp
```

This copies the project into a new session and opens a shell in `/workspace`. Install and
start your agent there; it stays on the session's disk:

```bash
npm i -g @openai/codex
codex
```

To pass an API key from your environment, name the variable. The value travels only to
that terminal and never appears on a command line:

```powershell
hyperbutler sandbox run --name work --env OPENAI_API_KEY C:\src\myapp codex
```

Ctrl+] leaves the terminal and the session goes on; what the agent runs keeps running. It
tells you how to come back:

```powershell
hyperbutler sandbox attach work        # back to the first terminal
hyperbutler sandbox shell work         # another terminal
hyperbutler sandbox attach work sh-2   # back to that one, after Ctrl+]
hyperbutler sandbox ls
```

A terminal whose program has ended shows what it printed last and its exit code, once.

## Bringing the work out

```powershell
hyperbutler sandbox diff work          # every change, compared with your files now
hyperbutler sandbox diff work --stat   # just the list, which is no review
hyperbutler sandbox apply work --all
hyperbutler sandbox apply work --path src/app.js --path README.md
hyperbutler sandbox commits work       # the agent's commits, into branch sandbox/work
```

`apply` writes exactly the bytes `diff` read; it does not ask the session again, so you must
run `diff` first. A `diff` that was cancelled, or whose output could not be written, does not
count, and neither does `--stat`. `--all` takes only what `diff` showed whole: name a binary
file, or a change too long to show, with `--path`.

A plain `apply` writes the last `diff` that was printed to a console, so a script that runs
`diff` while you read does not change what you apply. A `diff` that went to a pager or a file is
applied by its ID, which every `diff` prints to standard error (`review 3f9a...`):

```powershell
hyperbutler sandbox diff work > changes.txt
hyperbutler sandbox apply work --review 3f9a... --all   # the whole ID
```

A terminal that Windows does not see as a console (Git Bash's window may be one) counts as a
pipe too. The ID stands for exactly what that `diff` read. hyperbutler keeps the last review of
each kind until the session stops; the ID of an older one writes nothing. You can apply a review
in parts, and the ID stays the same. If you apply from both, the first one wins for a file: the
other review's version of it is then refused, and a new `diff` shows what is left.

What the review says:

- **RISK**: a change that can run code or point a tool at a server later: a `Makefile`, a
  CI workflow, a package manifest, editor tasks, a coding agent's settings file, a new
  executable. `--all` leaves these out. Read them, then name each with `--path`.
- **CONFLICT**: you changed that file on this computer since the copy. It is not
  overwritten.
- **NOT APPLICABLE**: a name Windows could misread, a symbolic link, a file over 64 MiB, or
  anything inside `.git`. It is listed and never written.

Names and text from the session are shown escaped, so a file name cannot move the cursor,
reverse the text or pretend to be another file.

`commits` fetches into a branch and checks nothing out. The branch name is yours, no hook
of your repository runs, and git checks the objects it receives. A branch that has moved
on is an error, not an overwrite. This works when the folder you gave is the top of its
repository.

## What goes into a session

In a git repository: the tracked files and the untracked ones git does not ignore. Elsewhere:
every file. Left out, and listed when the session starts:

- files named like secrets (`.env*`, `*.pem`, `*.key`, `id_*`, `.npmrc`, `.netrc`, kubeconfigs
  and so on) and files holding a known token format or a private key;
- `.git` itself. History comes in as a bundle of the branches and tags, with a generated
  config: no reflog, stash, remotes or credentials. A key you removed in a later commit is
  still in the history a bundle carries.

`--include PATH` brings a listed file in. The check is a net, not a guarantee: read the list.

## The network

| Mode | The session can reach | Does it stop your code being sent somewhere? |
|---|---|---|
| `dev` (default) | package registries, git hosts, container registries and model providers' API hosts, by exact name, and what you add | It narrows it. Several of those hosts accept uploads from anyone |
| `locked` | only what you add | Yes, as far as the hosts you add do not accept uploads |
| `open` | what the Docker VM can reach, your LAN and VPN included | No |

```powershell
hyperbutler sandbox run --egress locked --allow api.openai.com C:\src\myapp
hyperbutler sandbox allow work pypi.org github.com:22
hyperbutler sandbox blocked work   # what it asked for and did not get
```

`--allow` takes `host`, `host:port` (a port other than 443 and 80), `*.host` (capped in how
many names it may resolve) and `lan:host` (a name that may answer with a private address).
Use the ASCII form of a name (punycode).

`*.host` allows 64 distinct names per session; repeated queries are not bounded. A wildcard on a
public suffix (`*.co.uk`, `*.github.io`) is refused. One allowed name the agent can influence opens
ports 443 and 80 to any public address it answers with, and a server with a default virtual host
does not care about the server name, so allow only names whose answers you trust.

In `dev` and `locked`:

- A name outside the list never reaches your DNS server, so a lookup cannot carry data out.
- A connection goes only to an address an allowed name just answered with. On port 443 the
  TLS server name must be that name, and a connection with no server name or an Encrypted
  ClientHello is refused. On port 80 (not in `locked`) the `Host` header must match.
- UDP other than DNS is not forwarded; QUIC falls back to TCP.
- A session never reaches your computer's own services, your LAN (unless `lan:`), another
  session or the Docker VM.

Known limits: traffic inside TLS is not seen, so a CDN that serves several sites on one name
(domain fronting) and DNS over HTTPS to an allowed host cannot be told apart; on port 80 only
the first request of a connection is checked; a port you name is checked by address only.

## Browsers

The image has what Chromium needs to run headless (no GPU drivers: it draws, WebGL included,
in software), with Latin, CJK and emoji fonts. The browser itself is the agent's to install,
as on any machine. For Playwright:

```powershell
hyperbutler sandbox run --name web --allow cdn.playwright.dev --allow storage.googleapis.com C:\src\myapp
# in the session:
npx playwright install chromium
```

`storage.googleapis.com` is where Chrome for Testing is served from, and it is Google Cloud
Storage: anyone can make a bucket there that accepts uploads, so it is not in `dev` by
default. Allow it for the install, or install in `--egress open`, and decide whether the
session keeps it.

Chromium puts a random Encrypted ClientHello in every connection, and `dev` and `locked`
refuse that as they refuse a real one. The image turns it off by policy for Google Chrome,
Chrome for Testing and Debian's chromium:

| Browser in the session | In `dev` and `locked` |
|---|---|
| Playwright, `channel: "chromium"` or `"chrome"` | works |
| Playwright's default headless browser (the headless shell, which reads no policy) | refused, `ech` in `sandbox blocked`: launch with `channel: "chromium"` |
| Firefox | not in the image (it needs GTK and FFmpeg's libraries) |

```js
const browser = await chromium.launch({ channel: 'chromium' });
```

Measured with Playwright 1.65 and Chrome for Testing 158 against github.com.

## Ending a session

```powershell
hyperbutler sandbox stop work     # a named session keeps its disk; start it again later
hyperbutler sandbox start work
hyperbutler sandbox rm work       # disk and record gone
```

A session without `--name` is deleted when you stop it. Both that and `rm` refuse while there
are changes nobody applied; `--discard` overrides that.

`hyperbutler uninstall` removes every session too; `--keep-data` keeps their disks and records.
Moving the data folder (`config set data`) is refused while a session's disk is in it.

At most four sessions exist at once, stopped ones included, and the broker refuses a start
that would take your running VMs past 75% of physical memory. Each session takes 2 GiB by
default (`--memory`) and its disk grows as it is used, up to 64 GiB.

## What the session can do to you

The agent runs as an ordinary user in its own VM, with its own kernel, and sees none of your disk. What crosses back is what you apply,
what you fetch and what it prints on your terminal. Its output reaches your terminal raw, as
over ssh, so a hostile program can use whatever your terminal emulator offers to programs it
runs. Windows Terminal, for example, lets a program set the clipboard: be careful what you paste
after leaving a session you do not trust.

Files you `--include`, variables you `--env` and everything in the project are the agent's to
read, and with an open network, to send.
