// Package schema holds the --json documents (REQ-UX-008) that more than one front end
// reads: `hyperbutler status --json`, `config list --json`, `doctor --json`,
// `diagnose --json` and those of the agent sandbox. The CLI prints them, and the GUI (ADR 0008) builds and reads the
// same values in process, so both see one definition.
//
// Every document is one JSON object whose "schema" field is Version. Within a schema
// version fields are only ever added; a field is removed or changes meaning only with a
// new version. docs/research/settings.md documents them, and cmd/hyperbutler's
// schema_test.go pins their field names.
package schema

import (
	"time"

	"github.com/Higangssh/hyperbutler/internal/config"
	"github.com/Higangssh/hyperbutler/internal/engine"
)

// Version is the schema version of every document.
const Version = 1

// Status is `hyperbutler status --json`.
type Status struct {
	Schema  int    `json:"schema"`
	Running bool   `json:"running"`
	SetUp   bool   `json:"setUp"` // settings.json exists
	Home    string `json:"home"`
	// State is the engine's state.json as it is, when there is one.
	State      *engine.State `json:"state,omitempty"`
	DataDir    string        `json:"dataDir,omitempty"`
	Disk       string        `json:"disk,omitempty"`
	DiskUsed   uint64        `json:"diskHostBytes,omitempty"`
	DiskMax    uint64        `json:"diskSizeBytes,omitempty"`
	HostFree   uint64        `json:"hostFreeBytes,omitempty"`
	MemoryMB   int           `json:"memoryMB,omitempty"`
	CPUs       int           `json:"cpus,omitempty"`
	Context    string        `json:"dockerContext,omitempty"`
	ContextSel bool          `json:"dockerContextSelected"`
	// DaemonJSON is the user's daemon.json path; DaemonJSONExists says whether it exists.
	DaemonJSON       string `json:"daemonJson"`
	DaemonJSONExists bool   `json:"daemonJsonExists"`
	// DockerCLI is the docker.exe a plain `docker` runs (the first on PATH), when there
	// is one; DockerCLIBundled is the one next to hyperbutler.exe, when there is one.
	DockerCLI        string `json:"dockerCli,omitempty"`
	DockerCLIBundled string `json:"dockerCliBundled,omitempty"`
	// GuardPause is set while the free-space guard keeps the VM paused (REQ-DISK-010).
	GuardPause *GuardPause `json:"guardPause,omitempty"`
	// ContextCurrent is the docker context config.json selects ("default" for docker's
	// default), when it can be read (REQ-UX-018).
	ContextCurrent string `json:"dockerContextCurrent,omitempty"`
	// GuestDisk is the guest file system on the data disk, as the guest last reported
	// it while running (REQ-DISK-009).
	GuestDisk *GuestDisk `json:"guestDisk,omitempty"`
	// Update is the last update check, when the check is on (REQ-UX-022).
	Update *Update `json:"update,omitempty"`
	// SharedPorts are other programs' TCP listeners on ports the running engine
	// publishes (REQ-NET-005): localhost reaches the engine's container, not them.
	SharedPorts []SharedPort `json:"sharedPorts,omitempty"`
	// SharedPortsMore is how many more there were than SharedPorts lists.
	SharedPortsMore int `json:"sharedPortsMore,omitempty"`
}

// SharedPort is another program listening on a port the engine publishes.
type SharedPort struct {
	Port    uint16   `json:"port"`
	PID     uint32   `json:"pid"`
	Process string   `json:"process,omitempty"` // its executable's file name, when readable
	Listen  []string `json:"listen"`            // its local addresses, such as 0.0.0.0:8080
}

// GuestDisk is the guest data file system's use; the numbers are guest-reported.
type GuestDisk struct {
	SizeBytes   uint64    `json:"sizeBytes"`
	UsedBytes   uint64    `json:"usedBytes"`
	FreeBytes   uint64    `json:"freeBytes"`
	UsedPercent float64   `json:"usedPercent"`
	Updated     time.Time `json:"updated"`
}

// Update is the last update check: when it was made, and the newest release and its
// page from the last check that got an answer (empty: none, or no release).
type Update struct {
	Checked time.Time `json:"checked"`
	Latest  string    `json:"latest,omitempty"`
	URL     string    `json:"url,omitempty"`
}

