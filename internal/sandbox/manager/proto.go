// Package manager runs a user's agent sandbox sessions (ADR 0009, "Sessions and disks"):
// one background process, apart from the Docker engine, that holds each session's VM,
// network and review cache, and that the `hyperbutler sandbox` commands talk to over a
// pipe only this user can open. It starts with the first session and ends some minutes
// after the last one stopped; a session's disk and record stay until it is removed.
//
// Keeping it out of the Docker engine's process means a session needs no Docker VM and
// the engine's memory (REQ-MEM-001) does not carry a review of a thousand files.
package manager

import (
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/task"
)

// Op names a request.
type Op string

// The requests. Two go on after their reply: OpTerm's connection then carries a terminal's
// ctl frames, unread here, and OpDiff's waits for OpPrinted.
const (
	OpRun    Op = "run"
	OpStart  Op = "start"
	OpStop   Op = "stop"
	OpRemove Op = "rm"
	OpList   Op = "ls"
	OpDiff   Op = "diff"
	// OpPrinted follows OpDiff's reply on the same connection, once the client has printed
	// it: only then is it a review that can be applied. Review is that reply's ID. A
	// client that did not wait for the reply cannot name it, unless it has read the same
	// changes before. `diff --json` sends it before it prints: its document ends with the ID,
	// which nobody has who did not get the rest.
	OpPrinted Op = "printed"
	// OpApply writes from the last review that was printed to a console.
	OpApply Op = "apply"
	// OpApplyReview writes from the review with the ID in Review. It is no field of OpApply:
	// an older manager would ignore that and write whatever it holds.
	OpApplyReview Op = "apply-review"
	OpCommits     Op = "commits"
	OpAllow       Op = "allow"
	OpBlocked     Op = "blocked"
	OpTerm        Op = "term"
	// OpPing says which manager this is. The connection then takes one more request, and the
	// manager does not end by itself before that.
	OpPing Op = "ping"
	// OpQuitIfIdle ends the manager, unless a session runs or it serves another client: then
	// the reply is an error with the running Sessions, and the connection takes one more
	// request.
	OpQuitIfIdle Op = "quit-if-idle"
	// OpQuit ends the manager and every running session (uninstall, an upgrade).
	OpQuit Op = "quit"

	// Background tasks (ADR 0014). They are no fields of the requests above: an older manager
	// would ignore those, make the session and never start the task.

	// OpTaskRun is OpRun and OpTaskStart in one. The session is always kept.
	OpTaskRun Op = "task-run"
	// OpTaskStart starts a task in a running session. The reply comes when the session has
	// taken the command, or has refused it: the task's state is then not-started, and that is
	// no error. With an error and a task, nobody knows whether it runs.
	OpTaskStart Op = "task-start"
	// OpTaskList lists the tasks of the session Name, or of all of them.
	OpTaskList Op = "task-ls"
	// OpTaskGet returns a task's record, after its end if that comes within WaitMS.
	OpTaskGet Op = "task-get"
	// OpTaskOutput returns a piece of a task's output, after waiting up to WaitMS for one.
	OpTaskOutput Op = "task-output"
	// OpTaskStop ends a task's program and leaves the session.
	OpTaskStop Op = "task-stop"
	// OpTaskRecord returns a task's record with its Facts. If the task has just ended, it waits up
	// to WaitMS until they are complete.
	OpTaskRecord Op = "task-record"
)

// Protocol is the number that this manager answers a ping with. It goes up when a request is
// added, or something in a reply that a client cannot do without (Request.Needs): a manager
// refuses a request that it does not know, and ignores a field that it does not know. The
// manager of v0.4 gives none, which reads as 0. 1 added the tasks and the review IDs, 2 what
// `--json` prints: About, Removed, Commit, Log, LogMore, Allow, and Named and Reason of an
// Outcome. 3 added OpTaskRecord, 4 the credentials (NeedsCredentials), 5 the requests of MCP
// clients (Request.MCP).
const Protocol = 5

