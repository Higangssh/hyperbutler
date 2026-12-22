package task

import "time"

const (
	// maxTick is the longest time between two ticks that counts whole. More than that was a
	// sleep of the PC, or nearly all of it.
	maxTick = 5 * time.Second
	// sleepTick is what a longer one adds. In Modern Standby, Windows lets programs run for a
	// moment again and again, so a night can be a thousand sleeps.
	sleepTick = time.Second
)

// Clock counts the time a task ran while the PC was awake. The caller ticks it once a second.
// It is not safe for use by several goroutines.
type Clock struct {
	now  func() time.Time
	last time.Time
	ran  time.Duration
}

// NewClock starts a clock at 0. now is time.Now but in a test.
func NewClock(now func() time.Time) *Clock { return &Clock{now: now, last: now()} }

// Tick adds the time since the last tick. It returns the sum, and whether the PC slept.
func (c *Clock) Tick() (ran time.Duration, slept bool) {
	t := c.now()
	d := max(t.Sub(c.last), 0)
	if slept = d > maxTick; slept {
		d = sleepTick
	}
	c.ran += d
	c.last = t
	return c.ran, slept
}
