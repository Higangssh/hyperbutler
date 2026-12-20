// Package vhdxtest makes VHDX files look as a power loss leaves them, for tests.
package vhdxtest

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
)

// Mark is where LeaveLog's entry writes 4 KiB of zeros: the unused end of the first MiB.
const Mark = 1<<20 - 4<<10

// LeaveLog gives the VHDX at path a pending log: both headers name one, it holds one
// entry that zeroes 4 KiB at Mark, and Mark is filled with 0xAA, so a replay shows. With
// damaged, the entry is junk, which Windows refuses as corrupt.
func LeaveLog(path string, damaged bool) (err error) {
	f, err := os.OpenFile(path, os.O_RDWR, 0) //nolint:gosec // G304: a test's own file
	if err != nil {
		return err
	}
	defer func() {
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	size := uint64(fi.Size()) //nolint:gosec // G115: a file size is not negative
	le := binary.LittleEndian
	seal := func(b []byte) {
		le.PutUint32(b[4:], 0)
		le.PutUint32(b[4:], crc32.Checksum(b, crc32.MakeTable(crc32.Castagnoli)))
	}
	guid := []byte("hb-test-log-guid")
	var logAt uint64
	for _, at := range []int64{64 << 10, 128 << 10} {
		h := make([]byte, 4<<10)
		if _, err := f.ReadAt(h, at); err != nil {
			return err
		}
		if !bytes.Equal(h[:4], []byte("head")) {
			return fmt.Errorf("vhdxtest: no VHDX header at %d", at)
		}
		logAt = le.Uint64(h[72:])
		copy(h[48:64], guid)
		seal(h)
		if _, err := f.WriteAt(h, at); err != nil {
			return err
		}
	}
	e := make([]byte, 4<<10)
	copy(e, "loge")
	le.PutUint32(e[8:], 4<<10) // entry length; the tail is 0
	le.PutUint64(e[16:], 1)    // sequence number
	le.PutUint32(e[24:], 1)    // descriptors
	copy(e[32:48], guid)
	le.PutUint64(e[48:], size)
	le.PutUint64(e[56:], size)
	d := e[64:96]
	copy(d, "zero")
	le.PutUint64(d[8:], 4<<10)
	le.PutUint64(d[16:], Mark)
	le.PutUint64(d[24:], 1)
	seal(e)
	if damaged {
		copy(e, "junk")
	}
	if _, err := f.WriteAt(e, int64(logAt)); err != nil { //nolint:gosec // G115: an offset in a test file
		return err
	}
	_, err = f.WriteAt(bytes.Repeat([]byte{0xAA}, 4<<10), Mark)
	return err
}
