package egress

import "testing"

func TestCovers(t *testing.T) {
	const host = "api.provider.example"
	for in, want := range map[string]bool{
		host: true, "API.Provider.Example": true, host + ":8443": true, "x." + host: true, "*." + host: true, "*.provider.example": true,
		"lan:" + host: true, "lan:x." + host: true,
		"provider.example": false, "xapi.provider.example": false, "api.provider.example.net": false, "*.api.example": false, "other.provider.example": false,
	} {
		e, err := ParseEntry(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		if e.Covers(host) != want {
			t.Errorf("%s: %v", in, !want)
		}
	}
}
