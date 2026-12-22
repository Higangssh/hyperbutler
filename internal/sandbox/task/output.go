package task

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"
)

const (
	segmentSize = 4 << 20
	maxSegments = 4
	maxQueue    = 8 << 20
	// chunkSize is what small pieces of output are gathered to in the queue. Kept apart, a
	// guest that prints byte by byte would cost many times maxQueue.
	chunkSize = 256 << 10
	// MaxRead bounds what one Read returns.
	MaxRead = 256 << 10
	// closeGrace is how long Close still waits, once its context is done, for a disk that
	// takes the output.
	closeGrace = 2 * time.Second
)

// Output is a task's recorded output: the newest maxSegments files of at most segmentSize.
//
// An offset is a byte's place in all that the task printed, dropped bytes included, so it
// names the same byte for good. A file is named after the offset of its first byte. After a
// drop a new file starts at the offset where the output goes on. The names and sizes thus say
// where bytes are missing, also after a restart of the manager.
type Output struct {
	path  func(off int64) string
	write func(f *os.File, b []byte, at int64) (int, error)
	retry time.Duration

	work   chan struct{} // holds one: the queue or the end changed
	giveUp chan struct{} // closed when a write that fails is not to be tried again
	done   chan struct{} // closed when the writer has ended

	// The writer's own.
	f     *os.File
	fOff  int64
	stale []int64 // files past the newest ones that could not be deleted yet

	mu     sync.Mutex
	more   chan struct{} // closed and replaced when there is more to read
	queue  []chunk
	queued int // the queue, and what the writer took from it and has not written
	total  int64
	segs   []segment
	// dropping goes on until half the queue is free: a drop starts a new file, and too many
	// short ones would push older output out.
	dropping    bool
	ended, over bool // no more Append; no more to read
	hurry       bool // giveUp is closed
}

type chunk struct {
	off  int64
	data []byte
}

type segment struct{ start, size int64 }

func (s segment) end() int64 { return s.start + s.size }

// CreateOutput starts recording a new task's output. The caller closes it.
func (s *Store) CreateOutput(session string, n int) (*Output, error) {
	o, err := s.output(session, n)
	if err != nil {
		return nil, err
	}
	go o.run()
	return o, nil
}

// OpenOutput opens what an earlier manager recorded, for reading. Its Counts know only what
// is on disk: the last bytes may have been dropped, and the task's record may count more.
// It deletes files that are too old and that the earlier manager could not delete.
func (s *Store) OpenOutput(session string, n int) (*Output, error) {
	o, err := s.output(session, n)
	if err != nil {
		return nil, err
	}
	files, err := s.files(session)
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if f.task != n || f.kind != kindOutput {
			continue
		}
		// Not the size in the directory's list: NTFS updates that one late.
		fi, err := os.Stat(s.path(f))
		if err != nil {
			return nil, err
		}
		if size := min(fi.Size(), segmentSize); size > 0 && f.off <= maxCount {
			o.segs = append(o.segs, segment{f.off, size})
		}
	}
	slices.SortFunc(o.segs, func(a, b segment) int { return cmp.Compare(a.start, b.start) })
	for i := range o.segs[:max(0, len(o.segs)-1)] {
		o.segs[i].size = min(o.segs[i].size, o.segs[i+1].start-o.segs[i].start)
	}
	for len(o.segs) > maxSegments {
		o.stale = append(o.stale, o.segs[0].start)
		o.segs = o.segs[1:]
	}
	o.removeStale()
	o.total = o.end()
	o.ended, o.over = true, true
	close(o.done)
	return o, nil
}

func (s *Store) output(session string, n int) (*Output, error) {
	if err := checkTask(session, n); err != nil {
		return nil, err
	}
	return &Output{
		path: func(off int64) string {
			return s.path(file{session: session, task: n, kind: kindOutput, off: off})
		},
		write:  (*os.File).WriteAt,
		retry:  time.Second,
		work:   make(chan struct{}, 1),
		giveUp: make(chan struct{}),
		done:   make(chan struct{}),
		more:   make(chan struct{}),
	}, nil
}

