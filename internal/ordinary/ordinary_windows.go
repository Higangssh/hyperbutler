//go:build windows

// Package ordinary starts background processes with the rights that a user's programs have
// ordinarily, also from an administrator's console.
//
// With User Account Control, an administrator's programs run without administrator rights unless
// the user agrees to more. Both kinds run as the same account, so what a long-lived process lets
// that account do (its pipes, its files, its settings), it lets every program of the user do. The
// engine and the sandbox manager read and write the user's files on request: with administrator
// rights they would do that for any program, without the prompt.
package ordinary

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procCreateRestrictedToken = windows.NewLazySystemDLL("advapi32.dll").NewProc("CreateRestrictedToken")

const (
	luaToken          = 0x4 // LUA_TOKEN: without administrator groups and privileges, as UAC does it
	elevationTypeFull = 2   // TokenElevationTypeFull: UAC keeps a second, ordinary token
	mediumIntegrity   = 0x2000
)

// Elevated reports whether this process has administrator rights that the user's other programs
// do not have. It is false where UAC is off: there is no difference then.
func Elevated() bool {
	var kind, n uint32
	kindErr := windows.GetTokenInformation(windows.GetCurrentProcessToken(), windows.TokenElevationType, (*byte)(unsafe.Pointer(&kind)), uint32(unsafe.Sizeof(kind)), &n)
	admins, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err != nil {
		return true
	}
	in, err := windows.Token(0).IsMember(admins)
	return classify(kind, kindErr, in, err)
}

// classify is Elevated for a token of this elevation type in which Administrators is enabled or
// not. The type alone does not do: a token made by Lower keeps its parent's. What cannot be read
// counts as elevated: the cost is a process with fewer rights than it could have.
func classify(kind uint32, kindErr error, admin bool, adminErr error) bool {
	if kindErr == nil && kind != elevationTypeFull {
		return false
	}
	return adminErr != nil || admin
}

// Lower makes cmd start with ordinary rights if this process is Elevated. Call it when the rest
// of cmd is set, and done when cmd was started or failed to.
func Lower(cmd *exec.Cmd) (done func(), err error) {
	if !Elevated() {
		return func() {}, nil
	}
	return lower(cmd)
}

func lower(cmd *exec.Cmd) (func(), error) {
	t, err := token()
	if err != nil {
		return nil, fmt.Errorf("give up administrator rights: %w", err)
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Token = syscall.Token(t)
	if cmd.Env == nil {
		cmd.Env = os.Environ() // with a token, the default is the account's own, not this process's
	}
	return func() { _ = t.Close() }, nil
}

// token is this process's token without what UAC takes from an administrator. Windows starts a
// process with it without asking for a privilege, because it is made from the caller's own.
func token() (_ windows.Token, err error) {
	var own windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(),
		windows.TOKEN_DUPLICATE|windows.TOKEN_QUERY|windows.TOKEN_ASSIGN_PRIMARY|windows.TOKEN_ADJUST_DEFAULT, &own); err != nil {
		return 0, err
	}
	defer func() { _ = own.Close() }()
	var t windows.Token
	if ok, _, err := procCreateRestrictedToken.Call(uintptr(own), luaToken, 0, 0, 0, 0, 0, 0, uintptr(unsafe.Pointer(&t))); ok == 0 {
		return 0, fmt.Errorf("CreateRestrictedToken: %w", err)
	}
	defer func() {
		if err != nil {
			_ = t.Close()
		}
	}()
	level, err := integrity(t)
	if err != nil {
		return 0, err
	}
	if level > mediumIntegrity {
		sid, err := windows.CreateWellKnownSid(windows.WinMediumLabelSid)
		if err != nil {
			return 0, err
		}
		l := windows.Tokenmandatorylabel{Label: windows.SIDAndAttributes{Sid: sid, Attributes: windows.SE_GROUP_INTEGRITY}}
		if err := windows.SetTokenInformation(t, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&l)), l.Size()); err != nil {
			return 0, fmt.Errorf("lower the integrity level: %w", err)
		}
	}
	// By default, only Administrators and SYSTEM may open what an administrator's process makes,
	// and the process itself: this one could not open itself, nor could the user's other programs
	// stop it. This is the default of the user's ordinary token.
	tu, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return 0, err
	}
	owner := struct{ sid *windows.SID }{tu.User.Sid}
	if err := windows.SetTokenInformation(t, windows.TokenOwner, (*byte)(unsafe.Pointer(&owner)), uint32(unsafe.Sizeof(owner))); err != nil {
		return 0, fmt.Errorf("set the default owner: %w", err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:(A;;GA;;;" + tu.User.Sid.String() + ")(A;;GA;;;BA)(A;;GA;;;SY)")
	if err != nil {
		return 0, err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return 0, err
	}
	dacl := struct{ acl *windows.ACL }{acl}
	if err := windows.SetTokenInformation(t, windows.TokenDefaultDacl, (*byte)(unsafe.Pointer(&dacl)), uint32(unsafe.Sizeof(dacl))); err != nil {
		return 0, fmt.Errorf("set the default access: %w", err)
	}
	return t, nil
}

// integrity is the token's integrity level: 0x2000 is medium, 0x3000 high.
func integrity(t windows.Token) (uint32, error) {
	var buf [16]uint64 // aligned; a label and its SID need 28 bytes
	var n uint32
	if err := windows.GetTokenInformation(t, windows.TokenIntegrityLevel, (*byte)(unsafe.Pointer(&buf)), uint32(unsafe.Sizeof(buf)), &n); err != nil {
		return 0, fmt.Errorf("read the integrity level: %w", err)
	}
	sid := (*windows.Tokenmandatorylabel)(unsafe.Pointer(&buf)).Label.Sid
	// Read from its text: SubAuthority makes a pointer into buf that the race build refuses.
	level, ok := strings.CutPrefix(sid.String(), "S-1-16-")
	v, err := strconv.ParseUint(level, 10, 32)
	if !ok || err != nil {
		return 0, fmt.Errorf("read the integrity level: %s is not a level", sid)
	}
	return uint32(v), nil
}
