package cred

import (
	"cmp"
	"errors"
	"slices"
)

// Use is what a session did with a credential, as this computer counted it. It never holds a
// header's value, a query, a body or anything of the key.
type Use struct {
	Name     string `json:"name"`
	Provider string `json:"provider"`
	Host     string `json:"host"`
	// Requests are those that went to the provider.
	Requests []RequestCount `json:"requests"`
	// Sent and Received are the bytes of their bodies.
	Sent     int64 `json:"sent"`
	Received int64 `json:"received"`
	// Refused are those that did not go there, by the reason, and answers that were not passed on.
	Refused []Count `json:"refused"`
	// KeyFound counts how often the provider's answers held the key. The session did not get it.
	KeyFound uint64 `json:"keyFound"`
	// Dropped are the names of the headers that were not passed on, and DroppedLeftOut counts the
	// headers whose names had no room.
	Dropped        []Count `json:"dropped"`
	DroppedLeftOut uint64  `json:"droppedLeftOut,omitempty"`
	// Faults counts the errors in hyperbutler's own code.
	Faults uint64 `json:"faults"`
}

// RequestCount is the number of requests to a path with one kind of answer: "2xx" to "5xx", or
// "none".
type RequestCount struct {
	Path   string `json:"path"` // with the method
	Answer string `json:"answer"`
	Count  uint64 `json:"count"`
}

// Count is a name and how often it came.
type Count struct {
	Name  string `json:"name"`
	Count uint64 `json:"count"`
}

// Since returns what of u came after before, an earlier Use of the same credential in the same
// boot of the session.
func (u Use) Since(before Use) Use {
	out := u
	out.Requests = []RequestCount{}
	for _, r := range u.Requests {
		for _, b := range before.Requests {
			if b.Path == r.Path && b.Answer == r.Answer {
				r.Count -= min(b.Count, r.Count)
			}
		}
		if r.Count > 0 {
			out.Requests = append(out.Requests, r)
		}
	}
	out.Refused = since(u.Refused, before.Refused)
	out.Dropped = since(u.Dropped, before.Dropped)
	out.Sent -= before.Sent
	out.Received -= before.Received
	out.KeyFound -= before.KeyFound
	out.DroppedLeftOut -= before.DroppedLeftOut
	out.Faults -= before.Faults
	return out
}

func since(all, before []Count) []Count {
	out := []Count{}
	for _, c := range all {
		for _, b := range before {
			if b.Name == c.Name {
				c.Count -= min(b.Count, c.Count)
			}
		}
		if c.Count > 0 {
			out = append(out, c)
		}
	}
	return out
}

// Counts makes a sorted list of a map.
func Counts(m map[string]uint64) []Count {
	out := make([]Count, 0, len(m))
	for n, c := range m {
		out = append(out, Count{n, c})
	}
	slices.SortFunc(out, func(a, b Count) int { return cmp.Compare(a.Name, b.Name) })
	return out
}

const (
	maxListedUse = 256
	maxUseName   = 512
)

// Check checks a Use that was read from disk.
func (u *Use) Check() error {
	if CheckName(u.Name) != nil || !shown(u.Provider) || !shown(u.Host) {
		return errors.New("a credential's use without its name, provider or host")
	}
	if u.Sent < 0 || u.Received < 0 {
		return errors.New("a credential's use with a negative count")
	}
	if len(u.Requests) > maxListedUse || len(u.Refused) > maxListedUse || len(u.Dropped) > maxListedUse {
		return errors.New("a credential's use is too long")
	}
	for _, r := range u.Requests {
		if !shown(r.Path) || !shown(r.Answer) || r.Count == 0 {
			return errors.New("a request count without a path, an answer or a number")
		}
	}
	for _, l := range [][]Count{u.Refused, u.Dropped} {
		for _, c := range l {
			if !shown(c.Name) || c.Count == 0 {
				return errors.New("a count without a name or a number")
			}
		}
	}
	return nil
}

// shown reports whether s is a text that can go to a terminal as it is.
func shown(s string) bool {
	if s == "" || len(s) > maxUseName {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < ' ' || s[i] > '~' {
			return false
		}
	}
	return true
}
