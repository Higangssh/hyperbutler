//go:build !windows

package policy

// Load returns no policy: managed policy is a Windows registry feature.
func Load() *Policy { return &Policy{} }
