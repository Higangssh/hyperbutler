package task

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"

	"github.com/Higangssh/hyperbutler/internal/sandbox/cred"
)

const (
	maxFacts = 16 << 20
	// maxEvents bounds the encoded size of the events alone. The network's tables and the list of
	// changed files always fit beside them.
	maxEvents = 8 << 20
	// The list of changed files is the guest's, so it is bounded in number and in bytes.
	maxChanged      = 10_000
	maxChangedBytes = 2 << 20
	maxNames        = 1024 // in one of the network's lists; a policy keeps 512
	maxName         = 2048 // of one name, escaped
	maxPath         = 32 << 10
	maxCredentials  = 16 // one for each provider at most
)

// Facts is what a task's Record leaves out of a list of tasks: what the session reached while the
// task ran, and what the user did with it from its start until the next one's. All of it was seen
// by this computer, but for Changed, and for Record.Detail if DetailClaimed.
type Facts struct {
	Session string `json:"session"`
	Task    int    `json:"task"`
	// Complete says that the task's end is in here. Without it, the network is as it was at the
	// last save, at most about a minute before the manager was killed.
	Complete bool `json:"complete"`
	// Mode is the network's. Allow is what the session could reach besides it when the task
	// started, and null if nobody knows.
	Mode  string   `json:"mode"`
	Allow []string `json:"allow"`
	// Others says that something besides the task may have used the network: a terminal was
	// opened, or an earlier task ran, since the VM started.
	Others bool `json:"others"`
	// Network is nil in the open mode, which checks nothing, and when nobody knows.
	Network *Network `json:"network,omitempty"`
	// Credentials are those of the session (ADR 0015), empty if it has none.
	Credentials []CredentialUse `json:"credentials,omitempty"`

	Allows  []AllowEvent `json:"allows,omitempty"`
	Applies []ApplyEvent `json:"applies,omitempty"`
	Fetches []FetchEvent `json:"fetches,omitempty"`
	// EventsLeftOut counts the events after those that had room.
	EventsLeftOut int64 `json:"eventsLeftOut,omitempty"`

	DetailClaimed bool `json:"detailClaimed,omitempty"`
	// Changed is nil if the session was not asked or did not answer.
	Changed *Changed `json:"changed,omitempty"`

	events int // the encoded size of the events
}

// CredentialUse is what the session did with one credential: while the task ran, and since its VM
// started.
type CredentialUse struct {
	Task    cred.Use `json:"task"`
	Session cred.Use `json:"session"`
}

// Network is what a dev or locked session asked for while the task ran.
type Network struct {
	Allowed        []NetName `json:"allowed"`
	AllowedLeftOut uint64    `json:"allowedLeftOut,omitempty"`
	Blocked        []NetName `json:"blocked"`
	BlockedLeftOut uint64    `json:"blockedLeftOut,omitempty"`
}

// NetName is a name and how often it was asked for. An allowed one has Port, 0 for a DNS question,
// and a refused one Kind. The name of a refused one is what the guest sent, escaped.
type NetName struct {
	Name  string    `json:"name"`
	Port  uint16    `json:"port,omitempty"`
	Kind  string    `json:"kind,omitempty"`
	Count uint64    `json:"count"`
	First time.Time `json:"first"`
	Last  time.Time `json:"last"`
}

// AllowEvent is one `sandbox allow`.
type AllowEvent struct {
	At      time.Time `json:"at"`
	Entries []string  `json:"entries"`
}

// ApplyEvent is one `sandbox apply` that wrote something.
type ApplyEvent struct {
	At     time.Time     `json:"at"`
	Review string        `json:"review"`
	Files  []AppliedFile `json:"files"`
	// LeftOut counts the files that had no more room.
	LeftOut int64 `json:"leftOut,omitempty"`
}

// AppliedFile is one file that an apply wrote or deleted.
type AppliedFile struct {
	Path string `json:"path"` // escaped
	Kind string `json:"kind"`
	// SHA256 is of what was written, in hex; a deleted file has none.
	SHA256 string `json:"sha256,omitempty"`
}

// FetchEvent is one `sandbox commits` that fetched something.
type FetchEvent struct {
	At     time.Time `json:"at"`
	Branch string    `json:"branch"`
	Commit string    `json:"commit"`
}

// Changed is the session's own list, from the end of the task, of the files that differ from the
// copy that it started with.
type Changed struct {
	Files   []ChangedFile `json:"files"`
	LeftOut int64         `json:"leftOut,omitempty"`
	bytes   int
}

// ChangedFile is one of them. Path is escaped.
type ChangedFile struct {
	Path string `json:"path"`
	Kind string `json:"kind"`
}

// Add adds a file, or counts it if there is no more room.
func (c *Changed) Add(path, kind string) {
	n := encodedSize(ChangedFile{path, kind})
	if len(c.Files) >= maxChanged || c.bytes+n > maxChangedBytes || len(path) > maxPath {
		c.LeftOut++
		return
	}
	c.bytes += n
	c.Files = append(c.Files, ChangedFile{path, kind})
}

func encodedSize(v any) int {
	b, err := json.Marshal(v)
	if err != nil {
		return maxFacts // these types always encode
	}
	return len(b) + 1
}

// room takes n bytes for an event, or counts it as left out.
func (f *Facts) room(n int) bool {
	if f.events+n > maxEvents {
		f.EventsLeftOut++
		return false
	}
	f.events += n
	return true
}

