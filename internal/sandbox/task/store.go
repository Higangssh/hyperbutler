package task

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// keptTasks is how many ended tasks a session keeps.
const keptTasks = 10

// Store keeps tasks in the sandbox folder, next to the sessions' own records. The files are
// flat, and none ends in .json, which would make it a session's.
type Store struct {
	dir string
	// patience is how long Save waits for a record that another program holds open.
	patience time.Duration
	// saving has a *sync.Mutex for each record's path. It keeps two saves of one task off its
	// one temporary file, and lets no task wait for another's.
	saving sync.Map
}

// NewStore returns the store on dir, which exists and is private to the user.
func NewStore(dir string) *Store { return &Store{dir: dir, patience: 5 * time.Second} }

// The kinds of files a task has.
const (
	kindRecord = "task"
	kindTemp   = "tmp" // a record being written, or what a crash left of one
	kindFacts  = "facts"
	kindTemp2  = "facts-tmp" // the same for the facts
	kindOutput = "out"
)

// file is a task's file by its name. off is an output file's first byte.
type file struct {
	session string
	task    int
	kind    string
	off     int64
}

// A session's own name can look like a task's file: in "x.task-1.task-2.task" the session is
// "x.task-1". What follows the last ".task-N." has no dot, so a name reads one way only.
var fileRE = regexp.MustCompile(`^(` + sessionPattern + `)\.task-([1-9][0-9]{0,8})\.(?:(task|tmp|facts|facts-tmp)|out-(0|[1-9][0-9]{0,18}))$`)

func parseFile(name string) (file, bool) {
	m := fileRE.FindStringSubmatch(name)
	if m == nil {
		return file{}, false
	}
	f := file{session: m[1], kind: m[3]}
	var err error
	if f.task, err = strconv.Atoi(m[2]); err != nil {
		return file{}, false
	}
	if f.kind == "" {
		f.kind = kindOutput
		if f.off, err = strconv.ParseInt(m[4], 10, 64); err != nil {
			return file{}, false
		}
	}
	return f, true
}

func (f file) name() string {
	n := fmt.Sprintf("%s.task-%d.%s", f.session, f.task, f.kind)
	if f.kind == kindOutput {
		n += "-" + strconv.FormatInt(f.off, 10)
	}
	return n
}

func (s *Store) path(f file) string { return filepath.Join(s.dir, f.name()) }

// files lists the tasks' files: a session's, or everybody's for "".
func (s *Store) files(session string) ([]file, error) {
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var out []file
	for _, e := range ents {
		name := e.Name()
		if runtime.GOOS == "windows" {
			name = strings.Map(lowerASCII, name) // it opens the same file
		}
		if f, ok := parseFile(name); ok && !e.IsDir() && (session == "" || f.session == session) {
			out = append(out, f)
		}
	}
	return out, nil
}

// lowerASCII leaves other letters alone: strings.ToLower makes a "k" of the Kelvin sign, which
// Windows does not.
func lowerASCII(r rune) rune {
	if r >= 'A' && r <= 'Z' {
		return r + 'a' - 'A'
	}
	return r
}

// filesOf lists one session's files.
func (s *Store) filesOf(session string) ([]file, error) {
	if err := checkTask(session, 1); err != nil {
		return nil, err
	}
	return s.files(session)
}

// Save writes r atomically: a crash or a power cut leaves the old record or the new one. It
// waits up to 5 s for a virus scanner or a reader that has the old one open.
func (s *Store) Save(r *Record) error {
	b, err := r.encode()
	if err != nil {
		return fmt.Errorf("the record of task %d in %q: %w", r.Task, r.Session, err)
	}
	return s.write(file{session: r.Session, task: r.Task, kind: kindRecord}, kindTemp, b)
}

// SaveFacts writes what Facts.Encode returned for a task, as Save does.
func (s *Store) SaveFacts(session string, n int, b []byte) error {
	if err := checkTask(session, n); err != nil {
		return err
	}
	return s.write(file{session: session, task: n, kind: kindFacts}, kindTemp2, b)
}