// NeedsCredentials is Request.Needs of a request with a credential: an older manager would ignore
// it, and start the session with the provider's host open.
const NeedsCredentials = 4

// needsMCP is what a request with a Caller needs: an older manager would take it for the user's.
const needsMCP = 5

// needs is the lowest protocol of a manager that knows the request.
func (op Op) needs() int {
	switch op {
	case OpApplyReview, OpQuitIfIdle, OpTaskRun, OpTaskStart, OpTaskList, OpTaskGet, OpTaskOutput, OpTaskStop:
		return 1
	case OpTaskRecord:
		return 3
	}
	return 0
}

// Request is one JSON line from the client.
type Request struct {
	Op   Op     `json:"op"`
	Name string `json:"name,omitempty"`

	// Needs is the lowest protocol of a manager whose reply has what this client reads. It is
	// not sent: Do refuses instead, before anything has happened.
	Needs int `json:"-"`

	// MCP, if set, says that the request is an MCP client's (mcp.go).
	MCP *Caller `json:"mcp,omitempty"`
	// dirID is the ID of Dir's folder, once admit has found it.
	dirID string

	// OpRun.
	Dir      string   `json:"dir,omitempty"`
	Kept     bool     `json:"kept,omitempty"`
	Mode     string   `json:"mode,omitempty"`
	Allow    []string `json:"allow,omitempty"` // and OpAllow
	Include  []string `json:"include,omitempty"`
	MemoryMB int      `json:"memoryMB,omitempty"`
	CPUs     int      `json:"cpus,omitempty"`
	DiskSize uint64   `json:"diskSize,omitempty"`
	// LargeOK copies a project over the size limits.
	LargeOK bool `json:"largeOK,omitempty"`

	// OpRun, OpTaskRun and OpStart (ADR 0015).
	// Credentials are the names of stored ones. Without them, OpStart attaches those that the
	// session had, unless NoCredentials is set.
	Credentials   []string `json:"credentials,omitempty"`
	NoCredentials bool     `json:"noCredentials,omitempty"`
	// CredentialRequests limits the model requests until the VM ends, 0 for no limit. nil is the
	// number that the session had, or the default.
	CredentialRequests *int64 `json:"credentialRequests,omitempty"`
	// Proxy and NoProxy are what a credential's requests go through, as the command that starts
	// the VM finds it. They can have a password, and are saved nowhere.
	Proxy   string `json:"proxy,omitempty"`
	NoProxy string `json:"noProxy,omitempty"`

	// OpStop and OpRemove: end it even though it has changes nobody applied.
	Discard bool `json:"discard,omitempty"`

	// OpDiff.
	// StatOnly asks for the list alone, which is no review. With MCP nothing is, and only the
	// changes in Paths come back, if there are any.
	StatOnly bool `json:"statOnly,omitempty"`

	// OpPrinted: the diff went to a console, where a person could read it. Anything else can
	// be applied only by its ID.
	Console bool `json:"console,omitempty"`

	// OpPrinted and OpApplyReview.
	Review string `json:"review,omitempty"`

	// OpApply and OpApplyReview: paths from the review, or All of them but the risky ones.
	Paths []string `json:"paths,omitempty"`
	All   bool     `json:"all,omitempty"`
	// Confirmed says that a person said yes at a console. OpApply, OpApplyReview and OpCommits
	// need it for a session that an MCP client made (Reply.Confirm).
	Confirmed bool `json:"confirmed,omitempty"`

	// OpCommits.
	Branch string `json:"branch,omitempty"`

	// OpTerm. OpTaskRun and OpTaskStart take Argv and Env (NAME=value) too. OpRun only checks them
	// against its Credentials: the OpTerm that follows it would refuse them.
	Attach string   `json:"attach,omitempty"`
	Argv   []string `json:"argv,omitempty"`
	Env    []string `json:"env,omitempty"`
	Cols   uint16   `json:"cols,omitempty"`
	Rows   uint16   `json:"rows,omitempty"`

	// OpTaskRun and OpTaskStart: the task's time limit, 0 for none.
	LimitSeconds int64 `json:"limitSeconds,omitempty"`
	// AllowSleep lets the PC go to sleep while the task runs. Without a limit it always may.
	AllowSleep bool `json:"allowSleep,omitempty"`
	// AcceptJobBound starts the task even if the manager is JobBound.
	AcceptJobBound bool `json:"acceptJobBound,omitempty"`

	// OpTaskGet, OpTaskOutput, OpTaskStop and OpTaskRecord: the task's number, 0 for the newest.
	Task int `json:"task,omitempty"`
	// OpTaskGet, OpTaskOutput and OpTaskRecord wait for at most 25 s; the client asks again.
	WaitMS int64 `json:"waitMS,omitempty"`
	// OpTaskOutput: where to read from, in all that the task printed.
	Offset int64 `json:"offset,omitempty"`
}

