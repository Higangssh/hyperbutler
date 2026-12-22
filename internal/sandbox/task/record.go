// Package task holds the parts of an unattended sandbox task (ADR 0014, phase 1) that need
// no VM and no pipe: its record and output on disk, what a new connection repeats, the text
// that `task logs` prints, the command as it may be stored, the two scripts that run in the
// guest, and the clock of its time limit.
//
// # Trust
//
// The guest is hostile, and the output and the exit code are its claims. The files are the
// user's own, but a crash or the user can leave anything in them, so they are read strictly.
package task

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

// State says where a task is.
type State string

// The states. Every one but Running is an end.
const (
	Running     State = "running"
	Exited      State = "exited"
	Stopped     State = "stopped"
	TimeLimit   State = "time-limit"
	Interrupted State = "interrupted"
	NotStarted  State = "not-started"
)

// Reason says what ended under an Interrupted task.
type Reason string

// The reasons.
const (
	SessionStopped      Reason = "session-stopped"
	VMEnded             Reason = "vm-ended"
	ManagerEnded        Reason = "manager-ended"
	WindowsSessionEnded Reason = "windows-session-ended"
	TerminalLost        Reason = "terminal-lost"
	Unreachable         Reason = "unreachable"
)

// The limits a task may have; 0 is none.
const (
	MinLimit = time.Minute
	MaxLimit = 168 * time.Hour
)

const (
	maxRecord = 1 << 20
	// maxNumber fits the nine digits that a file name may hold.
	maxNumber  = 999_999_999
	maxDetail  = 4096
	maxEnvName = 256
	// maxCommand is above the 64 KiB a request may have, since a redacted argument can be
	// longer than it was. JSON makes six bytes of one at worst, which still fits maxRecord.
	maxCommand = 128 << 10
	// maxCount is the largest number every JSON reader keeps exact.
	maxCount = 1 << 53
)

// Record is what survives the manager: one task's file in the sandbox folder.
type Record struct {
	Session string `json:"session"`
	Task    int    `json:"task"`
	State   State  `json:"state"`
	// Reason is set for Interrupted, and only then.
	Reason Reason `json:"reason,omitempty"`
	// Detail is one line for the user. The guest's words in it are escaped.
	Detail string `json:"detail,omitempty"`
	// Command is what RedactCommand returned.
	Command []string `json:"command"`
	// EnvNames has the names of the user's variables, never a value.
	EnvNames []string  `json:"envNames"`
	Started  time.Time `json:"started"`
	// Ended is zero while the task runs, and when nobody saw the end.
	Ended time.Time `json:"ended,omitzero"`
	// RanSeconds counts the seconds the PC was awake (Clock).
	RanSeconds   int64 `json:"ranSeconds"`
	LimitSeconds int64 `json:"limitSeconds"`
	// OutputBytes and OutputDropped are Output.Counts.
	OutputBytes   int64 `json:"outputBytes"`
	OutputDropped int64 `json:"outputDropped"`
	// OutputGap says output may be missing or repeated (Replay).
	OutputGap bool `json:"outputGap"`
	// ExitCode is set for Exited, and only then. It is the guest's claim, so any number.
	ExitCode *int32 `json:"exitCode,omitempty"`
}

// ParseRecord reads and checks a record.
func ParseRecord(b []byte) (*Record, error) {
	if len(b) > maxRecord {
		return nil, errors.New("too large")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var r Record
	if err := d.Decode(&r); err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one JSON value")
	}
	if r.EnvNames == nil {
		r.EnvNames = []string{}
	}
	if err := r.check(); err != nil {
		return nil, err
	}
	return &r, nil
}

func (r *Record) encode() ([]byte, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	c := *r
	if c.EnvNames == nil {
		c.EnvNames = []string{}
	}
	b, err := json.Marshal(&c)
	if err == nil && len(b) > maxRecord {
		err = errors.New("too large")
	}
	return b, err
}

func (r *Record) check() error {
	if err := checkTask(r.Session, r.Task); err != nil {
		return err
	}
	switch r.State {
	case Running, Exited, Stopped, TimeLimit, Interrupted, NotStarted:
	default:
		return fmt.Errorf("state %q", r.State)
	}
	switch r.Reason {
	case SessionStopped, VMEnded, ManagerEnded, WindowsSessionEnded, TerminalLost, Unreachable:
		if r.State != Interrupted {
			return fmt.Errorf("a reason in state %q", r.State)
		}
	case "":
		if r.State == Interrupted {
			return errors.New("interrupted without a reason")
		}
	default:
		return fmt.Errorf("reason %q", r.Reason)
	}
	if (r.ExitCode != nil) != (r.State == Exited) {
		return fmt.Errorf("an exit code belongs to %q alone, this is %q", Exited, r.State)
	}
	if len(r.Detail) > maxDetail || !plainText(r.Detail) {
		return errors.New("detail is too long or not plain text")
	}
	if len(r.Command) == 0 || len(r.Command) > MaxArgs {
		return fmt.Errorf("a command of %d arguments", len(r.Command))
	}
	size := 0
	for _, a := range r.Command {
		if size += len(a); size > maxCommand || !utf8.ValidString(a) {
			return errors.New("the command is too long or not UTF-8")
		}
	}
	if len(r.EnvNames) > MaxEnv {
		return fmt.Errorf("%d variables", len(r.EnvNames))
	}
	for _, n := range r.EnvNames {
		if err := checkEnvName(n); err != nil {
			return err
		}
	}
	if r.Started.IsZero() {
		return errors.New("no start time")
	}
	if r.State == Running && !r.Ended.IsZero() {
		return errors.New("running, but with an end")
	}
	if r.RanSeconds < 0 || r.RanSeconds > maxCount {
		return fmt.Errorf("ran %d seconds", r.RanSeconds)
	}
	if l := r.LimitSeconds; l != 0 && (l < int64(MinLimit/time.Second) || l > int64(MaxLimit/time.Second)) {
		return fmt.Errorf("a limit of %d seconds", l)
	}
	if r.OutputDropped < 0 || r.OutputDropped > r.OutputBytes || r.OutputBytes > maxCount {
		return fmt.Errorf("%d of %d output bytes dropped", r.OutputDropped, r.OutputBytes)
	}
	return nil
}

// sessionPattern takes every name the manager does, and '.' and '_' too.
const sessionPattern = `[a-z0-9][a-z0-9._-]{0,31}`

var sessionRE = regexp.MustCompile(`^` + sessionPattern + `$`)

func checkTask(session string, n int) error {
	if !sessionRE.MatchString(session) {
		return fmt.Errorf("session name %q", session)
	}
	if n < 1 || n > maxNumber {
		return fmt.Errorf("task number %d", n)
	}
	return nil
}

func checkEnvName(n string) error {
	if n == "" || len(n) > maxEnvName || strings.Contains(n, "=") || !plainText(n) {
		return errors.New("a variable's name is empty, too long or not plain text")
	}
	return nil
}

func plainText(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool { return !plain(r) })
}
