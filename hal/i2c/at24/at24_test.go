// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package at24_test

import (
	"bytes"
	"errors"
	"io"
	"testing"

	hali2c "src.kyanite.computer/embedded-go-hal/i2c"

	"src.kyanite.computer/aspeed-go/hal/i2c/at24"
)

// fakeBus is a 24Cxx behind an i2c.Bus. It refuses anything but a pointer
// write followed by a read, which is all a reader may do.
type fakeBus struct {
	data     []byte
	addr     uint16
	maxRead  int
	failures int
	calls    int
	reads    []int // length of every read
	err      error
}

func (b *fakeBus) Transaction(addr uint16, ops []hali2c.Operation) error {
	b.calls++
	if addr != b.addr {
		return errors.New("NACK")
	}
	if b.failures > 0 {
		b.failures--
		return errors.New("bus error")
	}
	if len(ops) != 2 || len(ops[0].Write) != 2 || len(ops[0].Read) != 0 || len(ops[1].Write) != 0 {
		return errors.New("fake: not a pointer write plus read")
	}
	if b.maxRead > 0 && len(ops[1].Read) > b.maxRead {
		return errors.New("fake: read too long")
	}
	ptr := int(ops[0].Write[0])<<8 | int(ops[0].Write[1])
	if ptr+len(ops[1].Read) > len(b.data) {
		return errors.New("fake: read wraps past the end")
	}
	copy(ops[1].Read, b.data[ptr:])
	b.reads = append(b.reads, len(ops[1].Read))
	return b.err
}

func image(n int) []byte {
	img := make([]byte, n)
	for i := range img {
		img[i] = byte(i*31 + i>>8)
	}
	return img
}

func TestReadAt(t *testing.T) {
	const size = 1000
	img := image(size)
	tests := []struct {
		name    string
		off     int64
		n       int
		chunk   int
		wantN   int
		wantEOF bool
		reads   []int
	}{
		{"one chunk", 0, 10, 64, 10, false, []int{10}},
		{"exact chunk", 5, 64, 64, 64, false, []int{64}},
		{"split in chunks", 3, 150, 64, 150, false, []int{64, 64, 22}},
		{"tiny chunks", 0, 7, 3, 7, false, []int{3, 3, 1}},
		{"whole device", 0, size, 256, size, false, []int{256, 256, 256, 232}},
		{"ends at the last byte", size - 5, 5, 64, 5, false, []int{5}},
		{"runs past the end", size - 5, 20, 64, 5, true, []int{5}},
		{"starts at the end", size, 4, 64, 0, true, nil},
		{"starts past the end", size + 100, 4, 64, 0, true, nil},
		{"empty read", 10, 0, 64, 0, false, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bus := &fakeBus{data: img, addr: 0x51}
			r, err := at24.New(at24.Config{Bus: bus, Addr: 0x51, Size: size, ChunkSize: tc.chunk})
			if err != nil {
				t.Fatal(err)
			}
			buf := make([]byte, tc.n)
			n, err := r.ReadAt(buf, tc.off)
			if n != tc.wantN {
				t.Errorf("n = %d, want %d", n, tc.wantN)
			}
			if tc.wantEOF != errors.Is(err, io.EOF) || (!tc.wantEOF && err != nil) {
				t.Errorf("err = %v, wantEOF = %v", err, tc.wantEOF)
			}
			if tc.wantN > 0 && !bytes.Equal(buf[:n], img[tc.off:int(tc.off)+n]) {
				t.Error("data mismatch")
			}
			if !equal(bus.reads, tc.reads) {
				t.Errorf("transaction lengths = %v, want %v", bus.reads, tc.reads)
			}
		})
	}
}

