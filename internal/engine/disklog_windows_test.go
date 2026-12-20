//go:build windows

package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/vm"
)

// leaveLog makes the VHDX at path look as a power loss leaves it: both headers name a
// log, and the log holds one entry, which writes a zero sector over the (unused) last
// 4 KiB of the first MiB.
func leaveLog(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	crc := crc32.MakeTable(crc32.Castagnoli)
	seal := func(b []byte) {
		binary.LittleEndian.PutUint32(b[4:], 0)
		binary.LittleEndian.PutUint32(b[4:], crc32.Checksum(b, crc))
	}
	guid := []byte("hb-test-log-guid")
	var logAt int64
	for _, at := range []int64{64 << 10, 128 << 10} {
		h := make([]byte, 4<<10)
		if _, err := f.ReadAt(h, at); err != nil || !bytes.Equal(h[:4], []byte("head")) {
			t.Fatalf("no header at %d: %v", at, err)
		}
		logAt = int64(binary.LittleEndian.Uint64(h[72:]))
		copy(h[48:64], guid)
		seal(h)
		if _, err := f.WriteAt(h, at); err != nil {
			t.Fatal(err)
		}
	}
	e := make([]byte, 4<<10)
	copy(e, "loge")
	binary.LittleEndian.PutUint32(e[8:], uint32(len(e))) // entry length; tail 0
	binary.LittleEndian.PutUint64(e[16:], 1)             // sequence number
	binary.LittleEndian.PutUint32(e[24:], 1)             // descriptors
	copy(e[32:48], guid)
	binary.LittleEndian.PutUint64(e[48:], uint64(fi.Size()))
	binary.LittleEndian.PutUint64(e[56:], uint64(fi.Size()))
	d := e[64:96]
	copy(d, "zero")
	binary.LittleEndian.PutUint64(d[8:], 4<<10)
	binary.LittleEndian.PutUint64(d[16:], logMark)
	binary.LittleEndian.PutUint64(d[24:], 1)
	seal(e)
	if _, err := f.WriteAt(e, logAt); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt(bytes.Repeat([]byte{0xAA}, 4<<10), logMark); err != nil {
		t.Fatal(err)
	}
}

const logMark = 1<<20 - 4<<10

// A power loss leaves a log in the data disk, which the broker refuses. The next start
// replays it, and nothing on the way says to delete the disk.
func TestPrepareDiskReplaysLog(t *testing.T) {
	dir := testDir(t)
	l := Layout{Home: dir, Data: filepath.Join(dir, "data")}
	d, err := prepareDisk(l, MinDiskSize)
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckBrokerDataDir(l.Data); err != nil {
		t.Fatalf("a new disk: %v", err)
	}
	leaveLog(t, d.path)
	de, ok := IsDataDirError(CheckBrokerDataDir(l.Data))
	if !ok || !de.PendingLog || strings.Contains(de.Fix, "delete") {
		t.Fatalf("a disk with a log: %+v", de)
	}

	// While another program holds it, the start goes on and the disk keeps its log.
	p, _ := windows.UTF16PtrFromString(d.path)
	h, err := windows.CreateFile(p, windows.GENERIC_READ|windows.GENERIC_WRITE, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if r := replayDiskLog(d.path); r.done {
		t.Fatalf("replayed a disk held open: %+v", r)
	}
	_ = windows.CloseHandle(h)

	d2, err := prepareDisk(l, MinDiskSize)
	if err != nil || !d2.replay.done || d2.replay.err != nil {
		t.Fatalf("prepare after a power loss: %+v %v", d2, err)
	}
	if err := CheckBrokerDataDir(l.Data); err != nil {
		t.Fatalf("after the replay: %v", err)
	}
	b := make([]byte, 4<<10)
	f, err := os.Open(d.path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.ReadAt(b, logMark); err != nil || !bytes.Equal(b, make([]byte, len(b))) {
		t.Fatalf("the log's write was not applied: %v, %x...", err, b[:8])
	}
	if u, err := vm.Usage(d.path); err != nil || !u.Sparse {
		t.Fatalf("the disk is no longer sparse: %+v %v", u, err)
	}
	if r := replayDiskLog(d.path); r.done || r.err != nil {
		t.Fatalf("replayed a clean disk: %+v", r)
	}
}

// A log Windows cannot replay is an error in the log, not a refusal here: the broker
// judges the disk.
func TestReplayDiskLogDamaged(t *testing.T) {
	path := filepath.Join(testDir(t), "d.vhdx")
	if err := vm.CreateSparseVHDX(path, MinDiskSize); err != nil {
		t.Fatal(err)
	}
	leaveLog(t, path)
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	h := make([]byte, 80)
	if _, err := f.ReadAt(h, 64<<10); err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("junk"), int64(binary.LittleEndian.Uint64(h[72:]))); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	r := replayDiskLog(path)
	if r.done || r.err == nil || errors.Is(r.err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("a damaged log: %+v", r)
	}
	r.log(slog.New(slog.DiscardHandler), path)
}
