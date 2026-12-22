package task

import (
	"github.com/Higangssh/hyperbutler/internal/sandbox/ctl"
)

// Replay finds the new part of what the guest sends first on a new connection: the last
// ctl.MaxData bytes that the terminal printed, whether the host has them already or not.
type Replay struct {
	seen int64
	tail []byte // the last bytes seen, ctl.MaxData of them or more
}

// Add notes output that arrived: every byte of the terminal, also the wrapper's Took, which is
// not recorded, and bytes that Output dropped.
func (r *Replay) Add(p []byte) {
	r.seen += int64(len(p))
	r.tail = append(r.tail, p...)
	if len(r.tail) > 4*ctl.MaxData {
		r.tail = append(r.tail[:0], r.tail[len(r.tail)-ctl.MaxData:]...)
	}
}

// Skip returns how many bytes of a new connection's first frame arrived before, and whether
// output may be missing or repeated at this point. The caller adds the rest of the frame.
//
// A frame that is not full holds all that the terminal ever printed, so the count is exact. A
// full one does not say what came before it. The longest end of the old output that starts the
// frame is skipped, and it is always a gap: with output that repeats, an overlap proves nothing.
func (r *Replay) Skip(frame []byte) (skip int, gap bool) {
	if len(frame) < ctl.MaxData {
		if r.seen > int64(len(frame)) {
			// An honest guest printed at least what arrived.
			return len(frame), true
		}
		return int(r.seen), false
	}
	return overlap(r.tail[max(0, len(r.tail)-len(frame)):], frame), true
}

// overlap returns the length of the longest end of a that starts b (Knuth, Morris and Pratt),
// in linear time: the guest chooses both.
func overlap(a, b []byte) int {
	if len(b) == 0 {
		return 0
	}
	// fail[i] is the longest proper start of b[:i+1] that also ends it.
	fail := make([]int, len(b))
	for i, k := 1, 0; i < len(b); i++ {
		for k > 0 && b[i] != b[k] {
			k = fail[k-1]
		}
		if b[i] == b[k] {
			k++
		}
		fail[i] = k
	}
	k := 0
	for _, c := range a {
		if k == len(b) {
			k = fail[k-1]
		}
		for k > 0 && c != b[k] {
			k = fail[k-1]
		}
		if c == b[k] {
			k++
		}
	}
	return k
}
