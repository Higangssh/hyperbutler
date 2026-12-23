package task

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func someFacts() *Facts {
	at := time.Date(2026, 12, 23, 11, 0, 0, 0, time.UTC)
	f := &Facts{
		Session: "fix", Task: 1, Complete: true, Mode: "dev", Allow: []string{"a.example"}, Others: true,
		Network: &Network{
			Allowed: []NetName{{Name: "a.example", Port: 443, Count: 2, First: at, Last: at}}, AllowedLeftOut: 1,
			Blocked: []NetName{{Name: `e\x1b`, Kind: "query", Count: 1, First: at, Last: at}, {Kind: "server-name", Count: 1, First: at, Last: at}},
		},
		Changed: &Changed{},
	}
	f.Changed.Add("a.txt", "added")
	f.AddAllow(AllowEvent{at, []string{"b.example"}})
	f.AddApply(ApplyEvent{At: at, Review: strings.Repeat("0a", 32), Files: []AppliedFile{{"a.txt", "added", strings.Repeat("0b", 32)}, {"b.txt", "deleted", ""}}})
	f.AddFetch(FetchEvent{at, "sandbox/fix", strings.Repeat("0c", 20)})
	return f
}

func TestFactsOnDisk(t *testing.T) {
	s := NewStore(t.TempDir())
	if _, err := s.LoadFacts("fix", 1); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	f := someFacts()
	b, err := f.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SaveFacts("fix", 1, b); err != nil {
		t.Fatal(err)
	}
	got, err := s.LoadFacts("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	if d := got.events - f.events; d > 0 || d < -64 {
		t.Errorf("%d bytes of events, had %d", got.events, f.events)
	}
	got.events, f.events, f.Changed.bytes = 0, 0, 0
	if !reflect.DeepEqual(got, f) {
		t.Errorf("\n got %+v\nwant %+v", got, f)
	}
	if err := s.SaveFacts("fix", 2, b); err != nil {
		t.Fatal(err)
	}
	if _, err := s.LoadFacts("fix", 2); err == nil {
		t.Error("another task's facts")
	}
	if err := os.WriteFile(filepath.Join(s.dir, "fix.task-3.facts-tmp"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.RemoveSession("fix"); err != nil {
		t.Fatal(err)
	}
	if left, _ := os.ReadDir(s.dir); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
	for _, name := range []string{"..", "a/b", ""} {
		if err := s.SaveFacts(name, 1, b); err == nil {
			t.Errorf("%q", name)
		}
	}
}

func TestFactsChecks(t *testing.T) {
	for name, change := range map[string]func(*Facts){
		"mode":           func(f *Facts) { f.Mode = "" },
		"allow":          func(f *Facts) { f.Allow = []string{"a\x1b"} },
		"no name":        func(f *Facts) { f.Network.Allowed[0].Name = "" },
		"control":        func(f *Facts) { f.Network.Blocked[0].Name = "\x1b" },
		"no kind":        func(f *Facts) { f.Network.Blocked[0].Kind = "" },
		"kind":           func(f *Facts) { f.Network.Allowed[0].Kind = "query" },
		"names":          func(f *Facts) { f.Network.Blocked = make([]NetName, maxNames+1) },
		"review":         func(f *Facts) { f.Applies[0].Review = "x" },
		"no hash":        func(f *Facts) { f.Applies[0].Files[0].SHA256 = "" },
		"deleted's hash": func(f *Facts) { f.Applies[0].Files[1].SHA256 = strings.Repeat("0", 64) },
		"commit":         func(f *Facts) { f.Fetches[0].Commit = "HEAD" },
		"time":           func(f *Facts) { f.Allows[0].At = time.Time{} },
		"path":           func(f *Facts) { f.Changed.Files[0].Path = "\u202e" },
		"change":         func(f *Facts) { f.Changed.Files[0].Kind = "" },
		"count":          func(f *Facts) { f.EventsLeftOut = -1 },
	} {
		f := someFacts()
		change(f)
		if _, err := f.Encode(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestFactsAreBounded: however much there is, it can be saved, and what is missing is counted.
func TestFactsAreBounded(t *testing.T) {
	f := someFacts()
	at := f.Allows[0].At
	long := strings.Repeat("<", maxPath) // six bytes each in JSON
	files := make([]AppliedFile, 100)
	for i := range files {
		files[i] = AppliedFile{long, "deleted", ""}
	}
	for range 5 {
		f.AddApply(ApplyEvent{At: at, Review: strings.Repeat("0a", 32), Files: files})
	}
	kept, left := 0, int64(0)
	for _, e := range f.Applies[1:] {
		kept, left = kept+len(e.Files), left+e.LeftOut
	}
	if kept == 0 || int64(kept)+left != 500 || f.EventsLeftOut != 0 {
		t.Errorf("%d kept, %d left out, %d events", kept, left, f.EventsLeftOut)
	}
	for range 100_000 {
		f.AddFetch(FetchEvent{at, "b", strings.Repeat("0c", 20)})
	}
	if f.EventsLeftOut+int64(len(f.Fetches)) != 100_001 || f.EventsLeftOut == 0 {
		t.Errorf("%d fetches, %d left out", len(f.Fetches), f.EventsLeftOut)
	}
	f.Changed = &Changed{}
	for i := range 2 * maxChanged {
		p := "a"
		if i%2 == 0 {
			p = long
		}
		f.Changed.Add(p, "added")
	}
	f.Changed.Add(long+"x", "added")
	if n := len(f.Changed.Files); n == 0 || int64(n)+f.Changed.LeftOut != 2*maxChanged+1 {
		t.Errorf("%d changed, %d left out", n, f.Changed.LeftOut)
	}
	name := strings.Repeat("<", maxName)
	f.Network.Allowed, f.Network.Blocked = nil, nil
	for range 256 {
		f.Network.Blocked = append(f.Network.Blocked, NetName{Name: name, Kind: "query", Count: 1, First: at, Last: at})
	}
	b, err := f.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseFacts(b); err != nil {
		t.Fatal(err)
	}
}

func FuzzParseFacts(f *testing.F) {
	b, err := someFacts().Encode()
	if err != nil {
		f.Fatal(err)
	}
	f.Add(b)
	f.Add([]byte(`{"session":"a","task":1,"complete":false,"mode":"open","allow":null,"others":false}`))
	f.Fuzz(func(t *testing.T, in []byte) {
		x, err := ParseFacts(in)
		if err != nil {
			return
		}
		b, err := x.Encode()
		if err != nil {
			t.Fatalf("parsed, but cannot be saved: %v", err)
		}
		again, err := ParseFacts(b)
		if err != nil {
			t.Fatalf("saved, but cannot be parsed: %v", err)
		}
		if b2, err := again.Encode(); err != nil || string(b) != string(b2) {
			t.Fatalf("changed on the way:\n%s\n%s", b, b2)
		}
	})
}