// Autostart is the autostart task (REQ-UX-015) in `config list --json`.
type Autostart struct {
	Task    string `json:"task"`
	Exists  bool   `json:"exists"`
	Command string `json:"command,omitempty"` // the program and arguments it runs
	// ThisExe says whether it starts this hyperbutler.exe.
	ThisExe bool   `json:"thisExe"`
	Error   string `json:"error,omitempty"`
}

// Doctor is `hyperbutler doctor --json` (REQ-UX-019): every check, in order. OK is
// false when a check failed, and the command then exits 1.
type Doctor struct {
	Schema int           `json:"schema"`
	Home   string        `json:"home"`
	OK     bool          `json:"ok"`
	Checks []DoctorCheck `json:"checks"`
}

// DoctorCheck is one check: ID names it ("pipe", "credential-helper", ...), Status is
// ok, info, warn or fail, and Fix says what to do when it is not ok. Msg and FixMsg name
// the GUI catalog sentences ("doctor.pipe.free") that say Summary and Fix in the
// window's language, filled in with Args; they are empty where only English exists.
type DoctorCheck struct {
	ID      string            `json:"id"`
	Status  string            `json:"status"`
	Summary string            `json:"summary"`
	Fix     string            `json:"fix,omitempty"`
	Msg     string            `json:"msg,omitempty"`
	FixMsg  string            `json:"fixMsg,omitempty"`
	Args    map[string]string `json:"args,omitempty"`
}

// GuardPause is a pause by the free-space guard: the host volume, its free space as
// status measured it, the free space at which the VM resumes, and since when.
type GuardPause struct {
	Volume        string    `json:"volume"`
	FreeBytes     uint64    `json:"freeBytes"`
	ResumeAtBytes uint64    `json:"resumeAtBytes"`
	Since         time.Time `json:"since"`
}

// ConfigList is `hyperbutler config list --json`.
type ConfigList struct {
	Schema       int           `json:"schema"`
	SettingsFile string        `json:"settingsFile"`
	Keys         []config.Item `json:"keys"`
	// Autostart is the autostart task as Task Scheduler has it.
	Autostart *Autostart `json:"autostart,omitempty"`
}

// Diagnose is `hyperbutler diagnose --json`: the zip written and what is in it.
type Diagnose struct {
	Schema int      `json:"schema"`
	File   string   `json:"file"`  // absolute path of the zip
	Files  []string `json:"files"` // the entries of the zip, in order
	// Missing names what could not be included, and why (a log not written yet, no
	// failed start).
	Missing []DiagnoseMissing `json:"missing,omitempty"`
}

// DiagnoseMissing is one file diagnose did not include.
type DiagnoseMissing struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// Task is a background task of the agent sandbox (ADR 0014). It is not the manager's record
// (internal/sandbox/task), which may change. ExitCode, output and Detail are what the session
// says, so a program must not take ExitCode 0 for work that is safe to apply.
type Task struct {
	Session string `json:"session"`
	Task    int    `json:"task"`
	// State is running, exited, stopped, time-limit, interrupted or not-started. ExitCode comes
	// with exited alone, and Reason with interrupted alone.
	State    string `json:"state"`
	ExitCode *int32 `json:"exitCode,omitempty"`
	Reason   string `json:"reason,omitempty"`
	Detail   string `json:"detail,omitempty"`
	// Command is redacted, and EnvNames has no values. Neither is null.
	Command  []string  `json:"command"`
	EnvNames []string  `json:"envNames"`
	Started  time.Time `json:"started"`
	// Ended is absent while the task runs, and when nobody saw the end.
	Ended time.Time `json:"ended,omitzero"`
	// RanSeconds counts the time the PC was awake. LimitSeconds 0 is no limit.
	RanSeconds   int64 `json:"ranSeconds"`
	LimitSeconds int64 `json:"limitSeconds"`
	// OutputBytes counts all output, OutputDropped what is not kept, and OutputGap says that
	// some may be missing or repeated.
	OutputBytes   int64 `json:"outputBytes"`
	OutputDropped int64 `json:"outputDropped"`
	OutputGap     bool  `json:"outputGap"`
}

// SandboxTask is `hyperbutler sandbox task start --json` and `task stop --json`.
type SandboxTask struct {
	Schema int  `json:"schema"`
	Task   Task `json:"task"`
}

// SandboxTasks is `hyperbutler sandbox task ls --json`, by session and number.
type SandboxTasks struct {
	Schema int    `json:"schema"`
	Tasks  []Task `json:"tasks"`
}

