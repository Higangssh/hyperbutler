package copyin

import (
	"os/exec"
	"syscall"

	"golang.org/x/sys/windows"
)

// NoWindow keeps a console program from opening a window. The sandbox manager has no console
// that a program it runs could share, so Windows makes a new one, in a terminal on the
// user's screen.
func NoWindow(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
}
