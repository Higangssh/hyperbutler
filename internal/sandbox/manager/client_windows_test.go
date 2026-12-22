package manager

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// The client must not lose what it has read past a reply, wherever the reply ends in its
// buffers. A lost end of line made `sandbox diff` wait for ever, for changes of just the wrong
// length, and lost bytes behind the reply to OpTerm are lost output of a terminal.
func TestClientKeepsWhatFollowsAReply(t *testing.T) {
	const frames = "what the guest wrote"
	behind := frames + strings.Repeat(".", 6000) + "end"
	var sizes []int
	for _, edge := range []int{600, 4096, 8192} { // a decoder's first buffers, and bufio's
		for size := max(0, edge-600); size < edge+100; size++ {
			sizes = append(sizes, size)
		}
	}
	for _, size := range sizes {
		mine, theirs := net.Pipe()
		_ = mine.SetDeadline(time.Now().Add(5 * time.Second))
		want := strings.Repeat("x", size)
		go func() {
			defer func() { _ = theirs.Close() }()
			br := bufio.NewReader(theirs)
			for _, after := range []string{"", behind} {
				if _, err := br.ReadBytes('\n'); err != nil {
					return
				}
				j, _ := json.Marshal(Reply{Terminal: want})
				// In one write, as a pipe hands over writes that came close together.
				if _, err := io.WriteString(theirs, string(j)+"\n"+after); err != nil {
					return
				}
			}
		}()
		c := &Client{c: mine, br: bufio.NewReader(mine)}
		for range 2 {
			r, err := c.Do(&Request{Op: OpList}, nil)
			if err != nil || r.Terminal != want {
				t.Fatalf("a reply with %d bytes of text: got %d bytes, %v", size, len(r.Terminal), err)
			}
		}
		got, err := io.ReadAll(c.Stream())
		if err != nil || string(got) != behind {
			t.Fatalf("a reply with %d bytes of text: %d of the %d bytes behind it arrived, %v", size, len(got), len(behind), err)
		}
		_ = mine.Close()
	}
}
