//go:build windows

package cred

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Store is the part of the user's Windows Credential Manager that belongs to one installation.
type Store struct{ prefix string }

// NewStore returns the store of the installation with this tag (engine.Layout.Tag).
func NewStore(tag string) *Store {
	return &Store{prefix: "hyperbutler:" + tag + ":sandbox-credential:"}
}

// Target is what Windows shows as the entry's address.
func (s *Store) Target(name string) string { return s.prefix + name }

// credential is CREDENTIALW.
type credential struct {
	flags, typ      uint32
	target, comment *uint16
	written         windows.Filetime
	blobSize        uint32
	blob            *byte
	persist         uint32
	attributeCount  uint32
	attributes      uintptr
	alias, user     *uint16
}

const (
	typeGeneric         = 1
	persistLocalMachine = 2
	maxListed           = 1 << 16
)

var (
	advapi32      = windows.NewLazySystemDLL("advapi32.dll")
	procRead      = advapi32.NewProc("CredReadW")
	procWrite     = advapi32.NewProc("CredWriteW")
	procDelete    = advapi32.NewProc("CredDeleteW")
	procEnumerate = advapi32.NewProc("CredEnumerateW")
	procFree      = advapi32.NewProc("CredFree")
)

// failed makes the error of a call that returned false.
func failed(what string, err error) error {
	switch {
	case errors.Is(err, windows.ERROR_NOT_FOUND):
		return ErrNotFound
	case errors.Is(err, windows.ERROR_NO_SUCH_LOGON_SESSION):
		return ErrNoStore
	}
	return fmt.Errorf("%s Windows Credential Manager: %w", what, err)
}

// Write stores a key, in place of the one with the same name.
func (s *Store) Write(e Entry, key string) error {
	if err := errors.Join(CheckName(e.Name), CheckWorkspace(e.Provider, e.Workspace), CheckKey(key)); err != nil {
		return err
	}
	target, err := windows.UTF16PtrFromString(s.Target(e.Name))
	if err != nil {
		return err
	}
	user, err := windows.UTF16PtrFromString(e.userName())
	if err != nil {
		return err
	}
	blob := []byte(key)
	defer clear(blob)
	c := credential{
		typ: typeGeneric, target: target, user: user, persist: persistLocalMachine,
		blob: &blob[0], blobSize: uint32(len(blob)), //nolint:gosec // G115: at most maxKey
	}
	if r, _, err := procWrite.Call(uintptr(unsafe.Pointer(&c)), 0); r == 0 {
		return failed("write to", err)
	}
	return nil
}

// Read returns a credential and its key.
func (s *Store) Read(name string) (Entry, string, error) {
	if err := CheckName(name); err != nil {
		return Entry{}, "", err
	}
	target, err := windows.UTF16PtrFromString(s.Target(name))
	if err != nil {
		return Entry{}, "", err
	}
	var c *credential
	if r, _, err := procRead.Call(uintptr(unsafe.Pointer(target)), typeGeneric, 0, uintptr(unsafe.Pointer(&c))); r == 0 {
		return Entry{}, "", failed("read", err)
	}
	defer func() { _, _, _ = procFree.Call(uintptr(unsafe.Pointer(c))) }()
	e, err := s.entry(c)
	if err != nil {
		return Entry{}, "", err
	}
	if c.blob == nil || c.blobSize > maxKey {
		return Entry{}, "", fmt.Errorf("the credential %s holds no key", name)
	}
	blob := unsafe.Slice(c.blob, c.blobSize)
	key := string(blob)
	clear(blob)
	if CheckKey(key) != nil {
		return Entry{}, "", fmt.Errorf("the credential %s holds no key", name)
	}
	return e, key, nil
}

func (s *Store) entry(c *credential) (Entry, error) {
	user := ""
	if c.user != nil {
		user = windows.UTF16PtrToString(c.user)
	}
	e, err := parseEntry(s.prefix, windows.UTF16PtrToString(c.target), user)
	e.Written = time.Unix(0, c.written.Nanoseconds()).UTC().Truncate(time.Second)
	return e, err
}

// each calls fn with every entry of the store's part. The entries go away afterwards.
func (s *Store) each(fn func(*credential)) error {
	filter, err := windows.UTF16PtrFromString(s.prefix + "*")
	if err != nil {
		return err
	}
	var n uint32
	var all **credential
	if r, _, err := procEnumerate.Call(uintptr(unsafe.Pointer(filter)), 0, uintptr(unsafe.Pointer(&n)), uintptr(unsafe.Pointer(&all))); r == 0 {
		if err = failed("list", err); errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	defer func() { _, _, _ = procFree.Call(uintptr(unsafe.Pointer(all))) }()
	for _, c := range unsafe.Slice(all, min(n, maxListed)) {
		if c.blob != nil {
			clear(unsafe.Slice(c.blob, c.blobSize)) // nobody asked for the keys
		}
		if c.typ == typeGeneric {
			fn(c)
		}
	}
	return nil
}

// List returns the credentials by name, without their keys. The error can name entries that
// hyperbutler cannot use; the others are in the list all the same.
func (s *Store) List() ([]Entry, error) {
	var out []Entry
	var bad error
	err := s.each(func(c *credential) {
		e, err := s.entry(c)
		if err != nil {
			bad = errors.Join(bad, err)
			return
		}
		out = append(out, e)
	})
	slices.SortFunc(out, func(a, b Entry) int { return cmp.Compare(a.Name, b.Name) })
	return out, errors.Join(err, bad)
}

// Names returns the names of all entries, also of those that List cannot use. Remove takes them.
func (s *Store) Names() ([]string, error) {
	var out []string
	err := s.each(func(c *credential) {
		if name, ok := strings.CutPrefix(windows.UTF16PtrToString(c.target), s.prefix); ok {
			out = append(out, name)
		}
	})
	slices.Sort(out)
	return out, err
}

// Remove deletes a credential.
func (s *Store) Remove(name string) error {
	target, err := windows.UTF16PtrFromString(s.Target(name))
	if err != nil {
		return err
	}
	if r, _, err := procDelete.Call(uintptr(unsafe.Pointer(target)), typeGeneric, 0); r == 0 {
		return failed("remove from", err)
	}
	return nil
}
