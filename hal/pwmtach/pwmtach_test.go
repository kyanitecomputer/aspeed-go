// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package pwmtach_test

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"src.kyanite.computer/aspeed-go/hal/pwmtach"
	"src.kyanite.computer/aspeed-go/hal/scu"
)

const (
	ptcr  = 0x1e786000
	scu88 = 0x1e6e2088
)

type write struct{ addr, val uint32 }

// fake is the SCU and a controller with a fan on each input: counts is what it
// measures there, 0 for one that never gives a pulse.
type fake struct {
	regs   map[uint32]uint32
	counts [pwmtach.NumTachs]uint32
	at     time.Time // of the trigger
	writes []write
	dead   bool   // writes to the controller are lost
	held   bool   // the reset stays
	stale  uint32 // a result that never goes away
}

func newFake() *fake {
	return &fake{regs: map[uint32]uint32{
		0x1e6e2004: 0xf7cfe6d8, // as cairn finds it
		scu88:      0xc3000000,
		ptcr:       0xffff0000, // undefined after power-on
	}}
}

func (f *fake) Read(addr uint32) uint32 {
	if addr != ptcr+0x2c {
		return f.regs[addr]
	}
	if f.stale != 0 {
		return f.stale
	}
	for n, count := range f.counts {
		if f.regs[ptcr+0x28] == 1<<n && f.regs[ptcr]>>(16+n)&1 != 0 && count != 0 &&
			time.Since(f.at) >= 20*time.Millisecond {
			return 1<<31 | count
		}
	}
	return 0x12345 // a partial measurement
}

func (f *fake) Write(addr, val uint32) {
	f.writes = append(f.writes, write{addr, val})
	if addr == ptcr+0x28 && val&^f.regs[addr] != 0 {
		f.at = time.Now()
	}
	if f.dead && addr >= ptcr || f.held && addr == 0x1e6e2004 {
		return
	}
	f.regs[addr] = val
}

func (f *fake) config(tachs uint16) pwmtach.Config {
	cfg := pwmtach.DefaultConfig()
	cfg.Tachs, cfg.Registers, cfg.SCU = tachs, f, scu.Unit{Registers: f}
	return cfg
}

// TestStart checks that the inputs start last and that no output does.
func TestStart(t *testing.T) {
	f := newFake()
	if _, err := pwmtach.New(f.config(0x0d)); err != nil {
		t.Fatal(err)
	}
	want := []write{
		{0x1e6e2000, 0x1688a8a8}, {0x1e6e2004, 0xf7cfe4d8}, {0x1e6e2000, 1},
		{ptcr + 0x40, 0}, {ptcr + 0x04, 0xff11},
		{ptcr + 0x10, 0x10000001}, {ptcr + 0x14, 0x10000000},
		{ptcr + 0x20, 0}, {ptcr + 0x60, 0}, {ptcr + 0x28, 0}, {ptcr + 0x30, 0},
		{ptcr, 0x000d0001},
	}
	if !slices.Equal(f.writes, want) {
		t.Errorf("writes %x, want %x", f.writes, want)
	}
}

func TestStartLeavesARunningPWMAlone(t *testing.T) {
	f := newFake()
	f.regs[scu88] |= 1
	if _, err := pwmtach.New(f.config(1)); !errors.Is(err, pwmtach.ErrPWMPins) {
		t.Errorf("New = %v, want ErrPWMPins", err)
	}
	if len(f.writes) != 0 {
		t.Errorf("writes %x", f.writes)
	}
}

func TestRPM(t *testing.T) {
	tests := []struct {
		name  string
		count uint32
		rpm   uint32
		took  time.Duration
	}{
		{"219 Hz, seen on the board", 27397, 6570, 20 * time.Millisecond},
		{"fast", 6000, 30000, 20 * time.Millisecond},
		{"slowest", 0xffffe, 171, 20 * time.Millisecond},
		{"counter ran over", 0xfffff, 0, 20 * time.Millisecond},
		{"stands still", 0, 0, 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake()
				f.counts[0], f.counts[2] = 1000, tt.count
				c, err := pwmtach.New(f.config(0x0d))
				if err != nil {
					t.Fatal(err)
				}
				for range 2 { // each measurement needs a trigger of its own
					start := time.Now()
					if rpm, err := c.RPM(2); err != nil || rpm != tt.rpm {
						t.Errorf("RPM = %d, %v, want %d", rpm, err, tt.rpm)
					}
					if took := time.Since(start); took != tt.took {
						t.Errorf("took %v, want %v", took, tt.took)
					}
				}
			})
		})
	}
}

// TestDeadController tells a controller that does not run from a fan that
// stands still.
func TestDeadController(t *testing.T) {
	for name, set := range map[string]func(*fake){
		"loses writes":  func(f *fake) { f.dead = true },
		"held in reset": func(f *fake) { f.held = true },
	} {
		f := newFake()
		set(f)
		if _, err := pwmtach.New(f.config(1)); !errors.Is(err, pwmtach.ErrDead) {
			t.Errorf("%s: New = %v, want ErrDead", name, err)
		}
	}
	for name, set := range map[string]func(*fake){
		"reset":     func(f *fake) { f.regs[0x1e6e2004] |= 1 << 9 },
		"no clock":  func(f *fake) { f.regs[ptcr] &^= 1 },
		"input off": func(f *fake) { f.regs[ptcr] &^= 1 << 16 },
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake()
				c, err := pwmtach.New(f.config(1))
				if err != nil {
					t.Fatal(err)
				}
				set(f)
				if rpm, err := c.RPM(0); !errors.Is(err, pwmtach.ErrDead) {
					t.Errorf("RPM = %d, %v, want ErrDead", rpm, err)
				}
				f.stale = 1<<31 | 27397
				if rpm, err := c.RPM(0); !errors.Is(err, pwmtach.ErrDead) {
					t.Errorf("with an old result: RPM = %d, %v, want ErrDead", rpm, err)
				}
			})
		})
	}
}

func TestErrors(t *testing.T) {
	f := newFake()
	if _, err := pwmtach.New(f.config(0)); !errors.Is(err, pwmtach.ErrConfig) {
		t.Errorf("no tachometers: %v", err)
	}
	c, err := pwmtach.New(f.config(0x0d))
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{-1, 1, 16} {
		if _, err := c.RPM(n); !errors.Is(err, pwmtach.ErrTach) {
			t.Errorf("RPM(%d): %v", n, err)
		}
	}
}