// SandboxWait is `hyperbutler sandbox task wait --json`, in the order asked. TimedOut says that
// --timeout passed and a task still runs.
type SandboxWait struct {
	Schema   int    `json:"schema"`
	TimedOut bool   `json:"timedOut"`
	Tasks    []Task `json:"tasks"`
}

// SandboxRecord is `hyperbutler sandbox record --json`: what a task did. Seen has what this
// computer saw or did itself, and Claimed what the session says about itself, which it can make up.
type SandboxRecord struct {
	Schema  int    `json:"schema"`
	Session string `json:"session"`
	Task    int    `json:"task"`
	// Complete is false while the task runs, for a moment after it, and for good if the sandbox
	// process was killed: what happened in its last minute may then be missing.
	Complete bool          `json:"complete"`
	Seen     RecordSeen    `json:"seen"`
	Claimed  RecordClaimed `json:"claimed"`
}

// RecordSeen has State, Reason, Command, EnvNames and the numbers of Task. That a task has exited
// is what the session said, at Ended. Detail is absent if it is the session's.
type RecordSeen struct {
	State         string    `json:"state"`
	Reason        string    `json:"reason,omitempty"`
	Detail        string    `json:"detail,omitempty"`
	Command       []string  `json:"command"`
	EnvNames      []string  `json:"envNames"`
	Started       time.Time `json:"started"`
	Ended         time.Time `json:"ended,omitzero"`
	RanSeconds    int64     `json:"ranSeconds"`
	LimitSeconds  int64     `json:"limitSeconds"`
	OutputBytes   int64     `json:"outputBytes"`
	OutputDropped int64     `json:"outputDropped"`
	OutputGap     bool      `json:"outputGap"`
	Mode          string    `json:"mode"`
	// Allow is what the session could reach besides the mode's own list when the task started. It
	// is absent if nobody knows.
	Allow []string `json:"allow,omitzero"`
	// Others says that a terminal or an earlier task may have caused some of the traffic.
	Others bool `json:"others"`
	// Network is absent, and not empty, in the open mode and if nobody knows.
	Network *RecordNetwork `json:"network,omitempty"`
	// Credentials are those of the session, with what it did with them.
	Credentials []RecordCredential `json:"credentials"`
	// What the user did from the task's start to the next task's. EventsUnlisted had no room.
	Allows         []RecordAllow `json:"allows"`
	Applies        []RecordApply `json:"applies"`
	Fetches        []RecordFetch `json:"fetches"`
	EventsUnlisted int64         `json:"eventsUnlisted"`
}

// RecordCredential is the use of a stored credential, whose key the session never had. Task is what
// was sent while the task ran, also by something else in the session, and Session is everything
// since the session was started.
type RecordCredential struct {
	Name     string              `json:"name"`
	Provider string              `json:"provider"`
	Host     string              `json:"host"`
	Task     RecordCredentialUse `json:"task"`
	Session  RecordCredentialUse `json:"session"`
}

// RecordCredentialUse has the requests that went to the provider, and in Refused the reasons for
// those that did not and for answers that were not passed on. KeyFound counts answers that held the
// key, which the session did not get. Dropped are the names of headers that were not passed on, and
// DroppedUnlisted counts headers.
type RecordCredentialUse struct {
	Requests        []RecordRequests `json:"requests"`
	SentBytes       int64            `json:"sentBytes"`
	ReceivedBytes   int64            `json:"receivedBytes"`
	Refused         []RecordRefused  `json:"refused"`
	KeyFound        uint64           `json:"keyFound"`
	Dropped         []RecordDropped  `json:"dropped"`
	DroppedUnlisted uint64           `json:"droppedUnlisted"`
	Faults          uint64           `json:"faults"`
}

// RecordRequests counts the requests for one method and path that got one kind of answer: 2xx, 3xx,
// 4xx, 5xx, or none.
type RecordRequests struct {
	Request string `json:"request"`
	Answer  string `json:"answer"`
	Count   uint64 `json:"count"`
}

// RecordRefused counts one reason.
type RecordRefused struct {
	Reason string `json:"reason"`
	Count  uint64 `json:"count"`
}

// RecordDropped counts one name of a header.
type RecordDropped struct {
	Header string `json:"header"`
	Count  uint64 `json:"count"`
}

// RecordNetwork is what the session asked for while the task ran, the first one first. The
// Unlisted counts are of events, not of names.
type RecordNetwork struct {
	Allowed         []RecordAllowed `json:"allowed"`
	AllowedUnlisted uint64          `json:"allowedUnlisted"`
	Blocked         []RecordBlocked `json:"blocked"`
	BlockedUnlisted uint64          `json:"blockedUnlisted"`
}