func equal(a, b []int) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestReadAtFullAddressSpace(t *testing.T) {
	img := image(at24.MaxSize)
	bus := &fakeBus{data: img, addr: 0x50}
	r, err := at24.New(at24.Config{Bus: bus, Size: at24.MaxSize, ChunkSize: 4096})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 100)
	if n, err := r.ReadAt(buf, at24.MaxSize-50); n != 50 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt = %d, %v; want 50, EOF", n, err)
	}
	if !bytes.Equal(buf[:50], img[at24.MaxSize-50:]) {
		t.Error("data mismatch at the top of the 16-bit address space")
	}
}

func TestReadAtNegativeOffset(t *testing.T) {
	r, err := at24.New(at24.Config{Bus: &fakeBus{addr: 0x50}, Size: 16})
	if err != nil {
		t.Fatal(err)
	}
	if n, err := r.ReadAt(make([]byte, 1), -1); n != 0 || err == nil {
		t.Errorf("ReadAt(-1) = %d, %v; want an error", n, err)
	}
}

func TestRetries(t *testing.T) {
	tests := []struct {
		name     string
		failures int
		retries  int
		wantErr  bool
		calls    int
	}{
		{"first try works", 0, 2, false, 1},
		{"works on the last retry", 2, 2, false, 3},
		{"gives up", 3, 2, true, 3},
		{"no retries", 1, 0, true, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			bus := &fakeBus{data: image(64), addr: 0x50, failures: tc.failures}
			r, err := at24.New(at24.Config{Bus: bus, Size: 64, Retries: tc.retries})
			if err != nil {
				t.Fatal(err)
			}
			n, err := r.ReadAt(make([]byte, 8), 0)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr = %v", err, tc.wantErr)
			}
			if tc.wantErr && n != 0 {
				t.Errorf("n = %d after a failed first chunk", n)
			}
			if bus.calls != tc.calls {
				t.Errorf("transactions = %d, want %d", bus.calls, tc.calls)
			}
		})
	}
}

func TestReadAtPartialOnError(t *testing.T) {
	bus := &fakeBus{data: image(128), addr: 0x50}
	var calls int
	flaky := busFunc(func(addr uint16, ops []hali2c.Operation) error {
		calls++
		if calls == 3 {
			return errors.New("bus error")
		}
		return bus.Transaction(addr, ops)
	})
	r, err := at24.New(at24.Config{Bus: flaky, Size: 128, ChunkSize: 16, Retries: 0})
	if err != nil {
		t.Fatal(err)
	}
	n, err := r.ReadAt(make([]byte, 64), 0)
	if n != 32 || err == nil {
		t.Errorf("ReadAt = %d, %v; want 32 bytes and an error", n, err)
	}
}

type busFunc func(uint16, []hali2c.Operation) error

func (f busFunc) Transaction(addr uint16, ops []hali2c.Operation) error { return f(addr, ops) }

func TestConfig(t *testing.T) {
	bus := &fakeBus{}
	tests := []struct {
		name string
		cfg  at24.Config
		ok   bool
	}{
		{"minimal", at24.Config{Bus: bus, Size: 32768}, true},
		{"default config plus required", func() at24.Config {
			c := at24.DefaultConfig()
			c.Bus, c.Size = bus, 8192
			return c
		}(), true},
		{"no bus", at24.Config{Size: 32768}, false},
		{"no size", at24.Config{Bus: bus}, false},
		{"larger than 16-bit addressing", at24.Config{Bus: bus, Size: at24.MaxSize + 1}, false},
		{"10-bit address", at24.Config{Bus: bus, Size: 16, Addr: 0x80}, false},
	}
	for _, tc := range tests {
		_, err := at24.New(tc.cfg)
		if (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
		if err != nil && !errors.Is(err, at24.ErrConfig) {
			t.Errorf("%s: error %v does not wrap ErrConfig", tc.name, err)
		}
	}
}

func TestSize(t *testing.T) {
	r, err := at24.New(at24.Config{Bus: &fakeBus{}, Size: 2048})
	if err != nil {
		t.Fatal(err)
	}
	if r.Size() != 2048 {
		t.Errorf("Size() = %d", r.Size())
	}
}
