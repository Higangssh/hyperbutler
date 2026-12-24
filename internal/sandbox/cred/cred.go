// Package cred holds a sandbox session's credentials where they stay on the host (ADR 0015): the
// names and keys that are allowed, the entries in Windows Credential Manager, and the counts of
// what a session did with one.
//
// A key leaves this package only through Store.Read. No error here holds a key or a part of one.
package cred

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Provider names a model provider that hyperbutler has rules for (package endpoint).
type Provider string

// The providers.
const Anthropic Provider = "anthropic"

// ParseProvider reads a provider's name.
func ParseProvider(s string) (Provider, error) {
	switch s {
	case string(Anthropic):
		return Anthropic, nil
	case "openai", "gemini":
		return "", fmt.Errorf("the provider %s is not supported yet; this version has anthropic", s)
	case "":
		return "", errors.New("name the provider with --provider anthropic")
	}
	return "", fmt.Errorf("%q is no provider that hyperbutler knows; this version has anthropic", s)
}

// Placeholder is what the guest has in place of a key. It is not secret and never compared with
// what the guest sends.
const Placeholder = "hyperbutler-placeholder"

// The length of a key.
const (
	minKey = 20
	maxKey = 512
)

// Entry is a stored credential without its key.
type Entry struct {
	Name      string
	Provider  Provider
	Workspace string    // Anthropic's, for a key of the whole organization
	Written   time.Time // when it was stored, by the store's clock
}

var (
	// The store does not tell upper case from lower case.
	nameRE      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)
	workspaceRE = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
)

// CheckName checks a credential's name.
func CheckName(name string) error {
	if !nameRE.MatchString(name) {
		// Without the text: a key can end up here by mistake.
		return errors.New("a credential's name is 1 to 32 lower-case letters, digits and hyphens, and starts with a letter or digit")
	}
	return nil
}

// CheckWorkspace checks a workspace's ID, or that a provider without workspaces has none.
func CheckWorkspace(p Provider, id string) error {
	switch {
	case id == "":
		return nil
	case p != Anthropic:
		return fmt.Errorf("--workspace is for anthropic, not for %s", p)
	case !workspaceRE.MatchString(id):
		return errors.New("a workspace ID has 1 to 128 letters, digits, hyphens and underscores")
	}
	return nil
}

// CheckKey refuses what cannot be a key. The characters are those that JSON, HTML and URLs never
// write in another way, so that the endpoint finds the key in an answer. It puts '*' in its place.
func CheckKey(key string) error {
	if len(key) < minKey || len(key) > maxKey {
		return fmt.Errorf("that is no API key: a key has %d to %d characters", minKey, maxKey)
	}
	for _, c := range []byte(key) {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && !strings.ContainsRune("-._~", rune(c)) {
			return errors.New("that is no API key: a key has only letters, digits and - . _ ~")
		}
	}
	if key == Placeholder {
		return errors.New("that is the placeholder that a sandbox session gets, not a key")
	}
	return nil
}

// userName is an entry's text in the store's user name field.
func (e Entry) userName() string {
	if e.Workspace == "" {
		return string(e.Provider)
	}
	return string(e.Provider) + " workspace=" + e.Workspace
}

// parseEntry reads what the store has. Any program of the user can have written it.
func parseEntry(prefix, target, user string) (Entry, error) {
	name, ok := strings.CutPrefix(target, prefix)
	if !ok || !nameRE.MatchString(name) {
		return Entry{}, errors.New("not a credential of hyperbutler's")
	}
	p, id, has := strings.Cut(user, " workspace=")
	e := Entry{Name: name, Provider: Provider(p), Workspace: id}
	if e.Provider != Anthropic || has != (id != "") || CheckWorkspace(e.Provider, id) != nil {
		return Entry{}, fmt.Errorf("the credential %s was not stored by this version of hyperbutler", name)
	}
	return e, nil
}

// The errors that a caller tells apart.
var (
	ErrNotFound = errors.New("no such credential")
	ErrNoStore  = errors.New("this sign-in has no Windows credential store (a network logon, such as SSH); run this in a desktop session")
)