// RecordAllowed is a name that was let through: looked up if Port is 0, or else connected to.
type RecordAllowed struct {
	Name  string    `json:"name"`
	Port  uint16    `json:"port"`
	Count uint64    `json:"count"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
}

// RecordBlocked is a refusal, as in SandboxBlocked.
type RecordBlocked struct {
	Name  string    `json:"name"`
	Kind  string    `json:"kind"`
	Count uint64    `json:"count"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
}

// RecordAllow is one `sandbox allow`.
type RecordAllow struct {
	At    time.Time `json:"at"`
	Allow []string  `json:"allow"`
}

// RecordApply is one `sandbox apply` that wrote something: these files alone.
type RecordApply struct {
	At       time.Time    `json:"at"`
	Review   string       `json:"review"`
	Files    []RecordFile `json:"files"`
	Unlisted int64        `json:"unlisted"`
}

// RecordFile is a file that was written or deleted. SHA256 is of what was written.
type RecordFile struct {
	Path   string `json:"path"`
	Kind   string `json:"kind"`
	SHA256 string `json:"sha256,omitempty"`
}

// RecordFetch is one `sandbox commits` that fetched something.
type RecordFetch struct {
	At     time.Time `json:"at"`
	Branch string    `json:"branch"`
	Commit string    `json:"commit"`
}

// RecordClaimed is the session's word alone.
type RecordClaimed struct {
	ExitCode *int32 `json:"exitCode,omitempty"`
	// Detail is why the session did not take the command.
	Detail string `json:"detail,omitempty"`
	// Changed is the files that differ from the copy that the session started with, when the task
	// ended. It is absent, and not empty, if the session did not say.
	Changed         []RecordChange `json:"changed,omitzero"`
	ChangedUnlisted int64          `json:"changedUnlisted"`
}

// RecordChange is one of them.
type RecordChange struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// SandboxRun is `hyperbutler sandbox run --detach --json`: the new session, what was copied
// into it, and its task.
type SandboxRun struct {
	Schema  int              `json:"schema"`
	Session SandboxSession   `json:"session"`
	Files   int              `json:"files"`
	Bytes   int64            `json:"bytes"`
	Skipped []SandboxSkipped `json:"skipped"`
	Task    Task             `json:"task"`
}

// SandboxSession is an agent sandbox session.
type SandboxSession struct {
	Name    string `json:"name"`
	Dir     string `json:"dir"`
	Running bool   `json:"running"`
	Kept    bool   `json:"kept"`
	// Origin is cli, or mcp if an MCP client made it. The work of such a session comes into the
	// project only after a yes at a console.
	Origin   string    `json:"origin"`
	Mode     string    `json:"mode"`
	MemoryMB int       `json:"memoryMB"`
	Created  time.Time `json:"created"`
	// Credentials are the stored ones that the session uses, or used when it last ran.
	Credentials []string `json:"credentials"`
	// Task is the session's newest task, if it has one. SandboxRun has it next to the session.
	Task *Task `json:"task,omitempty"`
}

// SandboxCredential is an API key in Windows Credential Manager, without the key. Sessions are those
// that use it.
type SandboxCredential struct {
	Name      string    `json:"name"`
	Provider  string    `json:"provider"`
	Workspace string    `json:"workspace,omitempty"`
	Stored    time.Time `json:"stored"`
	Sessions  []string  `json:"sessions"`
}

// SandboxCredentialList is `hyperbutler sandbox credential ls --json`.
type SandboxCredentialList struct {
	Schema      int                 `json:"schema"`
	Credentials []SandboxCredential `json:"credentials"`
}

// SandboxCredentialAdd is `hyperbutler sandbox credential add --json`.
type SandboxCredentialAdd struct {
	Schema     int               `json:"schema"`
	Credential SandboxCredential `json:"credential"`
	Replaced   bool              `json:"replaced"`
}

// SandboxCredentialRemove is `hyperbutler sandbox credential rm --json`.
type SandboxCredentialRemove struct {
	Schema   int      `json:"schema"`
	Name     string   `json:"name"`
	Sessions []string `json:"sessions"`
}

// SandboxSkipped is a project file that was left out of the copy.
type SandboxSkipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// SandboxList is `hyperbutler sandbox ls --json`, the oldest session first.
type SandboxList struct {
	Schema   int              `json:"schema"`
	Sessions []SandboxSession `json:"sessions"`
}

