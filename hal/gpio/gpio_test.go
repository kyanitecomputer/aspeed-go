// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package gpio_test

import (
	"errors"
	"slices"
	"sync"
	"testing"

	"src.kyanite.computer/aspeed-go/hal/gpio"
)

const base = 0x1000

type write struct{ off, val uint32 }

// fake models the banks: a data register reads the levels of the pins, which
// are the latch for outputs and the outside for inputs, and the data read
// registers return the latch. The offsets restate the datasheet on purpose, so
// that a typo in the driver fails the tests.
type fake struct {
	mu      sync.Mutex
	latch   [8]uint32
	dir     [8]uint32
	keep    [8]uint32
	outside [8]uint32
	stuck   [8]uint32 // pins of another command source
	writes  []write
	t       *testing.T
}

var (
	dataRegs = []uint32{0x000, 0x020, 0x070, 0x078, 0x080, 0x088, 0x1e0, 0x1e8}
	dirRegs  = []uint32{0x004, 0x024, 0x074, 0x07c, 0x084, 0x08c, 0x1e4, 0x1ec}
	keepRegs = []uint32{0x01c, 0x03c, 0x0ac, 0x0fc, 0x12c, 0x15c, 0x18c, 0x1bc}
)

func (f *fake) Read(addr uint32) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	off := addr - base
	if i := slices.Index(dataRegs, off); i >= 0 {
		return f.latch[i]&f.dir[i] | f.outside[i]&^f.dir[i]
	}
	if i := slices.Index(dirRegs, off); i >= 0 {
		return f.dir[i]
	}
	if i := slices.Index(keepRegs, off); i >= 0 {
		return f.keep[i]
	}
	if i := int(off-0xc0) / 4; off >= 0xc0 && off%4 == 0 && i < 8 {
		return f.latch[i]
	}
	f.t.Errorf("read of %#x", off)
	return 0
}

func (f *fake) Write(addr, val uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	off := addr - base
	f.writes = append(f.writes, write{off, val})
	if i := slices.Index(dataRegs, off); i >= 0 {
		f.latch[i] = f.latch[i]&f.stuck[i] | val&^f.stuck[i]
	} else if i := slices.Index(dirRegs, off); i >= 0 {
		f.dir[i] = f.dir[i]&f.stuck[i] | val&^f.stuck[i]
	} else if i := slices.Index(keepRegs, off); i >= 0 {
		f.keep[i] = f.keep[i]&f.stuck[i] | val&^f.stuck[i]
	} else {
		f.t.Errorf("write of %#x", off)
	}
}

