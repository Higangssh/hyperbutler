# 0016. Background processes without administrator rights

- Status: accepted
- Date: 2026-12-26
- Requirements: REQ-PLAT-003, REQ-PLAT-009

## Context

`hyperbutler start` and the sandbox commands start a long-lived background process: the engine, or
the sandbox manager. It had the rights of the terminal it was started from. With User Account
Control (UAC), an administrator's terminal opened with "Run as administrator" has rights that the
same account's other programs do not have.

Both background processes work for any program of the user. Their pipes admit the account, and an
elevated and an ordinary process of one account have the same SID. The engine reads and writes
Windows files for a container's bind mount. The manager copies a project in and writes its changes
back. An engine or a manager with administrator rights therefore read and wrote files with those
rights for every program of the user, without the UAC prompt. Microsoft does not call UAC a security
boundary, but hyperbutler should not be the way around it.

The debug pipe already refused an elevated engine for this reason (ADR 0003).

## Options

1. **Label the pipes.** A mandatory label of high integrity keeps ordinary programs off the pipe of
   an elevated process. It is one line. But the pipe is not the only way in. The engine also takes
   its settings, `daemon.json` and its state from files that the user's programs can write, and has
   events that they can set. Each one would need the same care, now and in every later change. And
   plain `docker` in an ordinary terminal would stop working after a start from an elevated one.
2. **Refuse to start from an elevated terminal.** Simple and safe. It breaks everybody who works in
   such a terminal, for something that works well without the rights.
3. **Start the background process with ordinary rights.** Its other channels then do not matter:
   there is nothing to gain from them. Docker works from both kinds of terminal. What is lost is
   bind mounts and sandbox projects that only an administrator can open, and running the VM without
   the broker service from an elevated terminal, for an account outside Hyper-V Administrators.

For option 3 there are two ways to get the token:

- Explorer's token, with `CreateProcessWithTokenW`. It is the user's real ordinary token. It needs a
  running Explorer of the same account, so not over ssh, and trusts whatever process that is.
- The process's own token through `CreateRestrictedToken` with `LUA_TOKEN`, which takes out the
  groups and privileges that UAC takes out, then medium integrity, and the user added to
  the default access list, as in the user's ordinary token. Windows starts a process with a
  restricted form of the caller's own token without a further privilege.

## Decision

Option 3 with the restricted token (`internal/ordinary`), for the engine and the sandbox manager.

- It applies when the process has administrator rights that the user's other programs lack: the
  token is the elevated one of a UAC pair and Administrators is enabled in it. Where UAC is off,
  or for the built-in Administrator, all programs of the account have the same rights, so nothing
  changes.
- If the rights cannot be given up, the start fails. There is no fallback to an elevated process.
- The engine and the manager check themselves and refuse to run elevated, however they were started.
- An elevated terminal no longer counts as access to HCS. Without the broker service, the account
  has to be in Hyper-V Administrators, as the README and the usage guide say already.
- `start` says on an elevated terminal that the engine runs without its rights.

## Adversarial review

Reviewed on 2026-12-26, with the code. The review found no way for the background processes to keep
the rights. It read the elevated token of a UAC pair and a `LUA_TOKEN` copy of it: Administrators is
for denying only, 5 of 24 privileges are left, Hyper-V Administrators stays enabled, and the
integrity level and the default access list are the administrator's, which is why the code sets
both.

1. **The default access list had no entry for Administrators,** which the user's ordinary token has.
   Fixed.
2. **The tests prove little from an ordinary terminal,** where there is nothing to take away.
   Accepted in part: the decision whether a process is elevated is a function with a table test,
   the test says what it ran as, and with `HYPERBUTLER_TEST_ELEVATED=1` it fails unless it runs from
   an administrator's terminal.
3. **It is not the user's ordinary token.** True; see Consequences.
4. **Over ssh, an administrator outside Hyper-V Administrators can no longer start the VM,** broker
   service or not, because the service serves interactive sign-ins only. True; see Consequences.
5. **`hyperbutler-dev run` still serves its pipe with the rights of its terminal.** Rejected: a
   developer's foreground tool that is not in a release.
6. **If the token's type cannot be read, an administrator without UAC is taken for elevated.**
   Rejected: a wrong guess there costs rights, and the other way round it would give them.

## Checked from an administrator's terminal

2026-12-27, Windows 11 Home, a terminal opened with "Run as administrator", the broker service of
v0.5.0-rc.1:

- `TestLowered` passed with an elevated parent.
- The engine and the sandbox manager that the terminal started had Administrators for denying only,
  5 privileges and medium integrity, read from an ordinary process.
- From an ordinary terminal, `docker run`, a bind mount, `restart` and `stop` worked, and a bind
  mount of `C:\Windows\Temp` was refused with "Access is denied".
- Not checked there: a whole sandbox task. The manager was in a job object of the program that had
  opened the terminal, and a detached task refuses that. A task passed with a build that gives up
  the rights always, from an ordinary terminal.

## Consequences

- A bind mount or a sandbox project in a folder that only an administrator can open fails from an
  elevated terminal as from any other.
- The process stays in the elevated half's logon session. A network drive that was mapped in an
  ordinary program may not be there, as it was not before.
- An administrator who signs in over ssh, or runs a scheduled task without a desktop, has to be in
  Hyper-V Administrators.
- An engine or a manager that an earlier version started elevated keeps its rights until it ends:
  an upgrade is complete after `hyperbutler restart`.
- The elevated `hyperbutler` command itself still reads the user's settings, as every program does
  that the user runs as administrator. It is short-lived and takes no requests.
