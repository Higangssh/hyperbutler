//go:build windows

package engine

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	procPowerCreateRequest = modKernel32Engine.NewProc("PowerCreateRequest")
	procPowerSetRequest    = modKernel32Engine.NewProc("PowerSetRequest")
)

// reasonContext is Windows' REASON_CONTEXT with a simple string. The union's other member is
// larger, which pad stands for.
type reasonContext struct {
	version, flags uint32
	reason         *uint16
	pad            [2]uintptr
}

// KeepAwake keeps the PC from going to sleep because nobody uses it, until release is called
// or this process ends. `powercfg /requests` shows why. A closed lid or the user still puts it
// to sleep, and Windows may ignore the request on battery.
func KeepAwake(why string) (release func(), err error) {
	const (
		simpleString   = 0x1 // POWER_REQUEST_CONTEXT_SIMPLE_STRING
		systemRequired = 1   // PowerRequestSystemRequired
	)
	reason, err := windows.UTF16PtrFromString(why)
	if err != nil {
		return nil, err
	}
	rc := reasonContext{flags: simpleString, reason: reason}
	r, _, err := procPowerCreateRequest.Call(uintptr(unsafe.Pointer(&rc)))
	h := windows.Handle(r)
	if h == windows.InvalidHandle || h == 0 {
		return nil, fmt.Errorf("engine: PowerCreateRequest: %w", err)
	}
	if ok, _, err := procPowerSetRequest.Call(r, systemRequired); ok == 0 {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("engine: PowerSetRequest: %w", err)
	}
	return func() { _ = windows.CloseHandle(h) }, nil // which ends the request too
}
