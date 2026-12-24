//go:build windows

package cred

import (
	"crypto/rand"
	"errors"
	"slices"
	"testing"
	"time"
)

// testStore is a part of the real store that nothing else uses.
func testStore(t *testing.T) *Store {
	t.Helper()
	s := NewStore("test-" + rand.Text())
	if _, err := s.List(); errors.Is(err, ErrNoStore) {
		t.Skip("this sign-in has no credential store")
	}
	t.Cleanup(func() {
		names, err := s.Names()
		if err != nil {
			t.Error(err)
		}
		for _, n := range names {
			if err := s.Remove(n); err != nil {
				t.Error(err)
			}
		}
	})
	return s
}

func TestStore(t *testing.T) {
	s := testStore(t)
	if _, _, err := s.Read("work"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read before write: %v", err)
	}
	if err := s.Remove("work"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove before write: %v", err)
	}
	if l, err := s.List(); err != nil || len(l) != 0 {
		t.Fatal(l, err)
	}
	if err := s.Write(Entry{Name: "work", Provider: Anthropic, Workspace: "wrkspc_01"}, goodKey); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(Entry{Name: "a", Provider: Anthropic}, goodKey); err != nil {
		t.Fatal(err)
	}
	e, key, err := s.Read("work")
	if err != nil || key != goodKey || e.Name != "work" || e.Provider != Anthropic || e.Workspace != "wrkspc_01" {
		t.Fatalf("%+v %v", e, err)
	}
	if d := time.Since(e.Written); d < -time.Minute || d > time.Minute {
		t.Fatalf("written %v", e.Written)
	}
	// Another key under the same name.
	if err := s.Write(Entry{Name: "work", Provider: Anthropic}, goodKey+"2"); err != nil {
		t.Fatal(err)
	}
	if e, key, err := s.Read("work"); err != nil || key != goodKey+"2" || e.Workspace != "" {
		t.Fatalf("%+v %v", e, err)
	}
	l, err := s.List()
	if err != nil || len(l) != 2 || l[0].Name != "a" || l[1].Name != "work" {
		t.Fatalf("%+v %v", l, err)
	}
	// Two installations do not see each other's.
	if l, err := NewStore("test-" + rand.Text()).List(); err != nil || len(l) != 0 {
		t.Fatal(l, err)
	}
	if err := s.Remove("work"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Read("work"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read after remove: %v", err)
	}
}

func TestStoreRefuses(t *testing.T) {
	s := testStore(t)
	for _, tc := range []struct {
		e   Entry
		key string
	}{
		{Entry{Name: "UP", Provider: Anthropic}, goodKey},
		{Entry{Name: "a", Provider: Anthropic}, "short"},
		{Entry{Name: "a", Provider: "openai", Workspace: "w"}, goodKey},
	} {
		if err := s.Write(tc.e, tc.key); err == nil {
			t.Errorf("%+v was stored", tc.e)
		}
	}
	// One that this version cannot use is in no list, but can be removed.
	if err := s.Write(Entry{Name: "later", Provider: "somebody"}, goodKey); err != nil {
		t.Fatal(err)
	}
	if l, err := s.List(); err == nil || len(l) != 0 {
		t.Fatal(l, err)
	}
	if _, key, err := s.Read("later"); err == nil || key != "" {
		t.Fatal("it was read")
	}
	if n, err := s.Names(); err != nil || !slices.Equal(n, []string{"later"}) {
		t.Fatal(n, err)
	}
}
