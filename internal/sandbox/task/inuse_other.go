//go:build !windows

package task

// inUse is false: only Windows refuses to replace a file that is open.
func inUse(error) bool { return false }
