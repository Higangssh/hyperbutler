//go:build windows

package engine

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// TestKeepAwake: Windows takes the request, and says that something needs the system.
func TestKeepAwake(t *testing.T) {
	if n := unsafe.Sizeof(reasonContext{}); n != 32 {
		t.Fatalf("REASON_CONTEXT has %d bytes, want 32", n)
	}
	release, err := KeepAwake("a hyperbutler test")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var state uint32
	const systemExecutionState, esSystemRequired = 16, 0x1
	r, _, _ := windows.NewLazySystemDLL("powrprof.dll").NewProc("CallNtPowerInformation").Call(systemExecutionState, 0, 0, uintptr(unsafe.Pointer(&state)), unsafe.Sizeof(state))
	if r != 0 || state&esSystemRequired == 0 {
		t.Fatalf("status %#x, execution state %#x", r, state)
	}
}
