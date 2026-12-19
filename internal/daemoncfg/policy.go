package daemoncfg

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// PolicyKey is a top-level daemon.json key that the machine's policy sets (ADR 0013,
// REQ-POL-003): a user file may not set it (Check), and the file delivered to the guest
// has the policy's value (WithPolicy).
type PolicyKey struct {
	Key string // such as "registry-mirrors"
	// Policy names the policy value, for messages: `RegistryMirrors under
	// HKLM\SOFTWARE\Policies\hyperbutler`.
	Policy string
	Value  json.RawMessage // valid JSON
}

// policyRoom is what WithPolicy adds for keys.
func policyRoom(keys []PolicyKey) int {
	n := 0
	for _, k := range keys {
		n += len(strconv.Quote(k.Key)) + 2 + len(k.Value) // "key": value,
	}
	if n > 0 {
		n += 3 // {}\n of a file made from nothing
	}
	return n
}

// WithPolicy returns the daemon.json to deliver for the user's file b with the policy's
// keys added. b must have passed Check with the same keys, so it sets none of them; nil
// b with keys gives a file with only the keys, and nil b without keys stays nil. The
// user's bytes are kept and each key is inserted before the closing brace.
func WithPolicy(b []byte, keys []PolicyKey) []byte {
	if len(keys) == 0 {
		return b
	}
	if b == nil {
		b = []byte("{}\n")
	}
	for _, k := range keys {
		top, ok := objectKeys(b, 0)
		if !ok {
			return b // cannot happen after Check
		}
		b = insert(b, top.close, len(top.keys) > 0, strconv.Quote(k.Key)+":", k.Value)
	}
	return b
}

// Lock is the guest's side of WithPolicy: it returns the file dockerd gets for the
// delivered file b (nil: none), in which every key of keys, a list of strings, has the
// policy's value. A key b leaves out is added. A key with another value is refused, and
// so is anything Check refuses in a user's file, such as a key hyperbutler owns: the
// host is not trusted to have checked.
func Lock(b []byte, keys []PolicyKey) ([]byte, error) {
	if b == nil {
		return WithPolicy(nil, keys), nil
	}
	if err := Check(b, Options{delivered: true}); err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		return nil, err
	}
	var missing []PolicyKey
	for _, k := range keys {
		found := false
		for name, v := range top { // Check refused two spellings of one key
			if fold(name) != fold(k.Key) {
				continue
			}
			found = true
			if !sameList(v, k.Value) {
				return nil, &Error{Key: name, Msg: fmt.Sprintf("daemon.json sets %q to something other than your organization's policy does (%s)", name, k.Policy)}
			}
		}
		if !found {
			missing = append(missing, k)
		}
	}
	out := WithPolicy(b, missing)
	if len(out) > MaxSize {
		return nil, &Error{Msg: fmt.Sprintf("daemon.json is %d bytes with the policy's keys; the limit is %d", len(out), MaxSize)}
	}
	return out, nil
}

// WithDefault returns the daemon.json b (nil: none) with key set to value, unless b sets
// it in some spelling dockerd reads as key.
func WithDefault(b []byte, key string, value json.RawMessage) ([]byte, error) {
	if b != nil {
		var top map[string]json.RawMessage
		if err := json.Unmarshal(b, &top); err != nil {
			return nil, err
		}
		for name := range top {
			if fold(name) == fold(key) {
				return b, nil
			}
		}
	}
	out := WithPolicy(b, []PolicyKey{{Key: key, Value: value}})
	if len(out) > MaxSize {
		return nil, &Error{Msg: fmt.Sprintf("daemon.json is %d bytes with hyperbutler's keys; the limit is %d", len(out), MaxSize)}
	}
	return out, nil
}

// WithFirst returns the daemon.json b (nil: none) with the string first at the head of
// the list key, before what b has there; a b that has it there already is returned as it
// is. b must have passed Check, so it has key at most once. Other keys keep their values,
// not their order.
func WithFirst(b []byte, key, first string) ([]byte, error) {
	top := map[string]json.RawMessage{}
	if b != nil {
		if err := json.Unmarshal(b, &top); err != nil {
			return nil, err
		}
	}
	name := key
	for n := range top {
		if fold(n) == fold(key) {
			name = n
		}
	}
	var list []string
	if v, ok := top[name]; ok {
		if err := json.Unmarshal(v, &list); err != nil {
			return nil, &Error{Key: name, Msg: fmt.Sprintf("daemon.json: %q is not a list of strings", name)}
		}
	}
	if len(list) > 0 && list[0] == first {
		return b, nil
	}
	v, err := json.Marshal(append([]string{first}, list...))
	if err != nil {
		return nil, err
	}
	if top == nil { // b is null
		top = map[string]json.RawMessage{}
	}
	top[name] = v
	out, err := json.Marshal(top)
	if err != nil {
		return nil, err
	}
	if len(out) > MaxSize {
		return nil, &Error{Msg: fmt.Sprintf("daemon.json is %d bytes with hyperbutler's keys; the limit is %d", len(out), MaxSize)}
	}
	return out, nil
}

// sameList reports whether a and b are the same JSON list of strings. null is neither a
// list (dockerd would take it for an unset key) nor a string.
func sameList(a, b json.RawMessage) bool {
	var x, y []*string
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil || x == nil || y == nil || len(x) != len(y) {
		return false
	}
	for i := range x {
		if x[i] == nil || y[i] == nil || *x[i] != *y[i] {
			return false
		}
	}
	return true
}
