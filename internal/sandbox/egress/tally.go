package egress

import (
	"cmp"
	"slices"
	"time"
)

// maxAllowed bounds the names looked up that a Tally keeps, and as many it keeps of the names
// connected to: a guest that looks up many names under a wildcard hides no connection.
const maxAllowed = 256

// AllowedName is a name that the policy let through: a DNS question for it if Port is 0, or
// else a connection to it. Whether a server answered is not known here.
type AllowedName struct {
	Name  string
	Port  uint16
	Count uint64
	First time.Time
	Last  time.Time
}

// Traffic is what a Tally counted.
type Traffic struct {
	Allowed     []AllowedName // the first one first
	AllowedLost uint64        // events that did not fit
	Blocked     []BlockedName
	BlockedLost uint64
}

type allowedKey struct {
	name string
	port uint16
}

type allowedEntry struct {
	AllowedName
	seq int
}

// Tally counts what a policy decides from Policy.Tally until Stop. Its tables are its own: what
// filled the policy's before does not keep anything out.
type Tally struct {
	p                *Policy
	allowed          map[allowedKey]*allowedEntry
	lookups, reached int
	lost             uint64
	blocked          blockedLog
}

// Tally starts to count. A policy has one tally at a time: the one before counts no more.
func (p *Policy) Tally() *Tally {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tally = &Tally{p: p, allowed: map[allowedKey]*allowedEntry{}}
	return p.tally
}

// Stop ends the count. What was counted stays.
func (t *Tally) Stop() {
	t.p.mu.Lock()
	defer t.p.mu.Unlock()
	if t.p.tally == t {
		t.p.tally = nil
	}
}

// Traffic returns what was counted so far.
func (t *Tally) Traffic() Traffic {
	t.p.mu.Lock()
	defer t.p.mu.Unlock()
	entries := make([]*allowedEntry, 0, len(t.allowed))
	for _, e := range t.allowed {
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b *allowedEntry) int { return cmp.Compare(a.seq, b.seq) })
	out := Traffic{Allowed: make([]AllowedName, len(entries)), AllowedLost: t.lost, Blocked: t.blocked.snapshot(), BlockedLost: t.blocked.lost}
	for i, e := range entries {
		out.Allowed[i] = e.AllowedName
	}
	return out
}

// allow counts a name that was let through. The caller holds mu.
func (p *Policy) allow(name string, port uint16, now time.Time) {
	t := p.tally
	if t == nil {
		return
	}
	k := allowedKey{name, port}
	if e := t.allowed[k]; e != nil {
		e.Count++
		e.Last = now
		return
	}
	n := &t.lookups
	if port != 0 {
		n = &t.reached
	}
	if *n >= maxAllowed {
		t.lost++
		return
	}
	*n++
	t.allowed[k] = &allowedEntry{AllowedName{Name: name, Port: port, Count: 1, First: now, Last: now}, len(t.allowed)}
}

// block counts a refusal. The caller holds mu.
func (p *Policy) block(name, kind string, now time.Time) {
	p.blocked.add(name, kind, now)
	if p.tally != nil {
		p.tally.blocked.add(name, kind, now)
	}
}
