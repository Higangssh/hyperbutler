//go:build windows

package main

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Higangssh/hyperbutler/internal/engine"
	"github.com/Higangssh/hyperbutler/internal/vm"
)

// The disk of a running VM has a pending log, and so has one a power loss left. The
// doctor must not call either broken, nor say to delete it.
func TestDataDirCheckPendingLog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")
	if err := engine.MkdirPrivate(dir); err != nil {
		t.Fatal(err)
	}
	disk := filepath.Join(dir, "data.vhdx")
	if err := vm.CreateSparseVHDX(disk, engine.MinDiskSize); err != nil {
		t.Fatal(err)
	}
	if c, ok := dataDirCheck(dir, false); !ok || c.Status != doctorOK {
		t.Skipf("the service's check refuses a new disk here: %+v", c) // an elevated run: owned by Administrators
	}
	f, err := os.OpenFile(disk, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, at := range []int64{64 << 10, 128 << 10} {
		h := make([]byte, 4<<10)
		if _, err := f.ReadAt(h, at); err != nil {
			t.Fatal(err)
		}
		copy(h[48:64], bytes.Repeat([]byte{1}, 16)) // the log's GUID
		binary.LittleEndian.PutUint32(h[4:], 0)
		binary.LittleEndian.PutUint32(h[4:], crc32.Checksum(h, crc32.MakeTable(crc32.Castagnoli)))
		if _, err := f.WriteAt(h, at); err != nil {
			t.Fatal(err)
		}
	}
	_ = f.Close()
	if c, _ := dataDirCheck(dir, true); c.Status != doctorOK {
		t.Errorf("running: %+v", c)
	}
	c, _ := dataDirCheck(dir, false)
	if c.Status != doctorInfo || strings.Contains(c.Summary+c.Fix, "delete") {
		t.Errorf("after a power loss: %+v", c)
	}
}