// Append queues what the task printed. It copies p and never waits for the disk: what does not
// fit in the queue is dropped, and counted.
func (o *Output) Append(p []byte) {
	if len(p) == 0 {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	off := o.total
	o.total += int64(len(p))
	if o.queued <= maxQueue/2 {
		o.dropping = false
	}
	if o.queued+len(p) > maxQueue {
		o.dropping = true
	}
	if o.dropping || o.ended {
		return
	}
	o.queued += len(p)
	if n := len(o.queue); n > 0 {
		if l := &o.queue[n-1]; l.off+int64(len(l.data)) == off && len(l.data)+len(p) <= chunkSize {
			l.data = append(l.data, p...)
			return
		}
	}
	o.queue = append(o.queue, chunk{off, bytes.Clone(p)})
	o.wakeWriter()
}

func (o *Output) wakeWriter() {
	select {
	case o.work <- struct{}{}:
	default:
	}
}

// wakeReaders is called with mu held.
func (o *Output) wakeReaders() {
	close(o.more)
	o.more = make(chan struct{})
}

// Close ends the recording once everything is on disk. A disk that fails is tried again until
// ctx ends. After that the rest is still written, for as long as no write fails and for
// closeGrace at most, so Close may return that much later than ctx. What is not written then
// counts as dropped, and is an error.
func (o *Output) Close(ctx context.Context) error {
	o.mu.Lock()
	o.ended = true
	o.mu.Unlock()
	o.wakeWriter()
	select {
	case <-o.done:
	case <-ctx.Done():
		o.mu.Lock()
		if !o.hurry {
			o.hurry = true
			close(o.giveUp)
		}
		o.mu.Unlock()
		select {
		case <-o.done:
		case <-time.After(closeGrace):
		}
	}
	o.finish()
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.queued > 0 {
		return fmt.Errorf("the last %d bytes of the output are not on disk", o.queued)
	}
	return nil
}

// finish says that nothing more will be written. What is still queued is lost.
func (o *Output) finish() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.over {
		o.over = true
		o.queue = nil
		o.wakeReaders()
	}
}

// Counts returns how many bytes the task printed, and how many of them are not kept any more
// or could not be written.
func (o *Output) Counts() (total, dropped int64) {
	o.mu.Lock()
	defer o.mu.Unlock()
	dropped = o.total
	for _, s := range o.segs {
		dropped -= s.size
	}
	if !o.over {
		dropped -= int64(o.queued)
	}
	return o.total, dropped
}

// Chunk is what Read returns.
type Chunk struct {
	// Start is the first offset that is kept, and End the one after the last.
	Start, End int64
	// At is the offset of Data's first byte. It is above the one asked for when the bytes in
	// between are not kept.
	At   int64
	Data []byte
	// Done says that nothing will follow End.
	Done bool
}

// Read returns up to MaxRead bytes from off on, or none if there are none yet.
func (o *Output) Read(off int64) (Chunk, error) {
	for {
		o.mu.Lock()
		segs := slices.Clone(o.segs)
		c := Chunk{End: o.end(), At: max(off, 0), Done: o.over}
		o.mu.Unlock()
		if len(segs) > 0 {
			c.Start = segs[0].start
		}
		i := slices.IndexFunc(segs, func(s segment) bool { return s.end() > c.At })
		if i < 0 {
			return c, nil
		}
		seg := segs[i]
		c.At = max(c.At, seg.start)
		var err error
		c.Data, err = readAt(o.path(seg.start), c.At-seg.start, min(MaxRead, seg.end()-c.At))
		if errors.Is(err, fs.ErrNotExist) && !o.keeps(seg.start) {
			continue // it became too old just now
		}
		return c, err
	}
}

func readAt(name string, at, n int64) ([]byte, error) {
	f, err := os.Open(name) //nolint:gosec // G304: a checked name in the user's own sandbox folder
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b := make([]byte, n)
	if _, err := io.ReadFull(io.NewSectionReader(f, at, n), b); err != nil {
		return nil, err
	}
	return b, nil
}

func (o *Output) keeps(start int64) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.ContainsFunc(o.segs, func(s segment) bool { return s.start == start })
}

