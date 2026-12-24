# 0014. Unattended agent tasks

- Status: accepted
- Date: 2026-12-22
- Requirements: REQ-SBX-011 to REQ-SBX-017 (below), REQ-SBX-002, REQ-SBX-008,
  REQ-UX-005, REQ-UX-008, REQ-UX-012, REQ-PWR-003

## Context

The agent sandbox (ADR 0009) assumes a person at a terminal. The next step is delegation: a
person hands an agent a task, walks away, and later gets a result to review. A script, or an AI
client over MCP, should be able to do the same. Everything stays local, with no account and no
telemetry.

Handing work over makes the review matter more, not less. In a survey of 203 developers (not a
random sample), 64% often approved at least one kind of agent action without looking closely
([arXiv 2611.10058](https://arxiv.org/html/2611.10058v1), section 4.3). So the sandbox must hold
without anybody watching, and what reaches the project must still be what a person read.

**A correction to ADR 0009.** Its Consequences say that Docker Desktop does not offer a local VM
sandbox for free. That is out of date: Docker's price list says "Local sandboxes on your laptop
are free" (<https://www.docker.com/pricing/>, read 2026-12-22), and its quick start asks for a
Docker sign-in first (<https://docs.docker.com/ai/sandboxes/get-started/>, same day). A free VM
sandbox alone is no longer a reason to install hyperbutler. Being open source and needing no
account still are.

What must stay true:

- The project folder changes only through a reviewed `apply` (REQ-SBX-002).
- An AI client cannot silently approve the changes of an agent it started.
- The broker stays the only HCS caller, and the guest is hostile.

What the code does today (read on 2026-12-22, not run):

- **A terminal outlives its connection.** `sbxd` keeps the last 64 KiB of its output and the
  exit code for the next viewer. It accepts any new terminal ID, while the manager lets a user
  attach only to `main` and `sh-N`. So the manager can own a terminal named `task-N` that no
  user can take over. The newest viewer wins, so this matters.
- **The session manager outlives the CLI** and does not exit while a session runs. No session VM
  outlives the manager: the broker ends the VMs of a closed connection.
- **Nothing in the guest protocol stops one terminal's program.** Only the whole VM can be shut
  down. The guest image is pinned by hash and ships as its own 270 MB MSI, so adding a message
  costs every user a download.
- **`sbxd` runs as the agent's own user.** The agent can kill it or imitate it. Exit code,
  output and change list are the guest's claims.
- **A review can be replaced behind the user's back.** `stop` and `rm` read the changes through
  the same function as `diff`, and that function stores what it read as the review. After a
  refused `stop`, `apply --path FILE` writes bytes that no `diff` showed. That is a bug in 0.4
  and is fixed there, ahead of this work. A second `diff` replaces the review too, also one with
  `--stat` or one that a script runs into a file. An agent that keeps editing unattended makes
  this likely.
- **A VM can outlive its handle.** All sessions share one broker connection. While the broker
  does not answer, the manager sends it no stop request, and closing one session's handle leaves
  the connection, and so the VM, to the other sessions. The session's network, in contrast, runs
  inside the manager.
- **The manager does not notice a sign-out.** Only the engine watches for it (ADR 0010).
- **An MSI upgrade stops the engine, not the manager,** so an old manager can meet a new CLI.

## Options

### Who keeps a task's output

1. **The manager is the task's only viewer** and records on the host. It needs no guest change.
   Stopping a program needs a helper process in the guest, and standard output and standard
   error arrive merged.
2. **A new guest message for jobs without a terminal.** It gives a clean stop and separate
   streams. It also needs a new image, and the host must still assume the message is ignored.
3. **`nohup` in the guest and a log file on the session disk.** It works by hand today. The exit
   code, the limit and the log are then entirely the agent's.

### Tasks at once in one session

1. **One.** The review covers the whole workspace, and so do the network rules, so the result
   and the network record belong to one task.
2. **Several** (the guest has room for eight terminals). Nobody could say which task made a
   change or a connection. For parallel work, sessions already exist.

### When the time limit passes

1. **Ask the guest to stop the program.** The rest of the session lives on, but a hostile guest
   only has to answer "done".
2. **End the VM.** This needs nothing from the guest, only the broker, and the disk stays. Other
   terminals of the session end too, and `diff` needs a `start` first.

### What `task wait` returns

1. **The task's own exit code,** as `sandbox run` and `shell` do. It collides with hyperbutler's
   own codes 1 and 2, and does not work for several tasks.
2. **A small fixed set,** with the task's code in the JSON.

### Which flag MCP needs

1. **`--allow-write` alone.** Every client already configured with it could suddenly copy any
   folder into a VM that has a network.
2. **`--allow-sandbox=DIR` alone.** This is the least authority. It breaks the one rule that
   docs/mcp.md gives: read-only unless `--allow-write`.
3. **Both.**

### Credentials

1. **The key in the VM** (`--env`, today). It works with every tool. The agent can read, print
   and send it.
2. **TLS interception** with a CA per session, as ADR 0009 sketched. It also covers git and
   registries. The guest's root is read-only, so without a new image the CA reaches only tools
   that read a variable for it. The host gains a CA key and a TLS server that faces the guest.
3. **A plain HTTP endpoint inside the session's own network stack.** It drops whatever key the
   guest sends, adds the real one and calls one fixed host over TLS. It needs no CA and no image
   change. It works only for tools whose API base URL can be set.

## Decision

The manager records (option 1), one task per session (option 1), the limit ends the VM (option
2), fixed exit codes (option 2), both MCP flags (option 3), and the HTTP endpoint for
credentials (option 3), under an ADR of its own.

The work is in five phases, in this order. Each ships alone, and none changes the broker or the
guest image.

### Phase 1: background tasks

#### Before the tasks: which review `apply` writes

The 0.4 fix makes `diff` the only command that stores a review. Phase 1 starts with the rest, as
a commit of its own:

- `diff --stat` stores nothing. `apply` after it writes the last `diff` that showed the changes,
  or refuses. docs/sandbox.md says today that `--path` works after `--stat`, so it changes too.
- Every other `diff` gives its review an ID, a hash over the paths, kinds, refusals and content
  hashes, all computed on the host. It also covers the rest that decides what `apply` does: each
  change's risk, the file it was compared with at the copy, and whether the diff showed it whole.
  Two reviews with one ID are then the same to apply. `diff` prints the ID to standard error.
  `apply --review ID`, with `--all` or `--path` as always, writes from that review, or nothing if
  it has been replaced. It is a new request, not a field of the old one, because an older manager
  would ignore the field and write what it holds.
- A plain `apply` writes only the last review that was printed to a console. A `diff` whose
  output goes to a pipe or a file never replaces that one, and its own review can be applied only
  by ID. The manager keeps the newest of each kind. Somebody who reads through a pager applies by
  ID. The refusal of a plain `apply` does not name that ID: the newest piped `diff` may not be the
  one this person read.
- With two consoles, the `diff` that was read first can be the last to finish printing. It then
  fails and asks for a new `diff`, unless both showed the same. If it took the other's place, the
  person who read the newer one would apply what they have not seen.
- An `apply` leaves both reviews and their IDs as they are, so a review can be applied in parts. A
  change whose file an `apply` has written since is never written again: the same version counts
  as done, and another version is refused until a new `diff`, even if the project's file is back
  at what both were compared with.

The tests come first and fail today: a `diff` in a console, an edit in the guest, then `diff
--stat` or a `diff` into a pipe. `apply --path` and `apply --all` must write the bytes of the
first `diff`.

#### Commands

```text
hyperbutler sandbox run --detach [--time-limit D] [--allow-sleep] [--accept-job-bound] [--json] [run's flags] DIR COMMAND [ARG...]
hyperbutler sandbox task start [--env VAR]... [--time-limit D] [--allow-sleep] [--accept-job-bound] [--json] NAME COMMAND [ARG...]
hyperbutler sandbox task ls [NAME] [--json]
hyperbutler sandbox task logs [--follow] [--tail N] [--raw] REF
hyperbutler sandbox task wait [--timeout D] [--json] REF...
hyperbutler sandbox task stop [--json] REF
```

- `REF` is `NAME`, the session's newest task, or `NAME/N`. A session name cannot hold a `/`.
  Task numbers start at 1 and are never reused in a session.
- `run --detach` (`-d`) copies the project and starts the command in one request, so a CLI that
  dies in between does not leave a session with nothing in it. The session is always kept, with
  or without `--name`: work that nobody watches must not be deleted by a `stop`.
- `task start` needs a running session and refuses while another task runs in it. People can
  still open a `sandbox shell` next to a task.
- `--time-limit` is a Go duration from `1m` to `168h`, or `0` for none. The default is `4h`: a
  forgotten task holds 2 GiB of memory and may be spending money.
- `run` and `start` return when the session has taken the command. They wait up to one more
  second and say so on standard error if the task has already ended, which shows a mistyped
  command at once. That message does not change the exit code. Standard output is the reference
  alone (`fix/1`), also with code 4. Everything else goes to standard error.
- `task wait NAME` waits for the task that is the newest when it starts. If the manager is told to
  end meanwhile, `wait` reads the end that it saved, and does not start a new manager in the middle
  of an upgrade. `logs --follow` returns 1 then.
- `logs` prints what is kept, with terminal control sequences removed and other control and
  bidirectional characters replaced. `--raw` gives the recorded bytes. Ctrl+C in `logs --follow`
  or `wait` ends only that command.
- `task stop` ends the program and keeps the session, so the changes can be read. `sandbox stop`
  ends the session and the task with it. `sandbox rm` refuses while a task runs, unless
  `--discard` is given. So does the `stop` of an unnamed session, because it deletes the session.
- None of these commands asks a question. A missing image is an error that names `sandbox
  install`, even in a console, where a plain `run` offers the download.
- `sandbox ls` shows each session's newest task. `sandbox attach` to a session that has only a
  task names `task logs`.

#### Exit codes

| Code | Meaning |
|---|---|
| 0 | done; for `wait`, every task ended by itself with code 0 |
| 1 | hyperbutler could not do it, or does not know whether it did; for `task stop`, the program may still run |
| 2 | wrong arguments |
| 3 | `wait --timeout` passed and a task still runs |
| 4 | for `wait`, at least one task ended in any other way; for `run` and `start`, the session did not take the command |

Code 3 wins over 4. `task stop` on a task that has ended is 0. How soon a task ends does not
change what `run` and `start` return: a script would otherwise get 4 or 0 for the same failing
command, depending on how warm the session is. `task wait` tells how it ended.

#### JSON

The rules are those of REQ-UX-008: one object, `"schema": 1`, fields only added, names pinned by
`schema_test.go`, documented in docs/research/settings.md. The types live in `internal/schema`,
apart from the manager's pipe messages, which may change. Lists are never null. Errors stay text
on standard error with a non-zero code, as for the existing commands. If `run` or `start`
returns 4, the document is still printed.

```json
{
  "schema": 1,
  "task": {
    "session": "fix", "task": 1, "state": "exited", "exitCode": 0,
    "command": ["codex", "exec", "fix the failing test"], "envNames": ["OPENAI_API_KEY"],
    "started": "2026-12-22T05:32:10Z", "ended": "2026-12-22T05:46:12Z",
    "ranSeconds": 842, "limitSeconds": 14400,
    "outputBytes": 48211, "outputDropped": 0, "outputGap": false
  }
}
```

| `state` | Meaning |
|---|---|
| `running` | |
| `exited` | the program ended by itself; the only state with `exitCode` (128+n after signal n; -1 if nobody knows it, because the wrapper below was killed or its answer was lost; `detail` says so if the command may never have run) |
| `stopped` | `task stop` |
| `time-limit` | the limit passed and the VM is gone |
| `interrupted` | something under it ended; `reason` is `session-stopped`, `vm-ended`, `manager-ended`, `windows-session-ended`, `terminal-lost` or `unreachable` |
| `not-started` | the session did not take the command; `detail` has its words, escaped |

- `task start` and `task stop` print `{schema, task}`, `task ls` prints `{schema, tasks}`, and
  `task wait` prints `{schema, timedOut, tasks}` in the order asked.
- `run --detach` prints `{schema, session, files, bytes, skipped, task}`. `session` has `name`,
  `dir`, `running`, `kept`, `mode`, `memoryMB` and `created`. Each entry of `skipped` has `path`
  and `reason`.
- `command` has gone through the redaction of `hyperbutler diagnose`, argument by argument, and
  the argument after a flag that names a secret is left out whole. So are the password in
  `-u USER:PASSWORD` and the value of `--key` if it looks like a key.
- `ended` is absent while the task runs, and when nobody saw the end. `outputBytes` counts all
  output, `outputDropped` what is no longer kept or could not be written. `outputGap` says that
  output may be missing or repeated where the manager had to connect again, or at the start, if the
  program printed 64 KiB before the guest showed its terminal.
- `exitCode` is what the session says. The docs tell scripts never to apply because it is 0.

#### In the guest, with today's protocol

The manager starts a terminal with ID `task-N`, 200 by 50, and this program:

```sh
/bin/sh -c 'stty -opost -echo 2>/dev/null; printf .; setsid -w -- "$@" </dev/null; exit $?' hyperbutler-task COMMAND ARG...
```

- The one byte that the wrapper prints first tells the manager that the session took the command.
  It is not recorded. If neither it nor an error comes within 30 s, `run` and `start` return 1,
  and the task stays `running` until the manager knows more. A session that takes no connection
  for 30 s was sent nothing, so that is `not-started`.
- A program that asks a question should fail, not wait for nobody. Standard input is empty, and
  `setsid` leaves the program without a controlling terminal, so opening `/dev/tty` fails. An
  empty input alone is not enough: `ssh` asks about an unknown host key on `/dev/tty`, and would
  sit there until the limit. `setsid` is in the image, in the package that `setpriv` comes from.
  A program that opens the terminal by its device name can still wait.
- Standard output is still a terminal, with standard error merged into it. A pipe through `cat`
  was rejected: a server left in the background would keep the task from ending.
- The environment adds `TERM=dumb`, `NO_COLOR=1`, `PAGER=cat`, `GIT_PAGER=cat`,
  `GIT_TERMINAL_PROMPT=0` and, last, `HYPERBUTLER_TASK` with 128 random bits. `CI` is not set: it
  changes what builds and tests do. At most 252 arguments and 58 variables of the user's fit, and
  the whole request must fit in 64 KiB. A long prompt belongs in a file.
- **Stop.** A second terminal, `stop-N`, runs a fixed script as the same user. It finds the
  processes whose environment holds that value, and their sessions. It sends TERM, then KILL
  after 5 s, and reports whether it found any. A process that cleared its environment and left
  the session escapes this. If the task's terminal has not ended after 15 s, `task stop` returns
  1 and names `sandbox stop`.
- **An end during a `sandbox stop`.** A program that ends while its VM is being ended may have
  ended because of that, so the task stays `running` until the VM is gone or the stop has failed.
  `detail` says meanwhile that the program has ended, and `task stop` returns 0. If the VM stays,
  the task ends as if nobody had asked for the stop, with its exit code.
- The manager follows `stop-N` to its exit code, connecting again as for a task. `sbxd`
  keeps a finished terminal until somebody attaches to get that code, and holds eight at most. If
  the user has all eight open, `task start` and `task stop` fail and say so, and `task stop` names
  `sandbox stop`.
- **Limit.** The manager first cuts the session's network. That needs neither the guest nor the
  broker, and from then on the program can send nothing and start no paid request. Then it asks
  the guest to shut down, waits 20 s, and terminates the VM through its own VM handle. It does not
  wait for the session's lock, which a review may hold for ten minutes. The disk, the record and
  the session stay. `sandbox start`, then `diff`, shows the work. An end of the program that the
  manager saw before the limit passed wins, also while a `sandbox stop` keeps it from being
  recorded: the VM is not ended for the limit, and `ranSeconds` stops at that end.
- **Limit without a broker.** Only the broker can end a VM. While it does not answer, the manager
  asks again every second and keeps the VM's handle; today it lets go of it after one failed
  try. Until the VM is gone the task stays `running`, and `detail` says that the limit passed and
  the network is cut. `sandbox stop` asks for 90 s, then fails and keeps the handle too. The task
  then goes on as if nobody had asked, and ends of whatever ends it later. Closing
  the shared connection instead was rejected. It would end every session of the user, and end none
  sooner: the broker frees a closed connection's VMs under the same per-user lock that the stuck
  call holds.
- The limit counts seconds the PC was awake. The manager looks at the clock once a second. If more
  than 5 s passed since the last look, the PC slept, and that counts as one second. A night of
  sleep does not use up a limit. In Modern Standby, Windows lets programs run for a moment again
  and again, and each time costs a second or a little more: about 16 minutes for eight hours with
  a wake every 30 s.

#### Recording

- One goroutine per task reads the output into a queue of at most 8 MiB and does nothing slower,
  because `sbxd` drops a viewer that is stuck for 5 s. Another one writes the queue to disk. A
  virus scanner that holds the file for some seconds then costs nothing, or, if the queue fills
  up, output that is counted as dropped.
- If the connection breaks while the VM runs, the manager attaches again, after 1 s and then at
  growing intervals up to 30 s. The guest sends what it kept, up to 64 KiB, as the first frame.
  - A shorter frame is everything the task ever printed, so the manager skips as many bytes as it
    had already received. Nothing is lost or repeated.
  - A full frame does not say how much came before it. The manager skips the longest end of the
    log that starts the frame, and always sets `outputGap`: with output that repeats, such as a
    progress line, an overlap proves nothing.
- The guest may no longer know the terminal. Either `sbxd` was killed, or the task ended and the
  exit code was lost: `sbxd` forgets a finished terminal even if sending the code failed. The VM
  stays, with the user's other terminals. The manager runs the stop script. If it found nothing,
  the task is `exited` with code -1. If it ended something, in this run or an earlier one, the
  task is `interrupted`, with `terminal-lost`. If the script cannot run or something survives it,
  the manager tries again, but not while a `sandbox stop` is at work. A run for `task stop` counts
  as well: if it left nothing, the task is `stopped`. Two awake minutes after the guest said that
  it does not know the terminal, the manager ends the VM as for the limit. That is `terminal-lost`
  too: the guest answered, so `unreachable` would be false.
  - The connection can break before the session said anything, and the script then finds nothing.
    The request may not have arrived, or a short command has run and its answer was lost. This is
    `exited` with -1 and a `detail`, and `run` and `start` return 1. It is not `not-started`: that
    invites a second run, which costs money.
- If the guest does not answer for two awake minutes in a row (`unreachable`), the manager ends the
  VM as for the limit. A sleep starts the two minutes again, or the short wakes of one night in
  Modern Standby would add up to them.
- A guest that hangs can leave the connection open. While a task prints nothing, the manager
  therefore asks every 30 s for a terminal that does not exist. A refusal is an answer, and the two
  minutes run from the first question without one. The first question comes at most a minute after
  the last output, so the network of a guest that froze is cut, and the end of its VM begun, within
  about three minutes. An earlier version that asked once a minute took 4m05s in a real VM.
- A late answer is an answer. A guest that is short of memory can take long, so a question, the
  request to attach again and the stop script stay open for the two minutes. The manager still
  asks the next question after 30 s, in case the connection of the last one is dead.
- A full host disk does not stop the task. What could not be written counts as dropped.
- When the task has ended, the manager waits until the queue is on disk. If its own time is up
  first, at a sign-out for example, it goes on for up to 2 s, as long as no write fails. Only what
  the disk did not take by then counts as dropped.

#### State on disk

In the private `sandbox` folder, next to the session's record:

| File | Content |
|---|---|
| `NAME.task-N.task` | the task's JSON record: variable names, never values, and the command as redacted above. Written to a temporary file and renamed. Saved as `running` before the command is sent, then once a minute |
| `NAME.task-N.facts` | since phase 3, what the task did (below), at most 16 MiB. Saved with the record, and after each `apply`, `commits` and `allow` |
| `NAME.task-N.out-K` | output, in 4 MiB segments; the newest four are kept |

- The files are flat, and none ends in `.json`. The store reads every `.json` file there as a
  session record, and one it cannot read stops the clean-up of leftover disks. `uninstall`
  removes plain files only, so it needs no change.
- A virus scanner or a reader can hold the old record open, and Windows then refuses the rename.
  The manager tries again for 5 s. If the record of a task's end still cannot be saved, it tries
  again every minute for as long as it runs.
- An output segment that is too old but held open is deleted at a later write, at the end of the
  recording, or when the next manager opens the output. File names are compared without regard to
  case, as Windows does.
- The redaction is a net, not a guarantee. It knows the published prefixes of common keys, those
  of the large model providers too. The docs say to pass a secret with `--env` and never in the
  command, which stays on disk as long as the task.
- The newest 10 ended tasks of a session are kept, so a session's tasks take at most about 180
  MiB, and with phase 3's file at its bound about 340 MiB.
- `rm` deletes the task files before the session's record (REQ-SBX-008). At its start the
  manager deletes task files whose session is gone, unless some session record could not be
  read.
- The record is parsed strictly, at most 1 MiB, and fuzzed. A broken one is logged and skipped,
  and does not count as an unreadable session.

#### Manager protocol

- There are seven new requests: `task-run`, `task-start`, `task-ls`, `task-get`, `task-output`,
  `task-stop` and `quit-if-idle`. They are not new fields on old requests, because an old manager
  ignores a field it does not know: it would create the session and never start the task.
- `task-get` and `task-output` can wait, for at most 25 s, and the client asks again. The
  manager does not notice a client that left, so an unbounded wait would keep it alive.
  `task-output` returns at most 256 KiB, from an offset.
- `ping` now answers with a protocol number, and its connection takes one more request, so the
  manager cannot end between the two. A new CLI that gets no number, or a lower one, has met an
  older manager. It sends `quit-if-idle`. The manager decides that under its own lock: it agrees
  only if no session runs or is starting and no other client is connected, and takes no new
  request after that. If it refuses, the CLI goes on with it for the requests that it knows, or
  nobody could stop its sessions. A request that it does not know fails, and the error names the
  sessions to stop first. The error text of an old manager cannot serve to recognize it: for a
  new name, it says "no such session".
- The 0.4 manager knows only `ls` and an unconditional `quit`. For it alone, a session that starts
  between the two is stopped. An upgrade from 0.4 runs the installed 0.4 program, which has no
  command to end its manager. That manager loses its sessions with the broker service, and the
  next `sandbox` command replaces it.
- A manager takes its pipe before it reads a record, and keeps it until its sessions are down and
  their tasks saved. Two managers that start at once then do not take each other's running task
  for a dead manager's, and the installer and `uninstall` know when it is done.
- The manager reads the `DisableSandbox` policy itself at `run`, `start`, `task-run` and
  `task-start`. Today only the CLI and the broker do, and neither sees a new task in a session
  that already runs.
- Task state has its own lock, so `task ls`, `logs`, `wait` and `stop` work during a long
  `diff`.

#### When something goes away

| What ends | The task | Afterwards |
|---|---|---|
| The CLI or its window | goes on | `task ls` |
| The task's program | `exited`; the session stays up, because a stopped one cannot be reviewed | `diff`, `apply`, `stop` |
| The VM (crash, `sandbox stop`) | `interrupted` | `start`, then `diff` |
| The manager (killed, crashed) | the broker ends the VM; the next manager marks it `interrupted`, `manager-ended` | the same; the guest's last seconds of writes may be lost |
| Windows: sign-out, restart | the manager now watches for it as the engine does, and shuts all sessions down side by side within the 20 s it can hold. A guest has 8 s and its VM 12 s in all; then the task's end is saved, whatever a review or the broker does | the same |
| Windows: power cut | as for a killed manager | the same |
| Windows: sleep | pauses with the PC, then the manager attaches again if it has to | nothing |
| An MSI upgrade | the installer asks the manager to quit (`sandbox quit`, which no policy turns off), as it stops the engine; `interrupted`, `manager-ended` | the same as a stopped session |

- A task is never started again by itself. Running an agent twice costs money, may do things
  twice, and the `--env` values are gone.
- While a task runs, the manager holds a Windows power request, so the PC does not go to sleep
  because nobody touches it. `powercfg /requests` shows it. `--allow-sleep` leaves it out, and so
  does `--time-limit 0`: a stuck task without a limit would keep the PC awake for good. A closed
  lid still sleeps, and Windows may ignore the request on battery.
- A program can start the manager inside a job object, and its end can then end the manager and
  every session. Today the manager falls back to that silently. It now looks at itself after it
  started and says in `ping` whether it is bound to a job. To be in one is not enough: a program
  that Explorer starts is in a job, and if it leaves that, it is still in the Windows session's
  own (seen on Windows 11 Home, 2026-12-22). Bound means that the innermost job does not let its
  programs leave, or ends them when its last handle closes. If the manager is bound, and it is
  idle, a CLI whose own job would let a new manager leave replaces it, but not one that it has just
  started: the next would be bound too. Otherwise `run --detach`
  and `task start` refuse and say to run any `hyperbutler sandbox` command from an ordinary
  terminal first. `--accept-job-bound` starts the task anyway, for a CI job that waits for it. A
  warning would not do: the program that started the manager may be one whose messages nobody
  reads.

#### Tests

- Unit tests with the existing fake VM, which learns terminals:
  - the exit code; the same `run` result for a task that ends after 0.5 s and after 1.5 s; output
    past 16 MiB; a disk that blocks for 6 s without a new connection;
  - a dropped connection below and above 64 KiB, with repeating output, where `outputGap` must be
    set; an exit frame that is lost, where the VM must stay; a lost `stop-N`;
  - a guest that ignores the limit; a limit and a `task stop` during a `diff`; hours of sleep in
    the clock; a broker that is silent for two minutes at the limit, with a second session
    running; no power request with limit 0;
  - a program that ends, a limit that passes, a lost terminal and a `task stop` during a `sandbox
    stop` that fails; a guest that answers after 15 s, 40 s, 110 s and never;
  - a new manager after a kill; an old manager's `ping`; `quit-if-idle` during a slow boot; a
    manager in a job; the policy set while a session runs; a second task refused;
  - no variable value in any file, and no token-shaped argument in any file or output; nothing left
    after `rm`.
- Fuzz targets for the task record, its file names, the replay overlap and the text cleaning, with
  `FUZZ_MIN_TARGETS` raised by one for each. A Linux test runs both scripts on real processes: a read
  from `/dev/tty` must fail within a second, and a program ended by signal n must give 128+n. The
  stop script runs under dash and busybox, and CI fails if either is missing.
- By hand in a real VM before the release: two agents' non-interactive modes; a closed terminal;
  sleep for 10 minutes and for a night; sign-out; an upgrade from 0.4; a soak of a few hundred
  short tasks. Whether Hyper-V sockets survive a long sleep is unknown today ([usage
  scenarios](../research/usage-scenarios.md), S2.6).

### Phase 2: `--json` for the other commands

- `ls`, `start`, `stop`, `rm`, `diff`, `apply`, `commits`, `allow` and `blocked` take `--json`,
  under the same rules.
- `diff --json` has the review's ID in its document. Like a `diff` into a pipe, it never replaces
  what a plain `apply` writes, also when it is printed to a console. `diff --stat --json` has no
  ID.
- `apply --json` needs `--review`.

Decided while building it (2026-12-22). The fields are in
[settings.md](../research/settings.md#--json-req-ux-008).

- **Every document says which session it is about,** with the same `session` object as `run
  --detach` has. It now also has the newest task, except in the document of `run --detach`, which
  has the task next to the session. So a program that applies sees which folder it wrote to, and
  one that reads an empty `blocked` sees whether the mode was `open`.
- **The ID ends the `diff` document,** and the manager keeps the review before the document is
  printed; a printed `diff` does it the other way round. A program that has the ID can use it at
  once, and one that got only a part of the changes has no ID. If the manager does not keep the
  review, nothing is printed and the code is 1. If the output ends early, a review stays that
  nobody can name; it replaces the last one of a pipe, but never a person's.
- **Names and diff text are escaped as in the printed review,** so a program, or an agent that
  reads for a person, sees the hidden characters too. The `path` of a change that can be applied
  is never altered by this, so it is the file's name. `text` is for reading and is no patch.
  Characters in any `--json` document that do not print, such as those that turn the direction
  of text, are written as `\u` escapes, because a document can end up on a terminal.
- **A change says whether `text` is all of it** (`whole`). `apply --all` takes a change that is
  `whole` and has no `risk` and no `refused`.
- **A partial `apply` prints its document and returns 1.** Each change that was tried or named has
  its outcome, and one that was not applied a `reason` in one word, so nobody has to read the
  prose in `error`. The same goes for an apply that wrote files and then could not record that:
  `ok` is false, and standard error has the error. If nothing was tried (an unknown ID, for
  example), there is no document. `--all` leaves out without a word what is `refused` or was
  applied before, as without `--json`.
- **`stop` and `rm` say whether the session is deleted** (`removed`), since `stop` deletes an
  unnamed one. `allow` prints the whole list that the session has now, not only what was added.
  `commits` lists 20 commits with their whole IDs, and `more` says that there are others.
- `start --json` does not offer the image's download. It fails and names `sandbox install`, as
  `run --detach` does.
- Without `--json`, `ls`, `allow` and `blocked` read their arguments as before: `ls` ignores
  extra ones. With it, a wrong argument is code 2.
- The manager's protocol is now 2. A document needs things that an older manager does not say.
  If one still runs because a session does, `--json` fails before anything has happened, and the
  error says so; the text commands go on working. `ls` and `start` work with every manager.

### Phase 3: a record of what a task did

`hyperbutler sandbox record REF [--json]` keeps two sources apart, in the text and in the JSON:

- **Seen by this computer**: the command; variable names; times; how it ended; the names and
  ports allowed and refused, with counts; each `allow`; each `apply`, with its review ID, paths
  and the SHA-256 of what was written; each fetched commit.
- **Claimed by the session**: the exit code, the output, and the paths changed when the task
  ended. The list costs one request, not a review, and is never stored as one. It is absent, not
  empty, when the VM went first.

The egress policy logged only refusals before, so phase 3 adds a table of allowed names. The policy is rebuilt at every VM start, so its tables go into the task's record
when the task ends, before the VM does. If somebody had another terminal open, the record says
that the traffic may be theirs. `open` has no policy, and its record says so instead of showing
an empty list.

The record does not list the commands that the agent ran. Only the guest could supply that list,
and the agent can forge it. The record goes with its session, and `--json` to a file keeps a
copy. Nothing is sent anywhere.

Decided while building it (2026-12-23). The fields are in
[settings.md](../research/settings.md#--json-req-ux-008).

- **The two parts are `seen` and `claimed`.** That a task has `exited` is under `seen`, since this
  computer got that message and the time is its own, but the text says that it is what the session
  said. The count of output bytes is `seen` too; what the output says is in `task logs` and is
  the session's. Why a command was not taken is under `claimed` when the session gave the reason.
- **A task has tables of its own,** which start empty with it: what a terminal or an earlier task
  asked for before cannot fill them. They hold 256 names looked up, 256 connected to (a name with
  a port) and 256 refused, each with a count, and what did not fit is counted. The two halves are
  apart so that lookups under a wildcard cannot hide a connection. A retried TLS hello is the
  same connection, and is refused if it names another server than the first.
- A connection to a port that was allowed by name (`host:22`) has no name in it. If the address
  belongs to several allowed names with that port, each is counted.
- **An allowed name says that the policy let it through,** not that a server answered.
- **What the user does belongs to the newest task,** from its start until the next one starts,
  also with another manager. If it cannot be saved, the command returns 1 and says that the work
  is done all the same. `apply` lists only what it wrote.
- **The list of changed files** is compared with the copy that the session started with, so it has
  an earlier task's changes too. The next task waits up to 10 s for it, and it is absent if the
  next one started before it came. It and a `diff` take turns, because the session serves one
  reader at a time. At most 10,000 files or 2 MiB of it are kept.
- **The facts are a file of their own,** because the record goes out with every list of tasks. They
  are parsed strictly and fuzzed. A file that cannot be read is an error, and is never written over.
  A task from before phase 3 has none: its record says that the network is not known.
- `complete` is false while the task runs, until the list has come (the session has a minute to answer, or two while a `diff` reads), and for
  good after a killed manager. The tables are then at most about a minute old.
- The manager's protocol is now 3, and `record` alone needs it.

### Phase 4: credentials that never enter the VM

This comes before MCP. A cloud agent needs its provider's host, and an allowed provider host also
takes an attacker's key, and with it an upload to the attacker's account. That holds in `locked`
too, which ADR 0009 calls the real defence. A person who starts the agent chooses its command. An
MCP client that reads a hostile issue may not.

[ADR 0015](0015-sandbox-credentials.md) decides the details before any code. This one fixes only
the direction, the HTTP endpoint, and what that ADR has to keep:

- The endpoint is a handler inside the session's network stack, not a listener on the host's
  loopback, which every program on the PC could use.
- The host and header of a credential are fixed with it. The guest chooses only the path, from a
  short list, and the body. Redirects are not followed.
- The key is stored in Windows Credential Manager and is never in a record, a log or an error.
  The guest gets a placeholder.
- While a credential is attached, its host leaves the session's allow-list, so a request with any
  other key has no way there.
- The docs say what remains: the agent can use the key while the session runs, spend money with
  it and send the code to that provider. A provider that fetches URLs named in a request is a
  way out.

The gate for that ADR is a test of real agent CLIs against a plain HTTP base URL with a
placeholder key. Nobody has tested this yet. TLS interception stays the alternative for git and
private registries.

### Phase 5: MCP

```text
hyperbutler mcp --allow-write --allow-sandbox=DIR[,DIR] [--sandbox-allow=HOST[,HOST]] [--sandbox-egress=dev] [--sandbox-env=NAME[,NAME]]
```

| Tool | What it does |
|---|---|
| `sandbox_run` | hands over a task: folder, command, limit from 1 to 480 minutes (default 60), and variable names from `--sandbox-env`, whose values never pass through the client |
| `sandbox_task_start` | a next task in a session that these tools made |
| `sandbox_task` | state and refused names; waits up to 15 s |
| `sandbox_output` | the last lines |
| `sandbox_changes` | the change list, or one file's diff |
| `sandbox_task_stop` | ends the task and keeps the session |

- **The user's flags decide the network, never a tool call.** Without a flag it is `locked` with
  an empty list. `--sandbox-allow` adds hosts, and `--sandbox-egress=dev` chooses the preset. The
  tools have no argument for either and refuse one they do not know.
- **No model provider is on the list.** Both flags leave out the provider hosts that the `dev`
  preset names, and `--sandbox-allow` refuses them by name. A session reaches a provider only
  through the endpoint of phase 4, with the user's own credential; that ADR names the flag. If
  phase 4 fails its gate, MCP can hand over builds and tests but not a cloud agent.
- docs/mcp.md must say, next to the flags, that an injected client can send a listed folder to
  any host the user adds, if that host takes uploads. `dev` contains several (ADR 0009).
- **The session's record says where it came from.** It gets an `origin`, `cli` or `mcp`, and the
  file ID of the project folder. Both are saved before the VM starts, so a session whose client
  left during the copy is still known as MCP's, to the next MCP server and to the CLI.
- The client sees only sessions with that origin and a listed folder, never one that the user
  prepared, which may hold a key. It may hold two of the four sessions. Folders are compared as
  opened folders, so a junction does not lead out of the list.
- The MCP server does not start a manager that stays inside the client's job object, and does not
  hand a task to one. It answers with the command to run once in a terminal.
- Output, file names, diffs, refused names and errors are `untrustedText`, with the redaction
  and bounds that the server has today.
- docs/mcp.md says "nothing stays resident". It must now say that a task outlives its client.

**The client cannot approve its own agent's work:**

1. No flag adds a tool for `apply` or `commits`. Nor for `allow`, `open`, `--include`, `rm` or
   `--discard`: those widen the session's reach or destroy unread work.
2. `sandbox_changes` stores no review, so it neither permits an `apply` nor changes one.
3. `sandbox apply` and `commits` on such a session need a console and a typed yes, after a line
   that says an MCP client handed the task over. With `--json`, or without a console, they do not
   ask: they return 1 and name the command to run in a console. The manager enforces this from
   the session's origin and refuses a request that does not say it was confirmed.
4. MCP's own way to ask the user (elicitation) is not used. The client draws the question and
   sends the answer, so an answer proves nothing about a person.

**What the implementation settled:**

- Every request that the MCP server sends names the caller: a random ID of that server and the
  listed folders. The manager has a list of what a caller may ask for and refuses the rest, so a
  mistake in the server does not widen it. The protocol is 5, and the server does not talk to an
  older manager, which would take such a request for the user's.
- The record's network mode ends in `+mcp` on disk, as it ends in `+credential` for phase 4. A
  manager that does not know the origin then cannot start the session, so it cannot skip the
  question either.
- A folder is taken only by the name that the user listed. Another path is refused before anything
  opens it: opening `\\server\share` makes Windows sign in to that server. The listed folder is then
  opened, by the user's spelling of it, and its real path and file ID go into the record. Each later
  request compares them with
  what is there now.
- `sandbox_changes` shows a file of this computer only if it is still what the session got. A session
  can make a file with the name of a secret that was left out of the copy, and the diff would show
  the secret. For the same reason its list does not leave out a file that equals the one here: that
  would tell a session that it has guessed the secret.
- The question at the console is about the review that the person read, and the answer applies that
  one by its ID, or nothing if another diff has replaced it.
- The shared count of model requests is kept in the manager, which can end when no session runs. It
  then refuses a new session to a server of which it still has one, until the user removes that or
  restarts the client. So a client cannot get a new count by letting a session run into its limit.
  A session that the user stops and starts again has a count of its own, as any session has at each
  start: no client can do that.
- `sandbox_task` without a session lists the client's sessions. A client that was restarted, or whose
  `sandbox_run` took too long, finds them this way.

The limit, which the docs must state: a client that can also run any command as the user can
imitate a console, or simply edit the project. hyperbutler cannot stop a program that has the
user's rights. Points 1 and 2 hold for a client that has only the MCP tools. Point 3 is an
obstacle, not a boundary.

### Also rejected

- **A higher session limit or a queue.** The limit is the broker's, and a queue hides that
  finished work waits for a review. The error names the sessions that have ended tasks.
- **Letting the CLI return the task's exit code behind a flag.** The JSON has it.
- **Ending the session when its task ends.** A stopped session cannot be reviewed.
- **Keeping an unfinished task's VM alive without the manager.** The broker would have to own
  sessions, which grows what runs as SYSTEM.
- **JSON for `task logs`.** The output is text, and the byte counts are in the task document.

## Adversarial review

The first draft was reviewed on 2026-12-22. Each phase's diff is reviewed again. The findings and
their answers:

- **An injected MCP client sends a listed folder out** (high): through a provider host with the
  attacker's own key, or through a `dev` host that takes uploads. Fixed: the user's flags decide
  the network and default to nothing, provider hosts are reached only through the credential
  endpoint, and that phase now comes first. Accepted: a host the user adds can be a way out, and
  the docs say so next to the flag.
- **A script's `diff`, or `diff --stat`, changes what a person's `apply` writes** (high): review
  IDs covered only `--json`. Fixed: a plain `apply` writes only what was last printed to a
  console, and `--stat` stores nothing. Accepted: a script that prints to a console still counts
  as a person; `--review` is exact.
- **A refused `stop` replaces the review** (low): a bug in 0.4. It is fixed there and does not
  wait for this work.
- **The limit was not certain** (medium): a silent broker is sent nothing, and a closed handle
  leaves the VM running. Fixed: the network is cut first, the handle is kept until the VM is
  gone, and REQ-SBX-012 says what depends on the broker. Closing the shared connection was
  rejected (see "Limit without a broker").
- **A manager inside an AI client's job object ends a person's task** (medium). Fixed: the MCP
  server does not start or use one, and the CLI refuses instead of warning.
- **Nothing recorded that MCP made a session** (medium). Fixed: the origin is saved before the
  boot, and the manager enforces the confirmation.
- **A typed yes contradicts "asks nothing"** (medium). Fixed: without a console, or with `--json`,
  `apply` and `commits` refuse on such a session.
- **An overlap cannot prove that no output was lost** (medium). Fixed: exact below 64 KiB,
  `outputGap` above it.
- **A lost exit code ended a healthy VM** (medium). Fixed: the stop script decides, and the VM
  stays.
- **A question on `/dev/tty` waits until the limit** (medium). Fixed with `setsid` and no pager.
  `CI=1` was rejected, because it changes what builds and tests do.
- **Exit code 4 depended on timing, `quit` could end a starting session, limit 0 kept the PC
  awake, secrets in the command line, terminals that were never let go, a slow disk that broke the
  connection, new tasks after `DisableSandbox`** (low): each answered in the sections above.
  Accepted: an upgrade from the 0.4 manager keeps its `quit`; the redaction knows only some forms
  of secret; a session that runs when the policy is set goes on until it stops, and its task until
  its limit, or without end with limit 0, which docs/policy.md must say.

Accepted from the start:

- **The guest can lie about everything it reports.** Exit code, output and change list are
  labelled as claims. The limit, the review and the network record do not depend on them.
- **Stopping through a script in the guest is a request, not a stop.** `task stop` reports failure
  and names `sandbox stop`. The limit does not use it.
- **A program can leave a process behind and exit.** The task has then ended and its limit with
  it, while the process runs on in the session, as it can today in any session that stays up.
  Ending the VM would take the review away.
- **Ending the VM at the limit closes a person's other terminals.** An exception for an open
  terminal would let the limit pass unenforced. The limit is shown at the start.
- **`--allow-write` gives a client that only hands over tasks the Docker engine's write tools
  too.** This keeps one rule for what makes the server read-only. Revisit if people run a second
  server entry just to avoid it.
- **A real agent may misbehave with an empty input and a terminal as output.** Open. If it does,
  a mode without a terminal goes into the next guest image.

## Consequences

- A person can hand over work and close the terminal, and scripts get stable exit codes and
  JSON. Reviewing stays a separate act by a person.
- The manager becomes a process that lives for hours, with timers, files and a goroutine per
  task. It needs a soak of its own.
- A finished task keeps its VM and 2 GiB of memory until somebody stops the session. Four unread
  results block the fifth task. If this hurts, keep the review across a stop, or raise the
  broker's limit, each by its own decision.
- Task output is stored on the host as it was printed, so it can hold a secret that the agent
  printed. The folder is private to the user, and the docs say so.
- A person who pipes `diff` into a pager or a file has to give `apply` the review's ID.
- MCP waits for the credentials work, whose feasibility test has not been done.
- When the guest image next changes for another reason, add a message that stops a terminal's
  program, a mode without a terminal, terminals set aside for tasks, the total byte count when a
  viewer attaches, an exit code that is kept until the host has it, and another user for `sbxd`
  than the agent's. Do not ship an image for these alone.
- Revisit if tasks must survive a sign-out, which needs a different owner for the VMs, or if
  agents turn out not to work with a base URL over HTTP.

## Requirements

| ID | Requirement | Acceptance criterion (how measured) | Pri |
|---|---|---|---|
| REQ-SBX-011 | A task outlives the command that started it. | After the CLI's process and its console are gone, a 30 minute task ends with its exit code, and its output is byte-identical up to 16 MiB if the connection held (VM test). After a broken connection it is byte-identical below 64 KiB, and above that `outputGap` is set. After a manager kill, a sign-out and an upgrade, the task reads `interrupted` with the right reason, was not started again, and `start` and `diff` show its work (unit and manual tests). | P1 |
| REQ-SBX-012 | The time limit is enforced by the host. | With a guest that ignores the shutdown request, the session's network is cut within 5 s of the limit, whether or not the broker answers. The VM is gone within 60 s of the limit, or of the broker's next answer if it was silent, also while a review reads from it or another session runs; until then the task does not read as ended. The session's disk stays. Eight hours of sleep use up at most 5 s of the limit, or 16 minutes if the PC wakes for a moment every 30 s (unit test with an injected clock and a silent broker, `-race`; VM test). | P1 |
| REQ-SBX-013 | `apply` writes only what its caller could have read. | After a `diff` in a console, neither a refused `stop` or `rm`, a `diff --stat`, a `diff` into a pipe or a file, a `diff --json`, nor an MCP read changes the bytes that a plain `apply` writes, with `--all` or `--path`; a replaced review ID writes nothing (unit tests, each failing before the change). | P1 |
| REQ-SBX-014 | A program can run and judge a task without reading prose. | Every `sandbox` command except the terminals, `install` and `task logs` takes `--json` with pinned field names, prints one document on success and asks nothing. `apply` and `commits` on a session that MCP made refuse with code 1 instead (REQ-SBX-016). `run --detach` and `task start` return the same code however soon the task ends; `task wait` returns 0, 3 and 4 as documented for one and for several tasks (unit tests). | P1 |
| REQ-SBX-015 | The record names the source of each fact. | Every field is under the host's or the session's part; every name reached or refused in `dev` and `locked` is there or counted as left out; no variable value, and no argument in a form the redaction knows, is in any file hyperbutler writes about the task, except in output the session printed (unit test with a hostile fake guest). | P1 |
| REQ-SBX-016 | An MCP client cannot approve or widen. | With every flag set, no tool call changes a byte of the project or its `.git`, a review, or what a session may reach beyond the server's flags; a call with a network argument is refused, and no such session's policy holds a model provider's host of the preset. Sessions of other origin and folders outside the list are refused, junctions included, and a session keeps its origin when its client leaves during the copy. `apply` and `commits` on it write nothing without a console and a typed yes, and refuse with `--json`. An injected instruction in output, a file name, a diff or an error appears only in `untrustedText` (unit tests). | P1 |
| REQ-SBX-017 | A credential given to the endpoint never enters the VM. | With a hostile fake guest and a fake provider that echoes its headers, the key is in no byte the guest receives and in no file or log; a request to any other host or path, or after a redirect, never carries it; the guest's own connection to the credential's host, with any other key, is refused (unit and fuzz tests; details in the credentials ADR). | P1 |
