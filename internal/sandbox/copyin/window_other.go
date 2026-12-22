//go:build !windows

package copyin

import "os/exec"

// NoWindow does nothing: only Windows opens a window for a console program.
func NoWindow(*exec.Cmd) {}