// end is the offset after the last byte on disk. It is called with mu held.
func (o *Output) end() int64 {
	if len(o.segs) == 0 {
		return 0
	}
	return o.segs[len(o.segs)-1].end()
}

// Wait returns when there is something to read at off or after it, when nothing will follow,
// or when ctx ends.
func (o *Output) Wait(ctx context.Context, off int64) {
	for {
		o.mu.Lock()
		ready, more := o.over || o.end() > off, o.more
		o.mu.Unlock()
		if ready {
			return
		}
		select {
		case <-more:
		case <-ctx.Done():
			return
		}
	}
}

// run writes the queue to disk. A write that fails is tried again, because a virus scanner
// holds a file for some seconds at most; meanwhile the queue takes the output, or drops it.
func (o *Output) run() {
	defer func() {
		if o.f != nil {
			_ = o.f.Close()
		}
		o.finish()
		// No write will try again to delete these. A reader has a file open for a moment only.
		for range 20 {
			if o.removeStale(); len(o.stale) == 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		close(o.done)
	}()
	for {
		c, ok := o.next()
		if !ok {
			return
		}
		for len(c.data) > 0 {
			n, err := o.store(c)
			c.off += int64(n)
			c.data = c.data[n:]
			if err == nil {
				continue
			}
			select {
			case <-o.giveUp:
				return
			case <-time.After(o.retry):
			}
		}
	}
}

func (o *Output) next() (chunk, bool) {
	for {
		o.mu.Lock()
		if len(o.queue) > 0 {
			c := o.queue[0]
			o.queue[0] = chunk{}
			o.queue = o.queue[1:]
			o.mu.Unlock()
			return c, true
		}
		ended := o.ended
		o.mu.Unlock()
		if ended {
			return chunk{}, false
		}
		<-o.work
	}
}

// store writes the start of c, as much as fits in one file.
func (o *Output) store(c chunk) (int, error) {
	seg := segment{start: c.off}
	o.mu.Lock()
	if o.over {
		o.mu.Unlock()
		return 0, errors.New("closed") // while the last write hung; giveUp is closed too
	}
	if n := len(o.segs); n > 0 && o.segs[n-1].end() == c.off && o.segs[n-1].size < segmentSize {
		seg = o.segs[n-1]
	}
	o.mu.Unlock()
	if o.f != nil && o.fOff != seg.start {
		_ = o.f.Close()
		o.f = nil
	}
	if o.f == nil {
		flag := os.O_CREATE | os.O_WRONLY
		if seg.size == 0 {
			flag |= os.O_TRUNC
		}
		f, err := os.OpenFile(o.path(seg.start), flag, 0o600)
		if err != nil {
			return 0, err
		}
		o.f, o.fOff = f, seg.start
	}
	n, err := o.write(o.f, c.data[:min(int64(len(c.data)), segmentSize-seg.size)], seg.size)
	if err != nil {
		_ = o.f.Close()
		o.f = nil
	}
	if n > 0 {
		o.wrote(segment{seg.start, seg.size + int64(n)}, n)
	}
	return n, err
}

// wrote makes n new bytes at the end of seg readable, and lets the oldest file go.
func (o *Output) wrote(seg segment, n int) {
	o.mu.Lock()
	if o.over {
		o.mu.Unlock()
		return // Close gave up, and counted them as dropped
	}
	o.queued -= n
	if l := len(o.segs); l > 0 && o.segs[l-1].start == seg.start {
		o.segs[l-1] = seg
	} else {
		o.segs = append(o.segs, seg)
	}
	if len(o.segs) > maxSegments {
		o.stale = append(o.stale, o.segs[0].start)
		o.segs = slices.Delete(o.segs, 0, 1)
	}
	o.wakeReaders()
	o.mu.Unlock()
	o.removeStale()
}

// removeStale deletes the files past the newest ones. One that somebody reads right now cannot
// be deleted on Windows, and stays on the list.
func (o *Output) removeStale() {
	o.stale = slices.DeleteFunc(o.stale, func(off int64) bool {
		err := os.Remove(o.path(off))
		return err == nil || errors.Is(err, fs.ErrNotExist)
	})
}
