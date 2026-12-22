package manager

import (
	"context"
	"fmt"
	"os"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The test program stands in for git, and says which console it got.
func init() {
	if os.Getenv("HB_TEST_CONSOLE") == "" {
		return
	}
	k := windows.NewLazySystemDLL("kernel32.dll")
	window, _, _ := k.NewProc("GetConsoleWindow").Call()
	var pids [8]uint32
	n, _, _ := k.NewProc("GetConsoleProcessList").Call(uintptr(unsafe.Pointer(&pids[0])), uintptr(len(pids)))
	fmt.Printf("window %d, %d on the console", window, n)
	os.Exit(0)
}

// TestGitOpensNoWindow: git gets a console of its own without a window. Without the flag it
// shares this program's, and opens a window when there is none, as in the sandbox manager.
func TestGitOpensNoWindow(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HB_TEST_CONSOLE", "1")
	got, err := (&Manager{git: exe}).gitOut(context.Background(), t.TempDir(), "log")
	if want := "window 0, 1 on the console"; err != nil || got != want {
		t.Fatalf("%q, %v, want %s", got, err, want)
	}
}