// SandboxStart is `hyperbutler sandbox start --json`.
type SandboxStart struct {
	Schema  int            `json:"schema"`
	Session SandboxSession `json:"session"`
}

// SandboxStop is `hyperbutler sandbox stop --json` and `sandbox rm --json`: the session as it
// ended. Removed says that it is deleted, as an unnamed one is by stop.
type SandboxStop struct {
	Schema  int            `json:"schema"`
	Session SandboxSession `json:"session"`
	Removed bool           `json:"removed"`
}

// SandboxDiff is `hyperbutler sandbox diff --json`. Review comes last on purpose: whoever has it
// was sent all of the changes. With --stat there is none, and no change has a Text.
type SandboxDiff struct {
	Schema  int             `json:"schema"`
	Session SandboxSession  `json:"session"`
	Changes []SandboxChange `json:"changes"`
	// Review is the ID that `sandbox apply --review` takes.
	Review string `json:"review,omitempty"`
}

// SandboxChange is one changed file. The names and the text are the session's, escaped as in the
// printed diff. `apply --all` takes a change that is Whole and has no Risk and no Refused.
type SandboxChange struct {
	// Path is what `apply --path` takes. It is the file's name as it is, unless the change is
	// Refused.
	Path string `json:"path"`
	Kind string `json:"kind"` // added, modified or deleted
	// Risk says why the change can run code or point a tool at a server later.
	Risk string `json:"risk,omitempty"`
	// Refused says why the change can never be applied.
	Refused string `json:"refused,omitempty"`
	// Conflict: the file changed on this computer since the copy.
	Conflict bool `json:"conflict"`
	Binary   bool `json:"binary"`
	Added    int  `json:"added"` // lines
	Removed  int  `json:"removed"`
	// Whole says that Text shows all of the change.
	Whole bool `json:"whole"`
	// Text is for reading. It is no patch: every backslash in it is doubled, for one.
	Text string `json:"text,omitempty"`
}

// SandboxApply is `hyperbutler sandbox apply --json`. OK is false when a change was not applied
// or the apply could not be finished, and the command then exits 1.
type SandboxApply struct {
	Schema  int              `json:"schema"`
	Session SandboxSession   `json:"session"`
	Review  string           `json:"review"`
	OK      bool             `json:"ok"`
	Changes []SandboxApplied `json:"changes"`
}

// SandboxApplied is what became of one change. If it was not Applied, Reason is refused,
// already-applied, stale, risk, not-shown, not-in-review, conflict, collision or failed, and
// Error says it in words.
type SandboxApplied struct {
	Path    string `json:"path"` // as in the diff, or as --path had it
	Applied bool   `json:"applied"`
	Reason  string `json:"reason,omitempty"`
	Error   string `json:"error,omitempty"`
}

// SandboxCommits is `hyperbutler sandbox commits --json`. Branch and Commit, where the branch is
// now, are absent when the session has no new commits, and nothing was fetched then.
type SandboxCommits struct {
	Schema  int            `json:"schema"`
	Session SandboxSession `json:"session"`
	Branch  string         `json:"branch,omitempty"`
	Commit  string         `json:"commit,omitempty"`
	// Commits are the branch's newest that the project's HEAD does not have. More says that
	// there are others, or that git could not list them.
	Commits []SandboxCommit `json:"commits"`
	More    bool            `json:"more"`
}

// SandboxCommit is one commit. Its Subject is the session's, escaped.
type SandboxCommit struct {
	Commit  string `json:"commit"`
	Subject string `json:"subject"`
}

// SandboxAllow is `hyperbutler sandbox allow --json`. Allow has all that the session may reach
// besides its mode's own list, also what it was started with.
type SandboxAllow struct {
	Schema  int            `json:"schema"`
	Session SandboxSession `json:"session"`
	Allow   []string       `json:"allow"`
}

// SandboxBlocked is `hyperbutler sandbox blocked --json`: what was refused since the session's VM
// started, the first one first. In the open mode nothing is.
type SandboxBlocked struct {
	Schema  int                  `json:"schema"`
	Session SandboxSession       `json:"session"`
	Blocked []SandboxBlockedName `json:"blocked"`
	// Unlisted counts the refusals that had no more room in Blocked.
	Unlisted uint64 `json:"unlisted"`
}

// SandboxBlockedName is a name or address that the session asked for, as it is shown, and how
// often. Kind says what was refused about it (docs/research/settings.md).
type SandboxBlockedName struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Count uint64 `json:"count"`
}
