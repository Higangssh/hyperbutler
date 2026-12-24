package cred

import (
	"encoding/json"
	"html"
	"net/url"
	"strings"
	"testing"
)

const goodKey = "sk-test-0123456789abcdefghij"

func TestCheckKey(t *testing.T) {
	for key, ok := range map[string]bool{
		goodKey:                       true,
		strings.Repeat("k", 20):       true,
		strings.Repeat("k", 512):      true,
		strings.Repeat("k", 19):       false,
		strings.Repeat("k", 513):      false,
		"":                            false,
		goodKey + " x":                false,
		goodKey + "\r\nX: y":          false,
		goodKey + "\x7f":              false,
		goodKey + "é":                 false,
		goodKey + "*":                 false,
		Placeholder:                   false,
		Placeholder + "-of-my-own-01": true,
	} {
		err := CheckKey(key)
		if (err == nil) != ok {
			t.Errorf("%q: %v", key, err)
		}
		if err != nil && len(key) > 3 && strings.Contains(err.Error(), key) {
			t.Errorf("the error quotes the key: %v", err)
		}
	}
}

// What an encoder writes in another way would not be found in an answer.
func TestKeyIsTheSameEverywhere(t *testing.T) {
	for c := byte('!'); c <= '~'; c++ {
		key := goodKey + string(rune(c))
		j, err := json.Marshal(key)
		if err != nil {
			t.Fatal(err)
		}
		same := string(j) == `"`+key+`"` && html.EscapeString(key) == key && url.QueryEscape(key) == key && c != '/' && c != '*'
		if ok := CheckKey(key) == nil; ok != same {
			t.Errorf("%q: taken %v, unchanged %v", c, ok, same)
		}
	}
}

func TestParseProvider(t *testing.T) {
	if p, err := ParseProvider("anthropic"); err != nil || p != Anthropic {
		t.Fatal(p, err)
	}
	for _, s := range []string{"", "openai", "gemini", "Anthropic", "x"} {
		if _, err := ParseProvider(s); err == nil {
			t.Errorf("%q passes", s)
		}
	}
}

func TestParseEntry(t *testing.T) {
	const pre = "hyperbutler:tag:sandbox-credential:"
	for _, tc := range []struct {
		target, user string
		want         Entry
		ok           bool
	}{
		{pre + "work", "anthropic", Entry{Name: "work", Provider: Anthropic}, true},
		{pre + "w", "anthropic workspace=wrkspc_01", Entry{Name: "w", Provider: Anthropic, Workspace: "wrkspc_01"}, true},
		{pre + "w", "anthropic workspace=", Entry{}, false},
		{pre + "w", "anthropic workspace=a b", Entry{}, false},
		{pre + "w", "anthropic ", Entry{}, false},
		{pre + "w", "openai", Entry{}, false},
		{pre + "w", "", Entry{}, false},
		{pre + "W", "anthropic", Entry{}, false},
		{pre, "anthropic", Entry{}, false},
		{"other", "anthropic", Entry{}, false},
	} {
		e, err := parseEntry(pre, tc.target, tc.user)
		if (err == nil) != tc.ok || e != tc.want {
			t.Errorf("%q %q: %+v, %v", tc.target, tc.user, e, err)
		}
	}
}

// What is accepted reads back the same.
func FuzzParseEntry(f *testing.F) {
	f.Add("work", "anthropic")
	f.Add("a-1", "anthropic workspace=wrkspc_01AbC")
	f.Add("a", "anthropic workspace=a workspace=b")
	f.Add("A\x00", "openai workspace=\r\n")
	f.Fuzz(func(t *testing.T, name, user string) {
		const pre = "p:"
		e, err := parseEntry(pre, pre+name, user)
		if err != nil {
			if e != (Entry{}) {
				t.Fatalf("an error with %+v", e)
			}
			return
		}
		if e.Name != name || e.userName() != user || CheckName(e.Name) != nil || CheckWorkspace(e.Provider, e.Workspace) != nil {
			t.Fatalf("%q %q became %+v", name, user, e)
		}
		if strings.ContainsAny(e.Workspace, "\r\n\x00 ") {
			t.Fatalf("workspace %q", e.Workspace)
		}
	})
}
