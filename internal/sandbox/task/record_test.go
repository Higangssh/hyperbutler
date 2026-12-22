package task

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func sample(session string, n int, st State) *Record {
	r := &Record{
		Session: session, Task: n, State: st,
		Command: []string{"codex", "exec", "fix <it>\n"}, EnvNames: []string{"OPENAI_API_KEY"},
		Started: time.Date(2026, 12, 22, 5, 32, 10, 0, time.UTC), RanSeconds: 842, LimitSeconds: 14400,
		OutputBytes: 48211, OutputDropped: 10,
	}
	switch st {
	case Running:
		return r
	case Exited:
		r.ExitCode = new(int32)
	case Interrupted:
		r.Reason = VMEnded
	}
	r.Ended = r.Started.Add(time.Hour)
	return r
}

func TestRecordCheck(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   State
		edit func(*Record)
		ok   bool
	}{
		{"running", Running, func(*Record) {}, true},
		{"exited", Exited, func(*Record) {}, true},
		{"a code only a liar gives", Exited, func(r *Record) { *r.ExitCode = -1 << 31 }, true},
		{"stopped", Stopped, func(*Record) {}, true},
		{"time limit", TimeLimit, func(*Record) {}, true},
		{"interrupted", Interrupted, func(*Record) {}, true},
		{"not started", NotStarted, func(r *Record) { r.Detail = `no such file: "x\u202e"` }, true},
		{"nobody saw the end", Interrupted, func(r *Record) { r.Ended = time.Time{} }, true},
		{"the clock was set back", Exited, func(r *Record) { r.Ended = r.Started.Add(-time.Hour) }, true},
		{"no limit, no variables", Running, func(r *Record) { r.LimitSeconds, r.EnvNames = 0, nil }, true},

		{"unknown state", "paused", func(*Record) {}, false},
		{"no state", "", func(*Record) {}, false},
		{"unknown reason", Interrupted, func(r *Record) { r.Reason = "bored" }, false},
		{"interrupted without a reason", Interrupted, func(r *Record) { r.Reason = "" }, false},
		{"stopped with a reason", Stopped, func(r *Record) { r.Reason = VMEnded }, false},
		{"exited without a code", Exited, func(r *Record) { r.ExitCode = nil }, false},
		{"stopped with a code", Stopped, func(r *Record) { r.ExitCode = new(int32) }, false},
		{"running with an end", Running, func(r *Record) { r.Ended = r.Started }, false},
		{"a path as session", Running, func(r *Record) { r.Session = `..\x` }, false},
		{"task 0", Running, func(r *Record) { r.Task = 0 }, false},
		{"no command", Running, func(r *Record) { r.Command = nil }, false},
		{"too many arguments", Running, func(r *Record) { r.Command = make([]string, MaxArgs+1) }, false},
		{"a long command", Running, func(r *Record) { r.Command[0] = strings.Repeat("x", maxCommand) }, false},
		{"too many variables", Running, func(r *Record) { r.EnvNames = slices.Repeat([]string{"A"}, MaxEnv+1) }, false},
		{"a variable's value", Running, func(r *Record) { r.EnvNames = []string{"KEY=hunter2"} }, false},
		{"an escape in detail", Running, func(r *Record) { r.Detail = "\x1b[2J" }, false},
		{"a long detail", Running, func(r *Record) { r.Detail = strings.Repeat("x", maxDetail+1) }, false},
		{"no start", Running, func(r *Record) { r.Started = time.Time{} }, false},
		{"negative time", Running, func(r *Record) { r.RanSeconds = -1 }, false},
		{"a limit below a minute", Running, func(r *Record) { r.LimitSeconds = 59 }, false},
		{"a limit above a week", Running, func(r *Record) { r.LimitSeconds = 168*3600 + 1 }, false},
		{"more dropped than printed", Running, func(r *Record) { r.OutputDropped = r.OutputBytes + 1 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := sample("fix", 1, tc.st)
			tc.edit(r)
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			got, perr := ParseRecord(raw)
			_, eerr := r.encode()
			if (perr == nil) != tc.ok || (eerr == nil) != tc.ok {
				t.Fatalf("parse: %v, encode: %v, want ok %v", perr, eerr, tc.ok)
			}
			if tc.ok {
				if r.EnvNames == nil {
					r.EnvNames = []string{}
				}
				if !reflect.DeepEqual(got, r) {
					t.Fatalf("got %+v, want %+v", got, r)
				}
			}
		})
	}
}

