package main

import "testing"

func TestPickBroker(t *testing.T) {
	for name, c := range map[string]struct {
		pids []uint32
		want uint
		pid  uint32
		ok   bool
	}{
		"none runs":               {nil, 0, 0, true},
		"the service":             {[]uint32{7}, 0, 7, true},
		"two, none named":         {[]uint32{7, 9}, 0, 0, false},
		"two, the second named":   {[]uint32{7, 9}, 9, 9, true},
		"named, but not a broker": {[]uint32{7}, 9, 0, false},
		"named, none runs":        {nil, 9, 0, false},
		"not a PID":               {[]uint32{7}, 1<<32 + 7, 0, false},
	} {
		if pid, err := pickBroker(c.pids, c.want); pid != c.pid || (err == nil) != c.ok {
			t.Errorf("%s: %d, %v", name, pid, err)
		}
	}
}
