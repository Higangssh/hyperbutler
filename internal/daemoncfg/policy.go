package daemoncfg

import (
	"encoding/json"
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
