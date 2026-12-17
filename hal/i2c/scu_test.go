// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package i2c_test

import (
	"errors"
	"testing"

	"src.kyanite.computer/aspeed-go/hal/i2c"
)

const (
	scuBase = 0x2000
	hpll792 = 0x93000400 // AST2500 reset value: CLKIN * 33 = 792 MHz
)

// scuRegs is a register file that records the order of writes.
type scuRegs struct {
	regs   map[uint32]uint32
	writes [][2]uint32
	// locked makes writes to registers other than the key a no-op, as the
	// SCU does until the key is written.
	locked bool
}

func newSCU(values map[uint32]uint32) *scuRegs {
	s := &scuRegs{regs: map[uint32]uint32{}, locked: true}
	for off, v := range values {
		s.regs[scuBase+off] = v
	}
	return s
}

func (s *scuRegs) Read(addr uint32) uint32 {
	if addr == scuBase && !s.locked {
		return 1
	}
	if addr == scuBase {
		return 0
	}
	return s.regs[addr]
}

func (s *scuRegs) Write(addr, val uint32) {
	s.writes = append(s.writes, [2]uint32{addr - scuBase, val})
	if addr == scuBase {
		s.locked = val != 0x1688a8a8
		return
	}
	if !s.locked {
		s.regs[addr] = val
	}
}

func TestAPBClockHz(t *testing.T) {
	tests := []struct {
		name   string
		strap  uint32
		hpll   uint32
		clksel uint32
		want   uint32
	}{
		{"reset values, PCLK = HPLL/16", 0, hpll792, 3 << 23, 49500000},
		{"HPLL/4", 0, hpll792, 0, 198000000},
		{"HPLL/32", 0, hpll792, 7 << 23, 24750000},
		{"25 MHz CLKIN", 1 << 23, hpll792, 3 << 23, 51562500},
		{"bypass runs from CLKIN", 0, hpll792 | 1<<20, 3 << 23, 1500000},
		{"post divider", 0, 0x93000400 | 1<<13, 3 << 23, 24750000},
		{"denominator", 0, 0x93000400 | 1, 3 << 23, 24750000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newSCU(map[uint32]uint32{0x70: tc.strap, 0x24: tc.hpll, 0x08: tc.clksel})
			s := i2c.SCU{Base: scuBase, Registers: r}
			if got := s.APBClockHz(); got != tc.want {
				t.Errorf("APBClockHz() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestReleaseReset(t *testing.T) {
	t.Run("held in reset", func(t *testing.T) {
		r := newSCU(map[uint32]uint32{0x04: 0xf7cffedc})
		(i2c.SCU{Base: scuBase, Registers: r}).ReleaseReset()
		if got, want := r.regs[scuBase+4], uint32(0xf7cffed8); got != want {
			t.Errorf("SCU04 = %#x, want %#x", got, want)
		}
		if !r.locked {
			t.Error("SCU left unlocked")
		}
		first, last := r.writes[0], r.writes[len(r.writes)-1]
		if first != [2]uint32{0, 0x1688a8a8} || last != [2]uint32{0, 1} {
			t.Errorf("write sequence %x does not unlock first and lock last", r.writes)
		}
	})
	t.Run("already released", func(t *testing.T) {
		r := newSCU(map[uint32]uint32{0x04: 0xf70ea098})
		(i2c.SCU{Base: scuBase, Registers: r}).ReleaseReset()
		if len(r.writes) != 0 {
			t.Errorf("wrote to a released reset: %x", r.writes)
		}
	})
	t.Run("loader left the SCU unlocked", func(t *testing.T) {
		r := newSCU(map[uint32]uint32{0x04: 0x4})
		r.locked = false
		(i2c.SCU{Base: scuBase, Registers: r}).ReleaseReset()
		if r.locked || r.regs[scuBase+4] != 0 {
			t.Errorf("locked=%v SCU04=%#x", r.locked, r.regs[scuBase+4])
		}
		for _, w := range r.writes {
			if w[0] == 0 {
				t.Errorf("rewrote the protection key: %x", r.writes)
			}
		}
	})
}

func TestEnablePins(t *testing.T) {
	tests := []struct {
		bus    int
		reg    uint32
		bits   uint32
		strap  uint32
		wantOK bool
	}{
		{1, 0xa4, 0x3 << 12, 0, true},
		{2, 0xa4, 0x3 << 14, 0, true},
		{3, 0x90, 1 << 16, 0, true},
		{8, 0x90, 1 << 21, 0, true},
		{14, 0x90, 1 << 27, 0, true},
		{10, 0x90, 1 << 23, 0, true},
		{10, 0x90, 0, 1, false}, // SD1 owns the pins
		{0, 0, 0, 0, false},
		{15, 0, 0, 0, false},
	}
	for _, tc := range tests {
		r := newSCU(map[uint32]uint32{0x90: tc.strap})
		err := (i2c.SCU{Base: scuBase, Registers: r}).EnablePins(tc.bus)
		if (err == nil) != tc.wantOK {
			t.Errorf("bus %d: err = %v, want ok=%v", tc.bus, err, tc.wantOK)
			continue
		}
		if err != nil {
			if !errors.Is(err, i2c.ErrConfig) {
				t.Errorf("bus %d: error %v does not wrap ErrConfig", tc.bus, err)
			}
			continue
		}
		if got := r.regs[scuBase+tc.reg]; got&tc.bits != tc.bits {
			t.Errorf("bus %d: register %#x = %#x, want bits %#x set", tc.bus, tc.reg, got, tc.bits)
		}
		if !r.locked {
			t.Errorf("bus %d: SCU left unlocked", tc.bus)
		}
	}
}