func (s *Store) write(to file, temp string, b []byte) error {
	path := s.path(to)
	mu, _ := s.saving.LoadOrStore(path, new(sync.Mutex))
	mu.(*sync.Mutex).Lock()
	defer mu.(*sync.Mutex).Unlock()
	tmp := s.path(file{session: to.session, task: to.task, kind: temp})
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // G304: a checked name in the user's own sandbox folder
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		for t0 := time.Now(); ; time.Sleep(50 * time.Millisecond) {
			if err = os.Rename(tmp, path); err == nil || !inUse(err) || time.Since(t0) >= s.patience {
				break
			}
		}
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// LoadFacts reads a task's facts. The error is fs.ErrNotExist if there are none.
func (s *Store) LoadFacts(session string, n int) (*Facts, error) {
	if err := checkTask(session, n); err != nil {
		return nil, err
	}
	b, err := readSmall(s.path(file{session: session, task: n, kind: kindFacts}), maxFacts)
	if err != nil {
		return nil, err
	}
	f, err := ParseFacts(b)
	if err == nil && (f.Session != session || f.Task != n) {
		err = fmt.Errorf("it is about task %d in %q", f.Task, f.Session)
	}
	if err != nil {
		return nil, err
	}
	return f, nil
}

func readSmall(path string, limit int64) ([]byte, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if fi.Size() > limit {
		return nil, errors.New("too large")
	}
	return os.ReadFile(path) //nolint:gosec // G304: a checked name in the user's own sandbox folder
}

// Load reads the records of a session, or of all of them for "", sorted by session and
// number. A record that cannot be read is reported and skipped.
func (s *Store) Load(session string) ([]*Record, []error) {
	files, err := s.files(session)
	if err != nil {
		return nil, []error{err}
	}
	var out []*Record
	var errs []error
	for _, f := range files {
		if f.kind != kindRecord {
			continue
		}
		r, err := s.read(f)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", s.path(f), err))
			continue
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b *Record) int {
		return cmp.Or(cmp.Compare(a.Session, b.Session), cmp.Compare(a.Task, b.Task))
	})
	return out, errs
}

func (s *Store) read(f file) (*Record, error) {
	b, err := readSmall(s.path(f), maxRecord)
	if err != nil {
		return nil, err
	}
	r, err := ParseRecord(b)
	if err != nil {
		return nil, err
	}
	if r.Session != f.session || r.Task != f.task {
		return nil, fmt.Errorf("it is the record of task %d in %q", r.Task, r.Session)
	}
	return r, nil
}

// Next returns the number of a session's next task. It goes by the files' names, so a task
// whose record is broken keeps its number, and Trim never removes the newest.
func (s *Store) Next(session string) (int, error) {
	files, err := s.filesOf(session)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, f := range files {
		n = max(n, f.task)
	}
	if n >= maxNumber {
		return 0, fmt.Errorf("the session %q has no task numbers left", session)
	}
	return n + 1, nil
}

// Trim removes all but the newest ended tasks of a session, and returns the numbers of those
// it removed. A task without a readable record counts as ended, or its output would stay for as
// long as the session.
func (s *Store) Trim(session string) ([]int, error) {
	files, err := s.filesOf(session)
	if err != nil {
		return nil, err
	}
	recs, _ := s.Load(session)
	var ended []int
	for _, f := range files {
		running := slices.ContainsFunc(recs, func(r *Record) bool { return r.Task == f.task && r.State == Running })
		if !running && !slices.Contains(ended, f.task) {
			ended = append(ended, f.task)
		}
	}
	slices.Sort(ended)
	old := ended[:max(0, len(ended)-keptTasks)]
	return old, s.remove(slices.DeleteFunc(files, func(f file) bool { return !slices.Contains(old, f.task) }))
}

// RemoveSession removes every file of a session's tasks. Their outputs must be closed.
func (s *Store) RemoveSession(session string) error {
	files, err := s.filesOf(session)
	if err != nil {
		return err
	}
	return s.remove(files)
}

func (s *Store) remove(files []file) error {
	var errs []error
	for _, f := range files {
		if err := os.Remove(s.path(f)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Strays returns the sessions that have task files but that known does not know. The caller
// must not remove them while a session's own record could not be read.
func (s *Store) Strays(known func(session string) bool) ([]string, error) {
	files, err := s.files("")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range files {
		if !slices.Contains(out, f.session) && !known(f.session) {
			out = append(out, f.session)
		}
	}
	return out, nil
}
