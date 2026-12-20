//go:build windows

package engine

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/Higangssh/hyperbutler/internal/vhdxtest"
	"github.com/Higangssh/hyperbutler/internal/vm"
)

// REQ-DISK-011. A power loss leaves a log in the data disk, which the broker refuses. The next start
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
	if err := vhdxtest.LeaveLog(d.path, false); err != nil {
		t.Fatal(err)
	}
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
	if _, err := f.ReadAt(b, vhdxtest.Mark); err != nil || !bytes.Equal(b, make([]byte, len(b))) {
		t.Fatalf("the log's write was not applied: %v, %x...", err, b[:8])
	}
	if u, err := vm.Usage(d.path); err != nil || !u.Sparse {
		t.Fatalf("the disk is no longer sparse: %+v %v", u, err)
	}
	if r := replayDiskLog(d.path); r.done || r.err != nil {
		t.Fatalf("replayed a clean disk: %+v", r)
	}
}

// A log Windows cannot replay: the broker refuses the disk, and the start says why
// instead of "start again".
func TestReplayDiskLogDamaged(t *testing.T) {
	dir := testDir(t)
	l := Layout{Home: dir, Data: filepath.Join(dir, "data")}
	d, err := prepareDisk(l, MinDiskSize)
	if err != nil {
		t.Fatal(err)
	}
	if err := vhdxtest.LeaveLog(d.path, true); err != nil {
		t.Fatal(err)
	}
	d, err = prepareDisk(l, MinDiskSize)
	if err != nil || d.replay.done || d.replay.err == nil || errors.Is(d.replay.err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("a damaged log: %+v %v", d, err)
	}
	refused := codeErr(CodeBrokerRefused, fmt.Errorf("engine: %w", CheckBrokerDataDir(l.Data)))
	got := d.replay.explain(refused, d.path)
	if ErrorCode(got) != CodeDataDisk || !errors.Is(got, d.replay.err) || !strings.Contains(got.Error(), "copy the file") || strings.Contains(got.Error(), "start again") {
		t.Errorf("explained as %v", got)
	}

	// Everything else keeps the broker's words.
	acl := codeErr(CodeBrokerRefused, &DataDirError{Dir: dir, Reason: "DACL", Fix: fixAccess})
	gone := codeErr(CodeBrokerUnavailable, errors.New("no pipe"))
	for _, c := range []struct {
		r   replayResult
		err error
	}{
		{d.replay, acl}, {d.replay, gone}, {replayResult{}, refused}, {replayResult{done: true}, refused},
		{replayResult{err: fmt.Errorf("open: %w", windows.ERROR_SHARING_VIOLATION)}, refused},
	} {
		if got := c.r.explain(c.err, d.path); got != c.err { //nolint:errorlint // the same error, not one that wraps it
			t.Errorf("%+v changed %v to %v", c.r, c.err, got)
		}
	}
}

// A differencing disk is a refusal with or without a pending log.
func TestCheckBrokerDataDirDifferencing(t *testing.T) {
	dir := testDir(t)
	l := Layout{Home: dir, Data: filepath.Join(dir, "data")}
	d, err := prepareDisk(l, MinDiskSize)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(d.path)
	if err != nil {
		t.Fatal(err)
	}
	// The metadata table, and its File Parameters entry: the GUID, then the value's
	// offset. The log region has copies of both, so take the last table.
	meta := bytes.LastIndex(b, []byte("metadata"))
	if meta < 0 {
		t.Fatal("no metadata table")
	}
	e := bytes.Index(b[meta:], []byte{0x37, 0x67, 0xa1, 0xca, 0x36, 0xfa, 0x43, 0x4d, 0xb3, 0xb6, 0x33, 0xf0, 0xaa, 0x44, 0xe7, 0x6b})
	if e < 0 {
		t.Fatal("no file parameters")
	}
	e += meta
	flags := int64(meta) + int64(binary.LittleEndian.Uint32(b[e+16:])) + 4
	f, err := os.OpenFile(d.path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte{b[flags] | 2}, flags) // HasParent
	if cerr := f.Close(); err != nil || cerr != nil {
		t.Fatal(err, cerr)
	}
	for _, log := range []bool{false, true} {
		if log {
			if err := vhdxtest.LeaveLog(d.path, false); err != nil {
				t.Fatal(err)
			}
		}
		de, ok := IsDataDirError(CheckBrokerDataDir(l.Data))
		if !ok || de.PendingLog || de.Fixable || !strings.Contains(de.Reason, "differencing") {
			t.Errorf("pending log %v: %+v", log, de)
		}
	}
}