// Caller marks a request that `hyperbutler mcp` makes for its client.
type Caller struct {
	// Server is that process, by a random ID of 32 hex digits. The model requests of all sessions
	// that it makes count together.
	Server string `json:"server"`
	// Folders are the ones that the user listed. A project is one of them, never one below.
	Folders []string `json:"folders"`
}

// Reply is one JSON line to the client: any number with Progress, then one without. Text
// that came from the guest is escaped before it gets here.
type Reply struct {
	Progress string `json:"progress,omitempty"`
	Error    string `json:"error,omitempty"`

	Protocol int `json:"protocol,omitempty"` // OpPing
	// JobBound (OpPing) says that the manager is in a job object that did not let it go, so it
	// can end with the program that started it.
	JobBound bool `json:"jobBound,omitempty"`

	Session  *Info  `json:"session,omitempty"`  // OpRun, OpStart
	Sessions []Info `json:"sessions,omitempty"` // OpList, OpQuitIfIdle
	// About is the session after a request about one that is there already. It is not Session,
	// which an older client takes for a session that has just started.
	About   *Info     `json:"about,omitempty"`
	Removed bool      `json:"removed,omitempty"` // OpStop, OpRemove: the session is deleted
	Skipped []Skipped `json:"skipped,omitempty"` // OpRun
	Files   int       `json:"files,omitempty"`   // OpRun
	Bytes   int64     `json:"bytes,omitempty"`   // OpRun

	Items    []DiffItem `json:"items,omitempty"`    // OpDiff
	Review   string     `json:"review,omitempty"`   // OpDiff: the review's ID; none for StatOnly
	Outcomes []Outcome  `json:"outcomes,omitempty"` // OpApply, OpApplyReview
	// Confirm comes with the error for a request that is not Confirmed. Review is then the one that
	// an apply would have written.
	Confirm bool `json:"confirm,omitempty"`

	Branch  string `json:"branch,omitempty"`  // OpCommits
	Commits string `json:"commits,omitempty"` // OpCommits: git's words
	// OpCommits: the commit that the branch is at now, its newest commits that the project's
	// HEAD does not have, and whether there are more, or git could not list them.
	Commit  string   `json:"commit,omitempty"`
	Log     []Commit `json:"log,omitempty"`
	LogMore bool     `json:"logMore,omitempty"`

	Allow []string `json:"allow,omitempty"` // OpAllow: all that the session may reach besides its mode's list

	Blocked     []Blocked `json:"blocked,omitempty"`
	BlockedLost uint64    `json:"blockedLost,omitempty"`

	Terminal string `json:"terminal,omitempty"` // OpTerm: the ID `attach` takes to come back

	Task   *task.Record   `json:"task,omitempty"`   // OpTaskRun, OpTaskStart, OpTaskGet, OpTaskStop
	Tasks  []*task.Record `json:"tasks,omitempty"`  // OpTaskList, by session and number
	Output *OutputChunk   `json:"output,omitempty"` // OpTaskOutput
	Facts  *task.Facts    `json:"facts,omitempty"`  // OpTaskRecord
}