func newLine(t *testing.T, f *fake, p gpio.Pin) *gpio.Line {
	t.Helper()
	f.t = t
	l, err := gpio.New(gpio.Config{Base: base, Registers: f}).Line(p)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func high(t *testing.T, l *gpio.Line) bool {
	t.Helper()
	v, err := l.IsHigh()
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestPin(t *testing.T) {
	c := gpio.New(gpio.DefaultConfig())
	tests := []struct {
		pin  gpio.Pin
		name string
		ok   bool
	}{
		{0, "A0", true},
		{25, "D1", true},
		{56, "H0", true},
		{207, "Z7", true},
		{208, "AA0", true},
		{219, "AB3", true},
		{220, "AB4", false},
		{223, "AB7", false},
		{231, "AC7", true},
		{232, "AD0", false},
		{255, "AF7", false},
	}
	for _, tt := range tests {
		if got := tt.pin.String(); got != tt.name {
			t.Errorf("pin %d = %s, want %s", uint8(tt.pin), got, tt.name)
		}
		l, err := c.Line(tt.pin)
		if (err == nil) != tt.ok || err != nil && !errors.Is(err, gpio.ErrPin) {
			t.Errorf("Line(%s): %v, want ok = %v", tt.name, err, tt.ok)
		}
		if err == nil && l.Pin() != tt.pin {
			t.Errorf("Line(%s) is pin %s", tt.name, l.Pin())
		}
	}
}

func TestReadsWriteNothing(t *testing.T) {
	for _, tt := range []struct {
		pin  gpio.Pin
		bank int
		bit  int
	}{{56, 1, 24}, {64, 2, 0}, {112, 3, 16}, {134, 4, 6}, {160, 5, 0}, {192, 6, 0}, {231, 7, 7}} {
		f := &fake{}
		l := newLine(t, f, tt.pin)
		if high(t, l) {
			t.Errorf("%s is high", tt.pin)
		}
		f.outside[tt.bank] = 1 << tt.bit
		if !high(t, l) || l.IsOutput() {
			t.Errorf("%s: high = %v, output = %v", tt.pin, high(t, l), l.IsOutput())
		}
		if set, _ := l.IsSetHigh(); set {
			t.Errorf("%s: the latch follows the pin", tt.pin)
		}
		if len(f.writes) != 0 {
			t.Errorf("%s: writes %x", tt.pin, f.writes)
		}
	}
}

func TestDriveSetsTheLatchFirst(t *testing.T) {
	const d1 = 1 << 25
	f := &fake{}
	l := newLine(t, f, 25)
	if err := l.Drive(true); err != nil {
		t.Fatal(err)
	}
	want := []write{{0x000, d1}, {0x004, d1}}
	if !slices.Equal(f.writes, want) {
		t.Fatalf("writes %x, want %x", f.writes, want)
	}
	if err := l.SetLow(); err != nil || high(t, l) {
		t.Errorf("SetLow: %v, high = %v", err, high(t, l))
	}
	if err := l.SetHigh(); err != nil || !high(t, l) {
		t.Errorf("SetHigh: %v, high = %v", err, high(t, l))
	}
	if err := l.Release(); err != nil {
		t.Error(err)
	}
	if set, _ := l.IsSetHigh(); l.IsOutput() || !set {
		t.Errorf("after Release: output = %v, latch = %v", l.IsOutput(), set)
	}
}

// TestLevelsStayOutOfTheLatch has a button pressed while another pin of its
// bank changes: the latch of the pin that forwards the button must not follow.
func TestLevelsStayOutOfTheLatch(t *testing.T) {
	const (
		a3 = 1 << 3
		d1 = 1 << 25
		d3 = 1 << 27
	)
	f := &fake{}
	f.latch[0], f.dir[0] = d1|d3, d3 // D1 is an input, and low
	if err := newLine(t, f, 3).Drive(false); err != nil {
		t.Error(err)
	}
	if f.latch[0] != d1|d3 || f.dir[0] != a3|d3 {
		t.Errorf("latch %#x, direction %#x, want %#x and %#x", f.latch[0], f.dir[0], d1|d3, a3|d3)
	}
	f.outside[0] = 0xffffffff
	if err := newLine(t, f, 27).Drive(false); err != nil {
		t.Error(err)
	}
	if f.latch[0] != d1 {
		t.Errorf("latch %#x, want %#x", f.latch[0], d1)
	}
}

// TestIgnoredChange has a pin that is not the ARM's: an output must not start
// with a level that nobody asked for.
func TestIgnoredChange(t *testing.T) {
	const d1 = 1 << 25
	f := &fake{}
	f.stuck[0] = d1
	l := newLine(t, f, 25)
	for name, change := range map[string]func() error{
		"Drive":   func() error { return l.Drive(true) },
		"SetHigh": l.SetHigh,
	} {
		if err := change(); !errors.Is(err, gpio.ErrIgnored) {
			t.Errorf("%s = %v, want ErrIgnored", name, err)
		}
	}
	for _, w := range f.writes {
		if w.off == 0x004 {
			t.Error("the direction was written after the latch refused")
		}
	}
	if err := l.Drive(false); !errors.Is(err, gpio.ErrIgnored) {
		t.Errorf("Drive with a stuck direction = %v, want ErrIgnored", err)
	}
	f.dir[0] = d1
	if err := l.Release(); !errors.Is(err, gpio.ErrIgnored) {
		t.Errorf("Release = %v, want ErrIgnored", err)
	}
}

func TestInputOnly(t *testing.T) {
	for _, tt := range []struct {
		pin gpio.Pin
		ok  bool
	}{{175, true}, {176, false}, {191, false}, {192, true}} {
		f := &fake{}
		l := newLine(t, f, tt.pin)
		for name, change := range map[string]func() error{
			"Drive":   func() error { return l.Drive(true) },
			"SetHigh": l.SetHigh,
			"SetLow":  l.SetLow,
			"Keep":    func() error { return l.KeepOverReset(true) },
		} {
			if err := change(); (err == nil) != tt.ok || err != nil && !errors.Is(err, gpio.ErrInputOnly) {
				t.Errorf("%s of %s = %v, want ok = %v", name, tt.pin, err, tt.ok)
			}
		}
		if err := l.Release(); err != nil {
			t.Errorf("Release of %s = %v", tt.pin, err)
		}
		if !tt.ok && len(f.writes) != 0 {
			t.Errorf("%s: writes %x", tt.pin, f.writes)
		}
	}
}

func TestKeepOverReset(t *testing.T) {
	for _, tt := range []struct {
		pin  gpio.Pin
		bank int
		bit  int
	}{{25, 0, 25}, {56, 1, 24}, {64, 2, 0}, {112, 3, 16}, {134, 4, 6}, {160, 5, 0}, {192, 6, 0}, {231, 7, 7}} {
		f := &fake{}
		const other = 1 << 13
		f.keep[tt.bank] = other
		l := newLine(t, f, tt.pin)
		if err := l.KeepOverReset(true); err != nil || f.keep[tt.bank] != 1<<tt.bit|other {
			t.Errorf("%s: %v, keep = %#x", tt.pin, err, f.keep[tt.bank])
		}
		if err := l.KeepOverReset(false); err != nil || f.keep[tt.bank] != other {
			t.Errorf("%s: %v, keep = %#x, want only the other pin", tt.pin, err, f.keep[tt.bank])
		}
		if f.latch != [8]uint32{} || f.dir != [8]uint32{} {
			t.Errorf("%s: the pin itself changed", tt.pin)
		}
	}
}

func TestConcurrentLines(t *testing.T) {
	f := &fake{t: t}
	c := gpio.New(gpio.Config{Base: base, Registers: f})
	var wg sync.WaitGroup
	for p := range gpio.Pin(32) {
		l, err := c.Line(p)
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			if err := l.Drive(true); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if f.latch[0] != 0xffffffff || f.dir[0] != 0xffffffff {
		t.Errorf("latch %#x, direction %#x", f.latch[0], f.dir[0])
	}
}
