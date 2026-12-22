package task

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// TestStoreOtherCase: Windows opens FIX.task-1.out-0 for fix.task-1.out-0, so the first is a
// file of the session fix too.
func TestStoreOtherCase(t *testing.T) {
	s := NewStore(t.TempDir())
	// U+212A, the Kelvin sign, is "k" in lower case, but another name to Windows.
	for _, name := range []string{"FIX.Task-1.OUT-0", "\u212a.task-1.out-0"} {
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := s.Next("fix"); err != nil || n != 2 {
		t.Errorf("the next number is %d, %v", n, err)
	}
	if got, err := s.Strays(func(string) bool { return false }); err != nil || !slices.Equal(got, []string{"fix"}) {
		t.Errorf("strays %v, %v", got, err)
	}
	o, err := s.OpenOutput("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	if c, err := o.Read(0); err != nil || string(c.Data) != "old" {
		t.Errorf("%+v, %v", c, err)
	}
	if err := s.RemoveSession("fix"); err != nil {
		t.Fatal(err)
	}
	if got := names(t, s.dir); len(got) != 1 {
		t.Fatalf("left %v", got)
	}
}
