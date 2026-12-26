// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package hostbridge_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"src.kyanite.computer/aspeed-go/hal/hostbridge"
	"src.kyanite.computer/aspeed-go/hal/scu"
)

const (
	scu00  = 0x1e6e2000
	scu04  = 0x1e6e2004
	scu2c  = 0x1e6e202c
	scu180 = 0x1e6e2180
	hicr5  = 0x1e789080
	hicrb  = 0x1e789100
)

type write struct{ addr, val uint32 }

// fake is the SCU, which ignores writes while it is locked, and the LPC
// controller. Writes to the addresses in stuck are lost. host runs after each
// write of the BMC.
type fake struct {
	regs   map[uint32]uint32
	stuck  map[uint32]bool
	writes []write
	host   func()
}

// newFake has the values of the board under cairn: HICR5 and SCU180 are those
// after power-on.
func newFake() *fake {
	return &fake{stuck: map[uint32]bool{}, regs: map[uint32]uint32{
		scu04: 0xf7cfe6d8, scu2c: 0x00200000, scu180: 0x000c007b, hicr5: 0x400,
	}}
}

func (f *fake) Read(addr uint32) uint32 { return f.regs[addr] }

func (f *fake) Write(addr, val uint32) {
	f.writes = append(f.writes, write{addr, val})
	if f.host != nil {
		defer f.host()
	}
	switch {
	case f.stuck[addr]:
	case addr == scu00:
		f.regs[addr] = 0
		if val == 0x1688a8a8 {
			f.regs[addr] = 1
		}
	case addr&^0xfff == scu00 && f.regs[scu00] == 0:
	default:
		f.regs[addr] = val
	}
}

func (f *fake) config() hostbridge.Config {
	cfg := hostbridge.DefaultConfig()
	cfg.SCU, cfg.Registers = scu.Unit{Registers: f}, f
	return cfg
}

func TestClose(t *testing.T) {
	f := newFake()
	if err := hostbridge.Check(f.config()); !errors.Is(err, hostbridge.ErrOpen) || len(f.writes) != 0 {
		t.Errorf("Check after power-on = %v, writes %x", err, f.writes)
	}
	if err := hostbridge.Close(f.config()); err != nil {
		t.Fatal(err)
	}
	want := []write{
		{hicrb, 0x40},
		{hicr5, 0},
		{scu00, 0x1688a8a8}, {scu180, 0x000c0039}, {scu00, 1},
		{scu00, 0x1688a8a8}, {scu2c, 0x03e00401}, {scu00, 1},
	}
	if !slices.Equal(f.writes, want) {
		t.Errorf("writes %x, want %x", f.writes, want)
	}

	// The registers survive the reset of a restart.
	n := len(f.writes)
	if err := hostbridge.Close(f.config()); err != nil || len(f.writes) != n {
		t.Errorf("closing again: %v, writes %x", err, f.writes[n:])
	}
}

func TestCloseKeepsTheOtherBits(t *testing.T) {
	f := newFake()
	f.regs[hicrb], f.regs[hicr5] = 0xff3f, 0xffffffff
	f.regs[scu2c], f.regs[scu180], f.regs[scu04] = 0, 0xffffffff, 0
	if err := hostbridge.Close(f.config()); err != nil {
		t.Fatal(err)
	}
	for addr, want := range map[uint32]uint32{
		hicrb: 0xff7f, hicr5: 0xfffffaff, scu2c: 0x03c00401, scu180: 0xffffbdbd, scu04: 1 << 25,
	} {
		if got := f.regs[addr]; got != want {
			t.Errorf("%#x = %#x, want %#x", addr, got, want)
		}
	}
}

// TestCloseReportsWhatStaysOpen also checks that the other bridges close.
func TestCloseReportsWhatStaysOpen(t *testing.T) {
	names := map[uint32]string{hicrb: "HICRB", hicr5: "HICR5", scu180: "SCU180", scu2c: "SCU2C", scu04: "SCU04"}
	for addr, name := range names {
		f := newFake()
		f.regs[scu04] &^= 1 << 25
		f.stuck[addr] = true
		err := hostbridge.Close(f.config())
		if !errors.Is(err, hostbridge.ErrOpen) {
			t.Errorf("%s stuck: %v, want ErrOpen", name, err)
			continue
		}
		for _, other := range names {
			if strings.Contains(err.Error(), other+"=") != (other == name) {
				t.Errorf("%s stuck: %v", name, err)
			}
		}
	}
}

// attack has the host open iLPC2AHB through P2A and P2A through iLPC2AHB, as
// long as it has one of them, up to n times.
func (f *fake) attack(n int) (used *int) {
	used = new(int)
	f.host = func() {
		p2a := f.regs[scu180]&(1<<1) != 0 && f.regs[scu2c]&(1<<23) == 0
		ilpc := f.regs[hicrb]&(1<<6) == 0
		switch {
		case *used == n:
			return
		case p2a && !ilpc:
			f.regs[hicrb] &^= 1 << 6
		case ilpc && !p2a:
			f.regs[scu180] |= 1 << 1
			f.regs[scu2c] &^= 1 << 23
		default:
			return
		}
		*used++
	}
	return used
}

func TestCloseAgainstAHostThatWrites(t *testing.T) {
	for _, n := range []int{1, 2, 7, 50} {
		f := newFake()
		used := f.attack(n)
		if err := hostbridge.Close(f.config()); err != nil {
			t.Errorf("a host that opens a bridge %d times: %v", n, err)
		}
		if err := hostbridge.Check(f.config()); err != nil || *used != n {
			t.Errorf("after %d of %d attempts: %v", *used, n, err)
		}
	}
}

func TestCloseGivesUp(t *testing.T) {
	f := newFake()
	f.attack(-1)
	if err := hostbridge.Close(f.config()); !errors.Is(err, hostbridge.ErrOpen) {
		t.Errorf("a host that always wins: %v, want ErrOpen", err)
	}
	f = newFake()
	f.stuck[hicrb] = true
	if err := hostbridge.Close(f.config()); !errors.Is(err, hostbridge.ErrOpen) || len(f.writes) > 200 {
		t.Errorf("a stuck register: %v after %d writes, want ErrOpen", err, len(f.writes))
	}
}
