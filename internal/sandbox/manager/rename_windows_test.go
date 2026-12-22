package manager

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRenameInLetterCaseKeepsTheFile: a session that only changes the letter case of a name
// deletes one name and adds another, and here both are one file. The diff shows both, and
// apply --all deletes nothing.
func TestRenameInLetterCaseKeepsTheFile(t *testing.T) {
	for name, c := range map[string]struct {
		from, to string // what the session renames
		old, new string // the file
		text     string // its new text, if it changes too
	}{
		"a file":                  {"case.txt", "Case.txt", "case.txt", "Case.txt", ""},
		"a folder":                {"Dir", "dir", "Dir/a.txt", "dir/a.txt", ""},
		"beyond ASCII":            {"é.txt", "É.txt", "é.txt", "É.txt", ""},
		"new text, not all shown": {"case.txt", "Case.txt", "case.txt", "Case.txt", "a\x00b"},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.write(c.old, "mine\n")
			n := r.run("work")
			sess, err := r.m.find(n)
			if err != nil {
				t.Fatal(err)
			}
			dir := r.h.vms[sess.rec.Slot].dir
			if err := os.Rename(filepath.Join(dir, c.from), filepath.Join(dir, c.to)); err != nil {
				t.Fatal(err)
			}
			if c.text != "" {
				r.guest(n, c.new, c.text)
			}
			kinds := map[string]string{}
			for _, it := range r.must(Request{Op: OpDiff, Name: n}).Items {
				kinds[it.Path] = it.Kind
			}
			if len(kinds) != 2 || kinds[c.old] != "deleted" || kinds[c.new] != "added" {
				t.Fatalf("the diff shows %v", kinds)
			}
			out := r.must(Request{Op: OpApply, Name: n, All: true}).Outcomes
			for _, o := range out {
				if o.Error == "" {
					t.Errorf("--all applied %s", o.Path)
				}
				if o.Path == c.old && !strings.Contains(o.Error, "has it as "+c.new) {
					t.Errorf("%s: %s", o.Path, o.Error)
				}
			}
			if len(out) != 2 || r.read(c.old) != "mine\n" {
				t.Fatalf("after --all: %q, %+v", r.read(c.old), out)
			}
			// Renamed here as well, it is done.
			if err := os.Rename(filepath.Join(r.project, c.from), filepath.Join(r.project, c.to)); err != nil {
				t.Fatal(err)
			}
			left := r.must(Request{Op: OpDiff, Name: n}).Items
			if c.text != "" {
				if len(left) != 1 || left[0].Path != c.new || left[0].Kind != "added" {
					t.Errorf("the next diff shows %+v", left)
				}
				return
			}
			if len(left) != 0 {
				t.Errorf("the next diff still shows %+v", left)
			}
		})
	}
}

// TestDeleteOfARenamedFileByName: the deletion is still there for who asks for it.
func TestDeleteOfARenamedFileByName(t *testing.T) {
	r := newRig(t)
	r.write("case.txt", "mine\n")
	n := r.run("work")
	sess, err := r.m.find(n)
	if err != nil {
		t.Fatal(err)
	}
	dir := r.h.vms[sess.rec.Slot].dir
	if err := os.Rename(filepath.Join(dir, "case.txt"), filepath.Join(dir, "Case.txt")); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"case.txt", "Case.txt"} {
		r.must(Request{Op: OpDiff, Name: n})
		if out := r.must(Request{Op: OpApply, Name: n, Paths: []string{p}}).Outcomes; len(out) != 1 || out[0].Error != "" {
			t.Fatalf("%s: %+v", p, out)
		}
	}
	if left := r.must(Request{Op: OpDiff, Name: n}).Items; r.read("Case.txt") != "mine\n" || len(left) != 0 {
		t.Errorf("%q, and the next diff shows %+v", r.read("Case.txt"), left)
	}
}
