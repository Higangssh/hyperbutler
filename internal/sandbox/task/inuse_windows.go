package task

import (
	"errors"

	"golang.org/x/sys/windows"
)

// inUse reports whether err can come from another program that has the file open. A rename over
// such a file gives ERROR_ACCESS_DENIED.
func inUse(err error) bool {
	return errors.Is(err, windows.ERROR_ACCESS_DENIED) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
