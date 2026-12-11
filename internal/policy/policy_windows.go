//go:build windows

package policy

import (
	"errors"
	"fmt"
	"io"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// Load reads the machine's policy from HKLM. A key that does not exist is no policy; a
// key that cannot be opened for another reason is an error on every value it could
// hold, so a policy IT set is never silently skipped.
func Load() *Policy { return load(registry.LOCAL_MACHINE, KeyPath) }

// load reads the policy at base under root (tests use a key under HKCU).
func load(root registry.Key, base string) *Policy {
	m, merr := open(root, base)
	r, rerr := open(root, base+`\Recommended`)
	if m != nil {
		defer func() { _ = m.k.Close() }()
	}
	if r != nil {
		defer func() { _ = r.k.Close() }()
	}
	var ms, rs Source
	if m != nil {
		ms = m
	}
	if r != nil {
		rs = r
	}
	p := Read(ms, rs)
	if merr != nil {
		p.Errors = append(p.Errors, KeyError{Name: "(key)", Err: "cannot be read: " + merr.Error()})
	}
	if rerr != nil {
		p.Errors = append(p.Errors, KeyError{Name: "(key)", Recommended: true, Err: "cannot be read: " + rerr.Error()})
	}
	return p
}

type regKey struct {
	root registry.Key
	k    registry.Key
	path string
}

// open opens path under root for reading. It returns (nil, nil) when the key does not
// exist.
func open(root registry.Key, path string) (*regKey, error) {
	k, err := registry.OpenKey(root, path, registry.QUERY_VALUE|registry.ENUMERATE_SUB_KEYS)
	if errors.Is(err, registry.ErrNotExist) || errors.Is(err, windows.ERROR_FILE_NOT_FOUND) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &regKey{root, k, path}, nil
}

func (r *regKey) String(name string) (string, bool, error) {
	v, typ, err := r.k.GetStringValue(name)
	switch {
	case errors.Is(err, registry.ErrNotExist):
		return "", false, nil
	case errors.Is(err, registry.ErrUnexpectedType):
		return "", true, fmt.Errorf("want a string (REG_SZ), not registry type %d", typ)
	case err != nil:
		return "", true, err
	}
	if typ != registry.SZ && typ != registry.EXPAND_SZ {
		return "", true, fmt.Errorf("want a string (REG_SZ), not registry type %d", typ)
	}
	return v, true, nil
}

func (r *regKey) DWORD(name string) (uint32, bool, error) {
	v, typ, err := r.k.GetIntegerValue(name)
	switch {
	case errors.Is(err, registry.ErrNotExist):
		return 0, false, nil
	case errors.Is(err, registry.ErrUnexpectedType):
		return 0, true, fmt.Errorf("want a number (REG_DWORD), not registry type %d", typ)
	case err != nil:
		return 0, true, err
	}
	if typ != registry.DWORD {
		return 0, true, fmt.Errorf("want a REG_DWORD, not registry type %d", typ)
	}
	return uint32(v), true, nil //nolint:gosec // G115: a REG_DWORD is 32 bits
}

func (r *regKey) List(name string) ([]string, bool, error) {
	sub, err := open(r.root, r.path+`\`+name)
	if err != nil {
		return nil, true, err
	}
	if sub == nil {
		return nil, false, nil
	}
	defer func() { _ = sub.k.Close() }()
	names, err := sub.k.ReadValueNames(MaxListEntries + 2)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, windows.ERROR_NO_MORE_ITEMS) {
		return nil, true, err
	}
	if len(names) > MaxListEntries+1 {
		return nil, true, fmt.Errorf("more than %d entries", MaxListEntries)
	}
	ordered, err := ParseListNames(names)
	if err != nil {
		return nil, true, err
	}
	out := make([]string, 0, len(ordered))
	for _, n := range ordered {
		v, ok, err := sub.String(n)
		if err != nil {
			return nil, true, fmt.Errorf("entry %s: %w", n, err)
		}
		if ok {
			out = append(out, v)
		}
	}
	return out, true, nil
}
