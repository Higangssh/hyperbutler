package task

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxSequence is how many characters a control sequence may have. A terminal would swallow
// all that follows one that never ends; here the text goes on after this many.
const maxSequence = 4096

// Cleaner makes a terminal's output fit to print, piece by piece:
//
//   - Control sequences are removed: CSI, OSC, DCS, APC, PM, SOS, those of ESC and one more
//     character, and all of them in their C1 form.
//   - A carriage return before a newline is removed. Any other one becomes a newline, so each
//     step of a progress line stays readable and none hides another.
//   - Other control characters, bidirectional and invisible ones, private-use and unassigned
//     ones, and bytes that are not UTF-8 become U+FFFD, as does a sequence that never ended.
//
// The result does not depend on where the pieces were cut.
type Cleaner struct {
	part    []byte // the start of a character whose rest has not come
	state   cleanState
	n       int  // the sequence's length so far
	cr      bool // a carriage return waits for what follows it
	midLine bool
}

type cleanState uint8

const (
	inText    cleanState = iota
	inEsc                // after ESC
	inEscMore            // after ESC and an intermediate character
	inCSI
	inString // OSC, DCS, APC, PM and SOS
)

// Clean returns the printable form of p, less what cannot be decided before more comes.
func (c *Cleaner) Clean(p []byte) []byte {
	b := p
	if len(c.part) > 0 {
		b = append(c.part, p...)
	}
	out := make([]byte, 0, len(b))
	for len(b) > 0 && utf8.FullRune(b) {
		r, n := utf8.DecodeRune(b)
		b = b[n:]
		out = c.next(out, r)
	}
	c.part = append([]byte(nil), b...)
	return out
}

// Flush returns what is left at the end of the output.
func (c *Cleaner) Flush() []byte {
	var out []byte
	if len(c.part) > 0 || c.state != inText {
		c.state = inText
		out = c.put(out, utf8.RuneError)
	}
	if c.cr && c.midLine {
		out = append(out, '\n')
	}
	*c = Cleaner{}
	return out
}

func (c *Cleaner) next(out []byte, r rune) []byte {
	if c.state != inText {
		if c.n++; c.n > maxSequence {
			c.state = inText
			out = c.put(out, utf8.RuneError)
		} else if c.sequence(r) {
			return out
		}
	}
	switch {
	case r == 0x1b:
		c.state, c.n = inEsc, 0
	case r == 0x9b:
		c.state, c.n = inCSI, 0
	case r == 0x90, r == 0x98, r >= 0x9d && r <= 0x9f:
		c.state, c.n = inString, 0
	case r >= 0x80 && r <= 0x9f:
	case r == '\r':
		c.cr = true
	case r == '\n':
		c.cr, c.midLine = false, false
		out = append(out, '\n')
	case r == '\t' || plain(r):
		out = c.put(out, r)
	default:
		out = c.put(out, utf8.RuneError)
	}
	return out
}

func (c *Cleaner) put(out []byte, r rune) []byte {
	if c.cr && c.midLine {
		out = append(out, '\n')
	}
	c.cr, c.midLine = false, true
	return utf8.AppendRune(out, r)
}

// sequence reports whether r belongs to the sequence that c is in. If not, the sequence was
// cut off, and r is text or starts the next one.
func (c *Cleaner) sequence(r rune) bool {
	switch {
	case r == 0x18 || r == 0x1a: // CAN and SUB cancel a sequence
		c.state = inText
		return true
	case r == 0x1b || r >= 0x80 && r <= 0x9f:
		c.state = inText
		return false
	}
	switch c.state {
	case inString:
		if r == 0x07 {
			c.state = inText
		}
		return true
	case inCSI:
		if r >= 0x20 && r < 0x40 {
			return true
		}
		c.state = inText
		return r >= 0x40 && r < 0x7f
	case inEsc:
		switch {
		case r == '[':
			c.state = inCSI
			return true
		case strings.ContainsRune("]PX^_", r):
			c.state = inString
			return true
		}
	}
	// After ESC, or ESC and intermediates.
	if r >= 0x20 && r < 0x30 {
		c.state = inEscMore
		return true
	}
	c.state = inText
	return r >= 0x30 && r < 0x7f
}

// plain reports whether r is a character that shows as itself. It is the review's rule
// (review.Escape), but for spaces other than U+0020: those mislead in a path, not in a log.
func plain(r rune) bool {
	if r < utf8.RuneSelf {
		return r >= 0x20 && r < 0x7f
	}
	return unicode.IsGraphic(r) && !unicode.Is(unicode.Other_Default_Ignorable_Code_Point, r)
}
