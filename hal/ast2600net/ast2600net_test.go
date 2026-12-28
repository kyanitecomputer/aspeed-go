// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package ast2600net

import (
	"errors"
	"slices"
	"testing"

	"src.kyanite.computer/aspeed-go/hal/scu"
)

// unit is the SCU with its key and its pairs of set and clear registers. A
// stuck unit ignores the clear registers.
type unit struct {
	regs   map[uint32]uint32
	stuck  bool
	writes []uint32
}

func newUnit() *unit {
	return &unit{regs: map[uint32]uint32{
		offReset1: 0xf7c3fed8, offReset2: 0x0dfffffc,
		offClockStop1: 0xffff7f8a, offClockStop2: 0xfff0fff0,
	}}
}

func (u *unit) Read(addr uint32) uint32 { return u.regs[addr-scu.AST2500Base] }

func (u *unit) Write(addr, val uint32) {
	switch off := addr - scu.AST2500Base; off {
	case 0:
		u.regs[0] = 0
		if val == 0x1688a8a8 {
			u.regs[0] = 1
		}
	case offReset1, offReset2, offClockStop1, offClockStop2:
		if u.regs[0] == 1 {
			u.regs[off] |= val
			u.writes = append(u.writes, off)
		}
	case offReset1 + offClear, offReset2 + offClear, offClockStop1 + offClear, offClockStop2 + offClear:
		if u.regs[0] == 1 && !u.stuck {
			u.regs[off-offClear] &^= val
			u.writes = append(u.writes, off)
		}
	}
}

func TestEnableMAC(t *testing.T) {
	want := [...]control{
		{0x40, 0x0000_0800, 0x80, 0x0010_0000},
		{0x40, 0x0000_1000, 0x80, 0x0020_0000},
		{0x50, 0x0010_0000, 0x90, 0x0010_0000},
		{0x50, 0x0020_0000, 0x90, 0x0020_0000},
	}
	if len(macs) != len(want) {
		t.Fatalf("%d MACs, want %d", len(macs), len(want))
	}
	for i, c := range want {
		u, before := newUnit(), newUnit()
		if err := enableMAC(scu.Unit{Registers: u}, i+1); err != nil {
			t.Fatalf("MAC %d: %v", i+1, err)
		}
		before.regs[c.resetReg] &^= c.reset
		before.regs[c.clockReg] &^= c.clock
		before.regs[offReset2] &^= resetMDIO
		for off, want := range before.regs {
			if got := u.regs[off]; got != want {
				t.Errorf("MAC %d: register %#x = %#08x, want %#08x", i+1, off, got, want)
			}
		}
		// The clock runs before the reset ends.
		order := []uint32{c.resetReg, c.clockReg + offClear, c.resetReg + offClear, offReset2 + offClear}
		if !slices.Equal(u.writes, order) {
			t.Errorf("MAC %d: writes to %#x, want %#x", i+1, u.writes, order)
		}
	}
}

func TestEnableMACErrors(t *testing.T) {
	for _, mac := range []int{0, 5} {
		if err := enableMAC(scu.Unit{Registers: newUnit()}, mac); !errors.Is(err, ErrNoMAC) {
			t.Errorf("MAC %d: %v, want ErrNoMAC", mac, err)
		}
	}
	u := newUnit()
	u.stuck = true
	if err := enableMAC(scu.Unit{Registers: u}, 3); !errors.Is(err, ErrOff) {
		t.Errorf("stuck MAC: %v, want ErrOff", err)
	}
}