// AddAllow adds an event.
func (f *Facts) AddAllow(e AllowEvent) {
	if f.room(encodedSize(e)) {
		f.Allows = append(f.Allows, e)
	}
}

// AddApply adds an event, with as many of its files as there is room for.
func (f *Facts) AddApply(e ApplyEvent) {
	files := e.Files
	e.Files = []AppliedFile{}
	size := encodedSize(e) + 32 // for LeftOut
	for i, a := range files {
		n := encodedSize(a)
		if f.events+size+n > maxEvents {
			e.LeftOut += int64(len(files) - i)
			break
		}
		size += n
		e.Files = append(e.Files, a)
	}
	if f.room(size) {
		f.Applies = append(f.Applies, e)
	}
}

// AddFetch adds an event.
func (f *Facts) AddFetch(e FetchEvent) {
	if f.room(encodedSize(e)) {
		f.Fetches = append(f.Fetches, e)
	}
}

// ParseFacts reads and checks what Encode wrote.
func ParseFacts(b []byte) (*Facts, error) {
	if len(b) > maxFacts {
		return nil, errors.New("too large")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	var f Facts
	if err := d.Decode(&f); err != nil {
		return nil, err
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("more than one JSON value")
	}
	if err := f.check(); err != nil {
		return nil, err
	}
	for _, e := range f.Allows {
		f.events += encodedSize(e)
	}
	for _, e := range f.Applies {
		f.events += encodedSize(e)
	}
	for _, e := range f.Fetches {
		f.events += encodedSize(e)
	}
	return &f, nil
}

// Encode checks f and returns what SaveFacts takes.
func (f *Facts) Encode() ([]byte, error) {
	if err := f.check(); err != nil {
		return nil, err
	}
	b, err := json.Marshal(f)
	if err == nil && len(b) > maxFacts {
		err = errors.New("too large")
	}
	return b, err
}

var (
	wordRE   = regexp.MustCompile(`^[a-z][a-z-]{0,31}$`)
	reviewRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
	commitRE = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

func (f *Facts) check() error {
	if err := checkTask(f.Session, f.Task); err != nil {
		return err
	}
	if !wordRE.MatchString(f.Mode) {
		return fmt.Errorf("mode %q", f.Mode)
	}
	if f.EventsLeftOut < 0 || f.EventsLeftOut > maxCount {
		return fmt.Errorf("%d events left out", f.EventsLeftOut)
	}
	if err := checkTexts(f.Allow); err != nil {
		return err
	}
	if n := f.Network; n != nil {
		for i, l := range [][]NetName{n.Allowed, n.Blocked} {
			if len(l) > maxNames {
				return fmt.Errorf("%d names", len(l))
			}
			for _, e := range l {
				switch {
				case i == 0 && e.Name == "" || len(e.Name) > maxName || !plainText(e.Name): // a guest can ask for ""
					return errors.New("a name is empty, too long or not plain text")
				case i == 0 && e.Kind != "", i == 1 && (e.Port != 0 || !wordRE.MatchString(e.Kind)):
					return errors.New("a name is of no known kind")
				case e.Count == 0 || e.First.IsZero() || e.Last.IsZero():
					return errors.New("a name without a count or a time")
				}
			}
		}
	}
	if len(f.Credentials) > maxCredentials {
		return fmt.Errorf("%d credentials", len(f.Credentials))
	}
	for _, c := range f.Credentials {
		if err := errors.Join(c.Task.Check(), c.Session.Check()); err != nil {
			return err
		}
	}
	for _, e := range f.Allows {
		if e.At.IsZero() || len(e.Entries) == 0 {
			return errors.New("an allow without a time or an entry")
		}
		if err := checkTexts(e.Entries); err != nil {
			return err
		}
	}
	for _, e := range f.Applies {
		if e.At.IsZero() || !reviewRE.MatchString(e.Review) || e.LeftOut < 0 || e.LeftOut > maxCount {
			return errors.New("an apply without a time or a review")
		}
		for _, a := range e.Files {
			if err := checkFile(a.Path, a.Kind); err != nil {
				return err
			}
			if b, err := hex.DecodeString(a.SHA256); err != nil || len(b) != 0 && len(b) != 32 || (len(b) == 0) != (a.Kind == "deleted") {
				return errors.New("an applied file with a wrong hash")
			}
		}
	}
	for _, e := range f.Fetches {
		if e.At.IsZero() || !commitRE.MatchString(e.Commit) || e.Branch == "" || !plainText(e.Branch) {
			return errors.New("a fetch without a time, a branch or a commit")
		}
	}
	if c := f.Changed; c != nil {
		if len(c.Files) > maxChanged || c.LeftOut < 0 || c.LeftOut > maxCount {
			return fmt.Errorf("%d changed files, %d left out", len(c.Files), c.LeftOut)
		}
		for _, e := range c.Files {
			if err := checkFile(e.Path, e.Kind); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkTexts(l []string) error {
	for _, s := range l {
		if s == "" || !plainText(s) {
			return errors.New("an entry is empty or not plain text")
		}
	}
	return nil
}

func checkFile(path, kind string) error {
	if path == "" || len(path) > maxPath || !plainText(path) {
		return errors.New("a path is empty, too long or not plain text")
	}
	switch kind {
	case "added", "modified", "deleted":
		return nil
	}
	return fmt.Errorf("a file that was %q", kind)
}
