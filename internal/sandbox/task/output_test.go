package task

import (
	"bytes"
	"context"
	"errors"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// noise returns n bytes in which a misplaced piece shows.
func noise(n int) []byte {
	b := make([]byte, n)
	r := rand.New(rand.NewSource(1))
	_, _ = r.Read(b)
	return b
}

func create(t *testing.T, s *Store) *Output {
	t.Helper()
	o, err := s.CreateOutput("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { closeSoon(o) })
	return o
}

func closeSoon(o *Output) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return o.Close(ctx)
}

// waitFor waits until the end is on disk.
func waitFor(t *testing.T, o *Output, end int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if o.Wait(ctx, end-1); ctx.Err() != nil {
		t.Fatalf("offset %d never came", end)
	}
}

// checkAll reads everything that is kept, and checks that each byte is where all says. It
// returns how many bytes were read and where holes ended.
func checkAll(t *testing.T, o *Output, all []byte) (n int64, holes []int64) {
	t.Helper()
	for off := int64(0); ; {
		c, err := o.Read(off)
		if err != nil {
			t.Fatal(err)
		}
		if len(c.Data) > MaxRead || c.At < off || c.At < c.Start {
			t.Fatalf("read at %d: at %d, start %d, %d bytes", off, c.At, c.Start, len(c.Data))
		}
		if len(c.Data) == 0 {
			if off != c.End {
				t.Fatalf("no data at %d, the end is %d", off, c.End)
			}
			return n, holes
		}
		if c.At > off {
			holes = append(holes, c.At)
		}
		off = c.At + int64(len(c.Data))
		if !bytes.Equal(c.Data, all[c.At:off]) {
			t.Fatalf("wrong bytes at %d", c.At)
		}
		n += int64(len(c.Data))
	}
}

func TestOutput(t *testing.T) {
	s := NewStore(t.TempDir())
	o := create(t, s)
	if c, err := o.Read(0); err != nil || len(c.Data) != 0 || c.Done {
		t.Fatalf("before any output: %+v, %v", c, err)
	}
	// Past four segments, in pieces that do not divide one.
	all := noise(21 << 20)
	for b := all; len(b) > 0; {
		n := min(len(b), 64<<10-7)
		o.Append(b[:n])
		b = b[n:]
		if written := int64(len(all) - len(b)); written%(6<<20) < 64<<10 {
			waitFor(t, o, written) // do not outrun the queue
		}
	}
	waitFor(t, o, int64(len(all)))
	check := func(o *Output) {
		t.Helper()
		n, holes := checkAll(t, o, all)
		if len(holes) != 1 || holes[0] != 8<<20 || n != 13<<20 {
			t.Fatalf("%d bytes, holes end at %v", n, holes)
		}
		if total, dropped := o.Counts(); total != 21<<20 || dropped != 8<<20 {
			t.Fatalf("total %d, dropped %d", total, dropped)
		}
	}
	check(o)
	if err := closeSoon(o); err != nil {
		t.Fatal(err)
	}
	check(o)
	if c, err := o.Read(1 << 40); err != nil || !c.Done || c.Start != 8<<20 || c.End != 21<<20 || c.At != 1<<40 {
		t.Fatalf("past the end: %+v, %v", c, err)
	}
	if got := names(t, s.dir); len(got) != 4 {
		t.Fatalf("files %v", got)
	}
	// A new manager.
	again, err := s.OpenOutput("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	check(again)
	again.Wait(context.Background(), 1<<40) // does not wait
	if err := again.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestOutputWait(t *testing.T) {
	o := create(t, NewStore(t.TempDir()))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	o.Wait(ctx, 0) // nothing comes: ends with ctx
	if ctx.Err() == nil {
		t.Fatal("returned before there was anything")
	}
	got := make(chan Chunk)
	go func() {
		for off := int64(0); ; {
			o.Wait(context.Background(), off)
			c, _ := o.Read(off)
			got <- c
			if c.Done {
				return
			}
			off = c.At + int64(len(c.Data))
		}
	}()
	for _, s := range []string{"one", "two"} {
		o.Append([]byte(s))
		if c := <-got; string(c.Data) != s || c.Done {
			t.Fatalf("got %+v, want %q", c, s)
		}
	}
	if err := closeSoon(o); err != nil {
		t.Fatal(err)
	}
	if c := <-got; !c.Done || len(c.Data) != 0 {
		t.Fatalf("at the end: %+v", c)
	}
	o.Append([]byte("late"))
	if total, dropped := o.Counts(); total != 10 || dropped != 4 {
		t.Fatalf("after Close: total %d, dropped %d", total, dropped)
	}
}

// TestOutputBlockedDisk: while the disk hangs, Append returns at once, what the queue cannot
// hold is counted, and every later byte still has its own offset.
func TestOutputBlockedDisk(t *testing.T) {
	s := NewStore(t.TempDir())
	o, err := s.output("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	unblock := make(chan struct{})
	o.write = func(f *os.File, b []byte, at int64) (int, error) {
		<-unblock
		return f.WriteAt(b, at)
	}
	go o.run()
	all := noise(12 << 20)
	const piece = 64 << 10
	for off := 0; off < 10<<20; off += piece {
		o.Append(all[off : off+piece])
	}
	if total, dropped := o.Counts(); total != 10<<20 || dropped != 2<<20 {
		t.Fatalf("blocked: total %d, dropped %d", total, dropped)
	}
	close(unblock)
	waitFor(t, o, 8<<20)
	for off := 10 << 20; off < len(all); off += piece {
		o.Append(all[off : off+piece])
	}
	if err := closeSoon(o); err != nil {
		t.Fatal(err)
	}
	again, err := s.OpenOutput("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []*Output{o, again} {
		n, holes := checkAll(t, o, all)
		if n != 10<<20 || len(holes) != 1 || holes[0] != 10<<20 {
			t.Fatalf("%d bytes, holes end at %v", n, holes)
		}
		if total, dropped := o.Counts(); total != 12<<20 || dropped != 2<<20 {
			t.Fatalf("total %d, dropped %d", total, dropped)
		}
	}
}

// TestOutputDropsInOnePiece: once it drops, the queue takes nothing until half of it is free,
// so a slow disk does not leave a file for every few bytes.
func TestOutputDropsInOnePiece(t *testing.T) {
	o, err := NewStore(t.TempDir()).output("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	take := func() { // what the writer does
		o.queued -= len(o.queue[0].data)
		o.queue = o.queue[1:]
	}
	for range 100_000 { // small pieces share a chunk
		o.Append([]byte("0123456789"))
	}
	if len(o.queue) != 4 {
		t.Fatalf("%d chunks for 1 MB", len(o.queue))
	}
	for o.queued+chunkSize <= maxQueue {
		o.Append(make([]byte, chunkSize))
	}
	o.Append(make([]byte, chunkSize))
	take()
	take()
	before := o.queued
	if o.Append([]byte("x")); o.queued != before || !o.dropping {
		t.Fatal("took more with the queue still over half full")
	}
	for o.queued > maxQueue/2 {
		take()
	}
	if o.Append([]byte("x")); o.dropping || string(o.queue[len(o.queue)-1].data) != "x" {
		t.Fatal("took nothing with the queue half empty")
	}
}

// TestOutputFailingDisk: a write that fails for a while costs nothing, not even one that
// wrote a part.
func TestOutputFailingDisk(t *testing.T) {
	s := NewStore(t.TempDir())
	o, err := s.output("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	o.retry = time.Millisecond
	var calls atomic.Int32
	o.write = func(f *os.File, b []byte, at int64) (int, error) {
		if calls.Add(1)%3 != 0 {
			n, _ := f.WriteAt(b[:len(b)/2], at)
			return n, errors.New("full")
		}
		return f.WriteAt(b, at)
	}
	go o.run()
	all := noise(6 << 20)
	o.Append(all[:5<<20])
	o.Append(all[5<<20:])
	if err := closeSoon(o); err != nil {
		t.Fatal(err)
	}
	if n, holes := checkAll(t, o, all); n != 6<<20 || holes != nil {
		t.Fatalf("%d bytes, holes %v", n, holes)
	}
}

// TestOutputFullDisk: Close gives up in the end, and counts what is not written.
func TestOutputFullDisk(t *testing.T) {
	s := NewStore(t.TempDir())
	o, err := s.output("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	var full atomic.Bool
	o.write = func(f *os.File, b []byte, at int64) (int, error) {
		if full.Load() {
			return 0, errors.New("full")
		}
		return f.WriteAt(b, at)
	}
	go o.run()
	o.Append([]byte("kept"))
	waitFor(t, o, 4)
	full.Store(true)
	o.Append([]byte("lost"))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := o.Close(ctx); err == nil {
		t.Fatal("no error")
	}
	if total, dropped := o.Counts(); total != 8 || dropped != 4 {
		t.Fatalf("total %d, dropped %d", total, dropped)
	}
	c, err := o.Read(0)
	if err != nil || string(c.Data) != "kept" || !c.Done {
		t.Fatalf("%+v, %v", c, err)
	}
	if err := closeSoon(o); err == nil {
		t.Fatal("the second Close says that nothing was lost")
	}
	<-o.done
}

// TestOutputCloseDoneContext: a caller whose time is up still gets on disk what a healthy disk
// takes.
func TestOutputCloseDoneContext(t *testing.T) {
	done, cancel := context.WithCancel(context.Background())
	cancel()
	s := NewStore(t.TempDir())
	all := noise(6 << 20)
	for n := range 20 {
		o, err := s.CreateOutput("fix", n+1)
		if err != nil {
			t.Fatal(err)
		}
		o.Append(all)
		if err := o.Close(done); err != nil {
			t.Fatal(err)
		}
		if n, holes := checkAll(t, o, all); n != int64(len(all)) || holes != nil {
			t.Fatalf("%d bytes, holes %v", n, holes)
		}
		if _, dropped := o.Counts(); dropped != 0 {
			t.Fatalf("dropped %d", dropped)
		}
	}
}

// TestOutputHangingDisk: a write that does not return cannot hold Close, and what Close counted
// as dropped is not written later.
func TestOutputHangingDisk(t *testing.T) {
	s := NewStore(t.TempDir())
	o, err := s.output("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	unblock := make(chan struct{})
	o.write = func(f *os.File, b []byte, at int64) (int, error) {
		<-unblock
		return f.WriteAt(b, at)
	}
	go o.run()
	o.Append(noise(segmentSize + 10)) // takes two writes
	done, cancel := context.WithCancel(context.Background())
	cancel()
	t0 := time.Now()
	if err := o.Close(done); err == nil {
		t.Fatal("no error")
	}
	if d := time.Since(t0); d > 2*closeGrace {
		t.Fatalf("took %v", d)
	}
	if total, dropped := o.Counts(); total != dropped {
		t.Fatalf("total %d, dropped %d", total, dropped)
	}
	close(unblock)
	<-o.done
	if got := names(t, s.dir); len(got) != 1 {
		t.Fatalf("files %v", got)
	}
}

// TestOutputOldestHeld: a file that somebody reads when it becomes too old goes a little later.
func TestOutputOldestHeld(t *testing.T) {
	s := NewStore(t.TempDir())
	o := create(t, s)
	all := noise(maxSegments*segmentSize + 10)
	for off := 0; off < len(all); off += segmentSize {
		end := min(off+segmentSize, len(all))
		if end == len(all) {
			f, err := os.Open(o.path(0))
			if err != nil {
				t.Fatal(err)
			}
			time.AfterFunc(100*time.Millisecond, func() { _ = f.Close() })
		}
		o.Append(all[off:end])
		waitFor(t, o, int64(end))
	}
	if err := closeSoon(o); err != nil {
		t.Fatal(err)
	}
	if got := names(t, s.dir); len(got) != maxSegments {
		t.Fatalf("files %v", got)
	}
}

// TestOpenOutputTooMany: what an earlier manager could not delete goes when the next one opens
// the output.
func TestOpenOutputTooMany(t *testing.T) {
	s := NewStore(t.TempDir())
	for _, n := range []string{"0", "1", "2", "3", "4", "5"} {
		if err := os.WriteFile(filepath.Join(s.dir, "fix.task-1.out-"+n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	o, err := s.OpenOutput("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	if n, holes := checkAll(t, o, []byte("012345")); n != maxSegments || len(holes) != 1 || holes[0] != 2 {
		t.Fatalf("%d bytes, holes end at %v", n, holes)
	}
	if got := names(t, s.dir); len(got) != maxSegments || got[0] != "fix.task-1.out-2" {
		t.Fatalf("files %v", got)
	}
}

// TestOutputReadWhileRotating reads the oldest bytes while their files go away.
func TestOutputReadWhileRotating(t *testing.T) {
	s := NewStore(t.TempDir())
	o := create(t, s)
	all := noise(40 << 20)
	done := make(chan error)
	go func() {
		for {
			c, err := o.Read(0)
			if err == nil && !bytes.Equal(c.Data, all[c.At:c.At+int64(len(c.Data))]) {
				err = errors.New("wrong bytes")
			}
			if err != nil || c.Done {
				done <- err
				return
			}
		}
	}()
	for off := 0; off < len(all); off += 1 << 20 {
		o.Append(all[off : off+1<<20])
		waitFor(t, o, int64(off+1<<20))
	}
	if err := closeSoon(o); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if total, dropped := o.Counts(); total != 40<<20 || dropped != 24<<20 {
		t.Fatalf("total %d, dropped %d", total, dropped)
	}
}

// TestOpenOutputOddFiles: what a crash or the user left must not mislead a reader.
func TestOpenOutputOddFiles(t *testing.T) {
	s := NewStore(t.TempDir())
	for name, text := range map[string]string{
		"fix.task-1.out-10":  "abcdef",   // reaches into the next
		"fix.task-1.out-13":  "DEF",      //
		"fix.task-1.out-20":  "",         // a write that never came
		"fix.task-11.out-0":  "other",    // another task
		"fix.task-1.task":    "a record", //
		"fix.task-1.out-x":   "no offset",
		"fi.task-1.out-1":    "another session",
		"fix.task-1.out-013": "a second name",
	} {
		if err := os.WriteFile(filepath.Join(s.dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	o, err := s.OpenOutput("fix", 1)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := checkAll(t, o, []byte(strings.Repeat("-", 10)+"abcDEF")); n != 6 {
		t.Fatalf("%d bytes", n)
	}
	if o, err = s.OpenOutput("fix", 2); err != nil {
		t.Fatal(err)
	}
	if c, err := o.Read(0); err != nil || !c.Done || c.End != 0 {
		t.Fatalf("a task without output: %+v, %v", c, err)
	}
	if _, err := s.OpenOutput("../fix", 1); err == nil {
		t.Fatal("took a path")
	}
}
