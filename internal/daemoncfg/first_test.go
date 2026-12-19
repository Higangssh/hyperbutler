package daemoncfg

import "testing"

func TestWithFirst(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"", `{"l":["p"]}`},
		{"null", `{"l":["p"]}`},
		{"{}", `{"l":["p"]}`},
		{`{"l":null}`, `{"l":["p"]}`},
		{`{"l":[]}`, `{"l":["p"]}`},
		{`{"L":["a","p"]}`, `{"L":["p","a","p"]}`},
		{`{ "l": ["p", "a"] }`, `{ "l": ["p", "a"] }`}, // done before: unchanged
		{`{"l":"a"}`, ""},
		{`{"l":[1]}`, ""},
		{`[]`, ""},
	} {
		var b []byte
		if tt.in != "" {
			b = []byte(tt.in)
		}
		got, err := WithFirst(b, "l", "p")
		if (err != nil) != (tt.want == "") || err == nil && string(got) != tt.want {
			t.Errorf("%q: %s, %v; want %s", tt.in, got, err, tt.want)
		}
	}
}
