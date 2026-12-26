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
answer (a script, redirected input), and with `run --detach`, they print the command and fail.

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

The agent can read a key that it gets this way. For an Anthropic key there is a better way:
[an API key that stays on your computer](#an-api-key-that-stays-on-your-computer).

Ctrl+] leaves the terminal and the session goes on; what the agent runs keeps running. It
tells you how to come back:

```powershell
hyperbutler sandbox attach work        # back to the first terminal
hyperbutler sandbox shell work         # another terminal
hyperbutler sandbox attach work sh-2   # back to that one, after Ctrl+]
hyperbutler sandbox ls
```

A terminal whose program has ended shows what it printed last and its exit code, once.

## An API key that stays on your computer

> **New in v0.5.0.** v0.4.0 does not have this. It is for Anthropic API keys, and was tried with
> Claude Code. Use `--env` for other providers.

Store the key once. hyperbutler asks for it without showing it:

```powershell
hyperbutler sandbox credential add work --provider anthropic
hyperbutler sandbox run --name fix --credential work C:\src\myapp
```

In the session, start the agent as usual:

```bash
npm i -g @anthropic-ai/claude-code
claude
```

The key never enters the session. In there, `ANTHROPIC_AUTH_TOKEN` has a placeholder and
`ANTHROPIC_BASE_URL` leads to hyperbutler on your computer, which adds the key and passes the request
on to `api.anthropic.com`. It serves only messages, token counts and the list of models. The session
cannot connect to that host itself, so a request with somebody else's key does not go there
directly. A tool that reads only `ANTHROPIC_API_KEY` needs
`export ANTHROPIC_API_KEY=$ANTHROPIC_AUTH_TOKEN` first.

