package manager

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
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
			rep := r.must(Request{Op: OpDiff, Name: n})
			for _, it := range rep.Items {
				kinds[it.Path] = it.Kind
			}
			if len(kinds) != 2 || kinds[c.old] != "deleted" || kinds[c.new] != "added" {
				t.Fatalf("the diff shows %v", kinds)
			}
			out := r.must(Request{Op: OpApplyReview, Name: n, Review: rep.Review, All: true}).Outcomes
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
			rep = r.must(Request{Op: OpDiff, Name: n})
			left := rep.Items
			if c.text != "" {
				if len(left) != 1 || left[0].Path != c.new || left[0].Conflict {
					t.Errorf("the next diff shows %+v", left)
				}
				out := r.must(Request{Op: OpApplyReview, Name: n, Review: rep.Review, Paths: []string{c.new}}).Outcomes
				if len(out) != 1 || out[0].Error != "" || r.read(c.new) != c.text {
					t.Errorf("%+v, and the file has %q", out, r.read(c.new))
				}
				left = r.must(Request{Op: OpDiff, Name: n}).Items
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
		id := r.must(Request{Op: OpDiff, Name: n}).Review
		if out := r.must(Request{Op: OpApplyReview, Name: n, Review: id, Paths: []string{p}}).Outcomes; len(out) != 1 || out[0].Error != "" {
			t.Fatalf("%s: %+v", p, out)
		}
	}
	if left := r.must(Request{Op: OpDiff, Name: n}).Items; r.read("Case.txt") != "mine\n" || len(left) != 0 {
		t.Errorf("%q, and the next diff shows %+v", r.read("Case.txt"), left)
	}
}

// TestTwoFilesOfAlmostOneName: names that fold to one and are two files here, since NTFS
// folds fewer letters or the folder is case-sensitive. The deletion stays listed until that
// file is gone.
func TestTwoFilesOfAlmostOneName(t *testing.T) {
	for name, c := range map[string]struct {
		old, new  string
		sensitive bool
	}{
		"letters that NTFS keeps apart": {"\u0131.txt", "i.txt", false},
		"a case-sensitive folder":       {"case.txt", "Case.txt", true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			if c.sensitive {
				r.project = t.TempDir()
				if out, err := exec.Command("fsutil", "file", "setCaseSensitiveInfo", r.project, "enable").CombinedOutput(); err != nil {
					t.Skipf("no case-sensitive folder: %v: %s", err, out)
				}
			}
			r.write(c.old, "mine\n")
			n := r.run("two")
			sess, err := r.m.find(n)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(filepath.Join(r.h.vms[sess.rec.Slot].dir, c.old)); err != nil {
				t.Fatal(err)
			}
			r.guest(n, c.new, "mine\n")
			// --all takes neither of the two, the addition can be named, and then --all takes
			// the deletion.
			for _, req := range []Request{{All: true}, {Paths: []string{c.new}}, {All: true}} {
				rep := r.must(Request{Op: OpDiff, Name: n})
				if item(rep, c.old) == nil {
					t.Fatalf("%s is still here and the diff shows %+v", c.old, rep.Items)
				}
				req.Op, req.Name, req.Review = OpApplyReview, n, rep.Review
				r.must(req)
			}
			if left := r.must(Request{Op: OpDiff, Name: n}).Items; len(left) != 0 || r.read(c.new) != "mine\n" {
				t.Errorf("the next diff shows %+v", left)
			}
			if _, err := os.Lstat(filepath.Join(r.project, c.old)); err == nil {
				t.Errorf("%s is still here", c.old)
			}
		})
	}
}

// TestATwinGivesNoBase: a file of almost the same name that was copied into the session and
// that somebody deleted here says nothing about a file that never was.
func TestATwinGivesNoBase(t *testing.T) {
	const twin = "\u0131ndex.js" // NTFS keeps it apart from index.js
	r := newRig(t)
	r.write(twin, "lib\n")
	n := r.run("work")
	r.write("index.js", "lib\n")
	sess, err := r.m.find(n)
	if err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{r.project, r.h.vms[sess.rec.Slot].dir} {
		if err := os.Remove(filepath.Join(dir, twin)); err != nil {
			t.Fatal(err)
		}
	}
	r.guest(n, "index.js", "other\n")
	for _, o := range r.must(Request{Op: OpApplyReview, Name: n, Review: r.must(Request{Op: OpDiff, Name: n}).Review, All: true}).Outcomes {
		if o.Error == "" {
			t.Errorf("applied %s", o.Path)
		}
	}
	if got := r.read("index.js"); got != "lib\n" {
		t.Errorf("index.js has %q", got)
	}
}

// TestDeletionOfALockedFileIsListed: a file that cannot be read now is still here.
func TestDeletionOfALockedFileIsListed(t *testing.T) {
	r := newRig(t)
	n := r.run("work")
	sess, err := r.m.find(n)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(r.h.vms[sess.rec.Slot].dir, "b.txt")); err != nil {
		t.Fatal(err)
	}
	name, err := windows.UTF16PtrFromString(filepath.Join(r.project, "b.txt"))
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	rep := r.must(Request{Op: OpDiff, Name: n})
	if it := item(rep, "b.txt"); it == nil || it.Kind != "deleted" {
		t.Errorf("the diff shows %+v", rep.Items)
	}
	_ = windows.CloseHandle(h)
	if out := r.must(Request{Op: OpApplyReview, Name: n, Review: r.must(Request{Op: OpDiff, Name: n}).Review, All: true}).Outcomes; len(out) != 1 || out[0].Error != "" {
		t.Errorf("%+v", out)
	}
	if rep := r.must(Request{Op: OpDiff, Name: n}); len(rep.Items) != 0 {
		t.Errorf("the next diff shows %+v", rep.Items)
	}
}