// OutputChunk is a piece of a task's output as the session printed it, unescaped. It is what
// task.Chunk is: Data starts at the offset At, which is above the one asked for if the bytes
// in between are not kept, and nothing will follow End once Done is set.
type OutputChunk struct {
	Start int64  `json:"start"`
	End   int64  `json:"end"`
	At    int64  `json:"at"`
	Data  []byte `json:"data,omitempty"`
	Done  bool   `json:"done,omitempty"`
}

// Info describes one session.
type Info struct {
	Name     string    `json:"name"`
	Dir      string    `json:"dir"`
	Running  bool      `json:"running"`
	Kept     bool      `json:"kept"`
	Mode     string    `json:"mode"`
	MemoryMB int       `json:"memoryMB"`
	Created  time.Time `json:"created"`
	// Credentials are the names of those that the session has, or had when it last ran.
	Credentials []string `json:"credentials,omitempty"`
	// CredentialsLost says that it had some, and an older manager lost their names.
	CredentialsLost bool `json:"credentialsLost,omitempty"`
	// MCP says that an MCP client made it.
	MCP bool `json:"mcp,omitempty"`
	// Task is the session's newest task.
	Task *task.Record `json:"task,omitempty"`
}

// Skipped is a project file left out of the copy.
type Skipped struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// DiffItem is one change in a review. Shown and Text are escaped.
type DiffItem struct {
	Path    string `json:"path"` // what `sandbox apply --path` takes; escaped when not plain
	Shown   string `json:"shown"`
	Kind    string `json:"kind"` // added, modified, deleted
	Risk    string `json:"risk,omitempty"`
	Refused string `json:"refused,omitempty"`
	Added   int    `json:"added,omitempty"`
	Removed int    `json:"removed,omitempty"`
	Binary  bool   `json:"binary,omitempty"`
	Text    string `json:"text,omitempty"`
	// Unshown says Text does not hold the whole change, so `apply --all` leaves it out.
	Unshown bool `json:"unshown,omitempty"`
	// Conflict says the file changed on this computer since the copy.
	Conflict bool `json:"conflict,omitempty"`
}

// Outcome is what apply did to one path. Error says in words why it was not applied, and Reason
// in one of the words below.
type Outcome struct {
	Path string `json:"path"` // for a person: a long one is cut
	// Named is the path as DiffItem.Path or Request.Paths has it.
	Named  string `json:"named,omitempty"`
	Error  string `json:"error,omitempty"`
	Reason Reason `json:"reason,omitempty"`
}

// Reason is why a change was not applied.
type Reason string

// The reasons. A script matches on them (docs/research/settings.md).
const (
	ReasonRefused     Reason = "refused"         // it can never be applied: DiffItem.Refused
	ReasonApplied     Reason = "already-applied" // an apply since the review wrote the same
	ReasonStale       Reason = "stale"           // an apply since the review wrote another version
	ReasonRisk        Reason = "risk"            // --all leaves it out: DiffItem.Risk
	ReasonNotShown    Reason = "not-shown"       // --all leaves it out: DiffItem.Unshown
	ReasonNotInReview Reason = "not-in-review"   // no such path
	ReasonConflict    Reason = "conflict"        // the file changed on this computer since the copy
	ReasonCollision   Reason = "collision"       // Windows takes its name for another file's
	ReasonFailed      Reason = "failed"          // it could not be written
)

// Commit is a commit that the session made. Its Subject is escaped.
type Commit struct {
	Commit  string `json:"commit"`
	Subject string `json:"subject"`
}

// Blocked is a name or address the session asked for and did not get; Name is escaped.
type Blocked struct {
	Name  string `json:"name"`
	Kind  string `json:"kind"`
	Count uint64 `json:"count"`
}

// A session's name goes on the command line, in a file name and in a git branch.
var nameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// CheckName checks a session's name.
func CheckName(name string) error {
	if !nameRE.MatchString(name) {
		return fmt.Errorf("the session name %q must be 1 to 32 lower-case letters, digits and hyphens, starting with a letter or digit", name)
	}
	return nil
}

// ErrNoSession is a request for a session that does not exist.
var ErrNoSession = errors.New("no such session")
