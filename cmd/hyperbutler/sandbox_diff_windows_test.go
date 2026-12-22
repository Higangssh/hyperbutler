package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/sandbox/manager"
)

type failingWriter struct{ after int }

func (w *failingWriter) Write(p []byte) (int, error) {
	if w.after -= len(p); w.after < 0 {
		return 0, errors.New("the pipe is being closed")
	}
	return len(p), nil
}

// TestPrintDiffReportsAFailedWrite: sandboxDiff tells the manager to keep the review only
// after printDiff succeeded.
func TestPrintDiffReportsAFailedWrite(t *testing.T) {
	items := []manager.DiffItem{
		{Path: "a.txt", Shown: "a.txt", Kind: "modified", Added: 1, Text: strings.Repeat("+x\n", 10000)},
		{Path: "b.bin", Shown: "b.bin", Kind: "added", Binary: true, Unshown: true},
	}
	var out bytes.Buffer
	if err := printDiff(&out, items); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "`--path b.bin` takes it") {
		t.Fatalf("%s", out.String()[out.Len()-200:])
	}
	for _, after := range []int{0, 5000, out.Len() - 1} {
		if err := printDiff(&failingWriter{after: after}, items); err == nil {
			t.Errorf("no error although the output ended after %d bytes", after)
		}
	}
	if err := printDiff(&failingWriter{}, nil); err == nil {
		t.Error("no error for an unprinted `no changes`")
	}
}