- **Make a key only for this, in a workspace of its own with a spending limit**
  ([Anthropic's limits](https://platform.claude.com/docs/en/api/rate-limits)). hyperbutler counts
  requests, not money: a session may make 1000 model requests each time it starts, and one
  that does not reach Anthropic counts too. `--credential-requests N` changes the number, and `0` is
  no limit.
- `--credential` also works with `run --detach`, and with `start` for a session that is stopped. A
  session keeps its credential: `start` attaches it again and says so. `start --no-credential` leaves
  it out.
- It needs the network mode `dev` or `locked`. In `locked`, nothing else has to be allowed for it.
- `hyperbutler sandbox credential ls` shows what is stored and which sessions use it, and never the
  key. `credential rm work` works at once, also for a session that runs. `credential add work
  --replace` stores another key under the name.
- A key that belongs to the whole organization needs `--workspace ID`.
- Requests go through your proxy: the one of a policy, else `proxy.https`, else `HTTPS_PROXY` where
  you ran the command. Certificates are checked against those of Windows and `ca.extraFile`. A
  company proxy that opens TLS sees the key, as it does for every program on the PC.
- `sandbox record` shows how often the key was used and what was refused, and `sandbox blocked` shows
  refused paths.

The key is in Windows Credential Manager. Other programs that run as you can read it there, which is
no worse than a key in a variable or a file. `hyperbutler uninstall` removes it, unless you give
`--keep-data`. Over SSH there is no credential store, so use a desktop session.

**What a hostile program in the session can still do:**

- use the key while the session runs, up to the limits, and that can be spent within minutes. Stop a
  session that is only waiting for you;
- send your project to Anthropic, under your account. Every cloud agent does that;
- send data out through Anthropic, in the `locked` mode too: a request can name a web address, an
  image or an MCP server that Anthropic then calls. An organization can turn off web fetch, and
  images and PDFs by URL, in its settings there;
- reach Anthropic with another key, if a host that the session may reach passes requests on to it, such
  as a proxy service. What is inside TLS is not seen.

It cannot learn the key, use it after the session has ended, or use it for another host or another
account.

## Handing over a task

> **New in v0.5.0.** v0.4.0 does not have this section, `--json` or `apply --review`.

`run --detach` gives the session one command to work on and returns. The task goes on when you
close the window, and you review its result later:

```powershell
hyperbutler sandbox run --detach --name fix --env OPENAI_API_KEY C:\src\myapp npx -y "@openai/codex" exec "fix the failing test"
hyperbutler sandbox task ls                   # every task and how it stands
hyperbutler sandbox task logs --follow fix    # Ctrl+C leaves; the task goes on
hyperbutler sandbox task wait fix             # returns when it has ended
hyperbutler sandbox diff fix                  # then read what it did
```

The image has Node.js and Python but no agent, so `npx` fetches one here. You can also install it in
a session first and start the task there:

```powershell
hyperbutler sandbox run --name work C:\src\myapp       # npm i -g @openai/codex, then exit
hyperbutler sandbox task start --env OPENAI_API_KEY work codex exec "fix the failing test"
```

`run --detach` and `task start` print the task's name, such as `fix/1`, to standard output, and
everything else to standard error. `fix` alone means the session's newest task. A session runs one
task at a time, and `run --detach` always keeps its session, also without `--name`. Flags go before
the folder or the session's name; what follows is the command's. Nobody is there to answer, so a
program that asks a question gets an empty input and no terminal to ask on: use your agent's
non-interactive mode. A long prompt belongs in a file of the project, since a command takes at most
64 KiB.

**Secrets.** Use `--credential` for an Anthropic key ([how](#an-api-key-that-stays-on-your-computer)).
Pass any other one with `--env NAME`, never in the command. hyperbutler stores the command and
the names of the variables with the task, but not their values. It removes from the command what
looks like a secret, which is a net and not a guarantee. The output is stored as it was printed, in
your private data folder, so a key that the agent prints is in it. `sandbox rm` deletes all of it.

**The time limit.** A task may run for 4 hours; `--time-limit` takes `1m` to `168h`, or `0` for no
limit. When it passes, hyperbutler cuts the session's network and then ends its VM, with any other
terminal that you have open in it. That needs nothing from the agent. The work stays on the
session's disk: `sandbox start fix`, then `sandbox diff fix`. Time that the PC sleeps does not
count.

**Sleep.** While a task with a limit runs, the PC does not go to sleep by itself. `--allow-sleep`
lets it, and so does `--time-limit 0`. Closing the lid still puts it to sleep, and on battery
Windows may do so too. The task then pauses, and goes on afterwards.

What ends a task, as `task ls` shows it:

| State | What happened | Your next step |
|---|---|---|
| `exited 0` | the program ended by itself with this code. The session stays up | `diff` |
| `exited, code unknown` | nothing of it runs, and its code was lost. If the command may never have run, a line below the table says so (`detail` with `--json`) | `task logs`, `diff` |
| `stopped` | `task stop`. The session stays up | `diff` |
| `time-limit` | the limit passed and the VM is gone | `start`, then `diff` |
| `interrupted (session-stopped)` | `sandbox stop` | `start`, then `diff` |
| `interrupted (windows-session-ended)` | you signed out, or Windows restarted | the same |
| `interrupted (manager-ended)` | an upgrade of hyperbutler, or its sandbox process ended | the same |
| `interrupted (vm-ended)` | the VM ended | the same |
| `interrupted (unreachable)` | the session did not answer for two minutes, so its VM was ended | the same |
| `interrupted (terminal-lost)` | the session lost track of the program, and it was ended. If that was not possible for two minutes, the VM was | `diff`, after `start` if the session has stopped |
| `not-started` | the session did not take the command; the reason is with it | `task start`, or `rm` |

"The work stays" means what had reached the session's disk. A VM that ends without a shutdown,
because it hung or its sandbox process was killed, can lose what was written in the last half
minute, as after a power cut: a new file can then be empty. The time that such a task ran can be
up to a minute short.

The VM of a session that froze is ended about three minutes later at the latest. A session that is
only slow is left alone, as long as it answers within two minutes. Time that the PC sleeps does not
count here either.

Closing the window, or the program that started the task, does not end it. A task is never started
again by itself: that could cost money, or do things twice. A program that the task leaves running in
the background is no longer part of it, so neither the limit nor `task stop` ends that one; `sandbox
stop` does. If hyperbutler says that it runs inside another program's job object, that program's
end could end your task. Do what the message says, or accept it with `--accept-job-bound`, as in a
CI job that waits for the task anyway.

`task stop` asks the session to end the program. If it does not end, the command returns 1, and
`sandbox stop` ends the whole session. While a `sandbox stop` is at work, a program that has ended
can still show as `running`, with a line that says so; `task stop` then returns 0. A finished task
keeps its session's VM and memory until you stop the session, because a stopped one cannot be
reviewed.

### In a script

Every command but the terminals, `install` and `task logs` takes `--json` ([the
fields](research/settings.md#--json-req-ux-008)), and asks nothing then. The task commands never do.
Standard output has one document, and errors are text on standard error.

| Exit code | Meaning |
|---|---|
| 0 | done; for `task wait`, every task ended by itself with code 0 |
| 1 | hyperbutler could not do it, or does not know whether it did |
| 2 | wrong arguments |
| 3 | `task wait --timeout` passed and a task still runs |
| 4 | `task wait`: a task ended in any other way. `run --detach`, `task start`: the session did not take the command |

```powershell
$task = hyperbutler sandbox run --detach --time-limit 2h --env OPENAI_API_KEY C:\src\myapp sh ./agent.sh
if ($LASTEXITCODE -ne 0) { throw "the task did not start" }
$session = $task.Split('/')[0]

hyperbutler sandbox task wait $task
$ended = $LASTEXITCODE
hyperbutler sandbox task logs --tail 20 $task
Write-Host "$task has ended (code $ended). Read it: hyperbutler sandbox diff $session"
```

The script stops there on purpose. **Never let a script apply because the exit code is 0.** The code
and the output are what the program in the session says about itself, and a program that was tricked
says 0 too. Read the `diff`, then `apply`.

`task logs` prints what is kept, the newest 12 to 16 MiB, without the control sequences that a
terminal would act on. `--raw` prints the bytes as they came: do not send those to a terminal if
you do not trust the session.

### What a task did

```powershell
hyperbutler sandbox record fix            # the newest task of the session; fix/1 names one
cmd /c "hyperbutler sandbox record fix --json > fix.json"
```

The record has two parts. **Seen by this computer**: the command, how long it ran, every name
that the session looked up, connected to or was refused, and what you did afterwards: each `apply`
with the files it wrote and their SHA-256, each fetched commit, each `allow`. **Claimed by the
session**: the exit code and the files that it says it changed. A tricked or hostile program can
make up the second part, but not the first.

- In the `open` mode nothing is checked, so the record cannot say what the session reached.
- A name in the list was let through. Whether a server answered, and what was sent, is not known.
- For each `--credential` it has the requests by path and by kind of answer, the bytes, and what was
  refused, while the task ran and since the session was started. It never has what was in a request.
- If a terminal was open too, or an earlier task ran in the session, the traffic may be theirs.
  The record says so.
- It does not list the commands that the agent ran: only the session could say that.
- A task's record goes when its session is removed, and only the newest 10 tasks are kept. Save
  the JSON if you need it for longer.

### From an AI client

`hyperbutler mcp --allow-write --allow-sandbox=C:\src\myapp` lets an MCP client hand work over in
the same way, from the folders and with the network that you choose ([docs/mcp.md](mcp.md#handing-work-to-an-agent-sandbox)).
It cannot apply the result. `sandbox ls` shows `mcp` as the origin of such a session, and `apply` and
`commits` ask you at a console, once more, before they bring its work into the project.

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

Since v0.5.0, a plain `apply` writes the last `diff` that was printed to a console, so a script
that runs `diff` while you read does not change what you apply. If two consoles run `diff` at
once, the one that read the session first may be told to run it again. A `diff` that went to a
pager or a file is applied by its ID, which every `diff` prints to standard error (`review
3f9a...`):

```powershell
hyperbutler sandbox diff work > changes.txt
hyperbutler sandbox apply work --review 3f9a... --all   # the whole ID
```

A terminal that Windows does not see as a console (Git Bash's window may be one) counts as a
pipe too. The ID stands for exactly what that `diff` read. hyperbutler keeps the last review of
each kind until the session stops; the ID of an older one writes nothing. You can apply a review
in parts, and the ID stays the same. If you apply from both, the first one wins for a file: the
other review's version of it is then refused, and a new `diff` shows what is left.

For a program, or an agent that reads the changes for you, `diff --json` prints one document with
every change and, at its end, the ID. It never changes what your own plain `apply` writes, also if
you run it in a console. `apply --json` takes only a review that is named:

```powershell
cmd /c "hyperbutler sandbox diff work --json > changes.json"
hyperbutler sandbox apply work --review 3f9a... --path src/app.js --json
```

`cmd` saves the document as it is, in UTF-8. The `>` of Windows PowerShell would save it as UTF-16,
which many programs do not read as JSON.

If a change could not be applied, the exit code is 1 and the document still says what became of
each. An ID proves that the changes were read out, not that anybody judged them: what is said
[above](#in-a-script) about scripts that apply holds here too.

What the review says:

- **RISK**: a change that can run code or point a tool at a server later: a `Makefile`, a
  CI workflow, a package manifest, editor tasks, a coding agent's settings file, a new
  executable. `--all` leaves these out. Read them, then name each with `--path`.
- **CONFLICT**: you changed that file on this computer since the copy. It is not
  overwritten.
- **NOT APPLICABLE**: a name Windows could misread, a symbolic link, a file over 64 MiB, or
  anything inside `.git`. It is listed and never written.

A new name that differs only in letter case (`readme.md` to `README.md`) is a deletion and an
addition in the session and one file for Windows. `diff` lists both and `apply --all` takes
neither. Rename the file here yourself, and the next `diff` no longer lists the change.

**In v0.2.0 to v0.4.0-rc.3** `diff` lists only the deletion of such a file, and `apply` then
deletes it here. If `diff` shows a file as deleted that the agent only renamed, leave it out:
apply the others by name with `--path`. If it was applied already, the session still has the
file: run `diff` and `apply` again before you remove the session.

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

A session without `--name` is deleted when you stop it, unless `run --detach` made it. Both that
and `rm` refuse while there are changes nobody applied or a task runs; `--discard` overrides that.

`hyperbutler uninstall` removes every session and stored credential too; `--keep-data` keeps them.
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
read, and with an open network, to send. A key that you attach with `--credential` is not: the agent
can use it while the session runs, and never sees it.

Sessions run without administrator rights on your side too, also from an administrator's terminal
(unless UAC is off): a project that only an administrator can open cannot be copied in, and `apply`
cannot write there.