func TestParseRecordStrict(t *testing.T) {
	good, err := sample("fix", 1, Running).encode()
	if err != nil {
		t.Fatal(err)
	}
	for name, in := range map[string]string{
		"empty": "", "cut": string(good[:len(good)/2]), "two": string(good) + string(good),
		"unknown field": strings.Replace(string(good), "{", `{"value":"x",`, 1),
		"too large":     string(good) + strings.Repeat(" ", maxRecord),
	} {
		if _, err := ParseRecord([]byte(in)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestLargestRecordFits: whatever RedactCommand returns can be saved, with everything else at
// its bound.
func TestLargestRecordFits(t *testing.T) {
	r := sample(strings.Repeat("s", 32), maxNumber, Interrupted)
	r.Detail = strings.Repeat("<", maxDetail)
	r.EnvNames = slices.Repeat([]string{strings.Repeat("&", maxEnvName)}, MaxEnv)
	for name, cmd := range map[string][]string{
		"control characters": {strings.Repeat("\x01", 64<<10)},
		"not UTF-8":          {strings.Repeat("\xffa", 32<<10)},
		"one long argument":  {strings.Repeat("a:b@ ", 13<<10)},
		"many secrets":       slices.Repeat([]string{strings.Repeat("a:b@,", 52)}, MaxArgs),
	} {
		r.Command = RedactCommand(cmd)
		b, err := r.encode()
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if _, err := ParseRecord(b); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestRecordHoldsNoKey: the file does not have a key, whatever part of the command it is in.
func TestRecordHoldsNoKey(t *testing.T) {
	const key = "sk-ant-" + "api03-AbCdEfGhIjKlMnOpQrStUv-_0123456789"
	r := sample("fix", 1, Running)
	for _, form := range []string{"%", "--key=%", "-k %", "A=%", "use % now", "\x1b[1;31;%\x1b[0m", "\xff%\xff", `{"k":"%"}`, "echo '%'|x", "a:%@h", "%/%"} {
		a := strings.ReplaceAll(form, "%", key)
		r.Command = RedactCommand([]string{"x", a, "--key", a, "-u", a, strings.Repeat(a+" ", 1000)})
		b, err := r.encode()
		if err != nil {
			t.Fatalf("%q: %v", form, err)
		}
		if strings.Contains(string(b), "sk-ant-") || strings.Contains(string(b), "AbCdEf") {
			t.Errorf("%q: %.300s", form, b)
		}
	}
}

func FuzzParseRecord(f *testing.F) {
	for _, st := range []State{Running, Exited, Interrupted} {
		b, err := sample("fix", 1, st).encode()
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		r, err := ParseRecord(in)
		if err != nil {
			return
		}
		b, err := r.encode()
		if err != nil {
			t.Fatalf("parsed, but cannot be saved: %v", err)
		}
		again, err := ParseRecord(b)
		if err != nil {
			t.Fatalf("saved, but cannot be parsed: %v", err)
		}
		b2, err := again.encode()
		if err != nil || string(b) != string(b2) {
			t.Fatalf("changed on the way:\n%s\n%s", b, b2)
		}
	})
}

func TestParseFile(t *testing.T) {
	for in, want := range map[string]file{
		"fix.task-1.task":            {"fix", 1, kindRecord, 0},
		"fix.task-12.tmp":            {"fix", 12, kindTemp, 0},
		"fix.task-1.out-0":           {"fix", 1, kindOutput, 0},
		"a-b_c.d.task-3.out-4194304": {"a-b_c.d", 3, kindOutput, 4194304},
		"x.task-1.task-2.task":       {"x.task-1", 2, kindRecord, 0},
		"x.task-1.task.task-2.out-7": {"x.task-1.task", 2, kindOutput, 7},
		"x.task-1.out-0.task-9.task": {"x.task-1.out-0", 9, kindRecord, 0},
	} {
		if got, ok := parseFile(in); !ok || got != want {
			t.Errorf("parseFile(%q) = %+v, %v", in, got, ok)
		}
	}
	for _, in := range []string{
		"", "fix.json", "x.task-1.json", ".task-1.task", "fix.task-0.task", "fix.task-01.task", "fix.task-1", "fix.task-1.",
		"fix.task-1.out-", "fix.task-1.out-00", "fix.task-1.out-9999999999999999999", "fix.task-1234567890.task", "fix.task--1.task",
		"Fix.task-1.task", "fix.task-1.TASK", "fix.task-1.task\n", "fix.task-1.task.tmp", strings.Repeat("s", 33) + ".task-1.task",
	} {
		if got, ok := parseFile(in); ok {
			t.Errorf("parseFile(%q) = %+v", in, got)
		}
	}
}

// FuzzParseFile: a name that parses is the one name of its file, so no two sessions share one,
// and none can be taken for a session's own record.
func FuzzParseFile(f *testing.F) {
	f.Add("x.task-1.task-2.task")
	f.Add("fix.task-3.out-4194304")
	f.Fuzz(func(t *testing.T, in string) {
		p, ok := parseFile(in)
		if !ok {
			return
		}
		if p.name() != in || checkTask(p.session, p.task) != nil || filepath.Base(in) != in || filepath.Ext(in) == ".json" {
			t.Fatalf("%q parsed as %+v", in, p)
		}
	})
}

func TestStore(t *testing.T) {
	s := NewStore(t.TempDir())
	write := func(name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.Next("x"); n != 1 || err != nil {
		t.Fatalf("the first number is %d, %v", n, err)
	}
	// "x" and a session named like one of its tasks.
	for n := range 13 {
		st := Exited
		if n == 1 {
			st = Running // task 2: old, and still running
		}
		if err := s.Save(sample("x", n+1, st)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Save(sample("x.task-1", 1, Running)); err != nil {
		t.Fatal(err)
	}
	r := sample("x.task-1", 1, Stopped)
	if err := s.Save(r); err != nil { // over the first
		t.Fatal(err)
	}
	write("x.json", "{}")
	write("x.task-1.out-0", "old")
	write("x.task-2.out-0", "kept")
	write("x.task-3.tmp", "a crash left this")
	write("x.task-14.task", "broken")
	write("x.task-13.task", `{"session":"x"}`)
	moved, err := sample("y", 1, Running).encode()
	if err != nil {
		t.Fatal(err)
	}
	write("x.task-12.task", string(moved))

	if got, errs := s.Load("x.task-1"); len(errs) != 0 || len(got) != 1 || !reflect.DeepEqual(got[0], r) {
		t.Fatalf("x.task-1: %+v, %v", got, errs)
	}
	recs, errs := s.Load("")
	if len(recs) != 12 || len(errs) != 3 {
		t.Fatalf("%d records, errors %v", len(recs), errs)
	}
	if recs[0].Session != "x" || recs[10].Task != 11 || recs[11].Session != "x.task-1" {
		t.Fatal("not sorted by session and number")
	}
	if n, err := s.Next("x"); n != 15 || err != nil {
		t.Fatalf("the next number is %d, %v; a broken record keeps its own", n, err)
	}

	// 13 ended tasks and a running one: 1, 3 and 4 go.
	if old, err := s.Trim("x"); err != nil || !slices.Equal(old, []int{1, 3, 4}) {
		t.Fatalf("Trim: %v, %v", old, err)
	}
	want := []string{"x.json", "x.task-1.task-1.task", "x.task-2.out-0"}
	for _, n := range []string{"2", "5", "6", "7", "8", "9", "10", "11", "12", "13", "14"} {
		want = append(want, "x.task-"+n+".task")
	}
	slices.Sort(want)
	if got := names(t, s.dir); !slices.Equal(got, want) {
		t.Fatalf("after Trim:\n%v\nwant\n%v", got, want)
	}

	if got, err := s.Strays(func(n string) bool { return n == "x" }); err != nil || !slices.Equal(got, []string{"x.task-1"}) {
		t.Fatalf("strays %v, %v", got, err)
	}
	for _, bad := range []string{"", "..", "X"} {
		if _, err := s.Trim(bad); err == nil || s.RemoveSession(bad) == nil {
			t.Fatalf("took the session name %q", bad)
		}
	}
	if err := s.RemoveSession("x"); err != nil {
		t.Fatal(err)
	}
	if got := names(t, s.dir); !slices.Equal(got, []string{"x.json", "x.task-1.task-1.task"}) {
		t.Fatalf("after RemoveSession: %v", got)
	}
}

// TestSaveHeldRecord: a virus scanner or a reader that holds the old record for a while does
// not cost the task its end, nor keep another task's record waiting.
func TestSaveHeldRecord(t *testing.T) {
	s := NewStore(t.TempDir())
	if err := s.Save(sample("x", 1, Running)); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(filepath.Join(s.dir, "x.task-1.task"))
	if err != nil {
		t.Fatal(err)
	}
	s.patience = time.Minute
	saved := make(chan error, 1)
	go func() { saved <- s.Save(sample("x", 1, Exited)) }()
	time.Sleep(200 * time.Millisecond)
	// The old record is let go only after this, so it cannot have waited for that.
	if err := s.Save(sample("y", 1, Running)); err != nil {
		t.Errorf("the other task's record: %v", err)
	}
	select {
	case err := <-saved:
		if runtime.GOOS == "windows" { // elsewhere an open file does not hold up a rename
			t.Errorf("saved over a held record: %v", err)
		}
		saved <- err
	default:
	}
	_ = f.Close()
	if err := <-saved; err != nil {
		t.Error(err)
	}
	if got, errs := s.Load("x"); len(errs) != 0 || len(got) != 1 || got[0].State != Exited {
		t.Fatalf("%+v, %v", got[0], errs)
	}
	if got := names(t, s.dir); len(got) != 2 {
		t.Fatalf("files %v", got)
	}
}

func TestSaveFails(t *testing.T) {
	s := NewStore(t.TempDir())
	s.patience = 50 * time.Millisecond
	if err := s.Save(sample("..", 1, Running)); err == nil {
		t.Fatal("saved a record with a bad name")
	}
	// A folder in the record's place: the rename fails, and nothing else is left.
	if err := os.Mkdir(filepath.Join(s.dir, "x.task-1.task"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := s.Save(sample("x", 1, Running)); err == nil {
		t.Fatal("no error")
	}
	if got := names(t, s.dir); len(got) != 1 {
		t.Fatalf("left %v", got)
	}
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}
