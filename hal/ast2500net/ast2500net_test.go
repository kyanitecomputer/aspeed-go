// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package ast2500net

import (
	"errors"
	"slices"
	"testing"

	"src.kyanite.computer/aspeed-go/hal/scu"
)

// fstartSCU48 is what fstart programs for the MJ11: TX delay 8 and RX delay 2
// for both MACs, the RGMII 125 MHz clock from the internal PLL (bit 31).
const fstartSCU48 = 1<<31 | 2<<18 | 8<<6 | 2<<12 | 8<<0

func TestUnpack(t *testing.T) {
	tests := []struct {
		name string
		scu  uint32
		mac  int
		want Delay
		err  error
	}{
		{"MAC1 of fstart", fstartSCU48, 1, Delay{TX: 8, RX: 2}, nil},
		{"MAC2 of fstart", fstartSCU48, 2, Delay{TX: 8, RX: 2}, nil},
		{"MAC2 fields are separate from MAC1's", 0x3f<<6 | 0x15<<18, 2, Delay{TX: 0x3f, RX: 0x15}, nil},
		{"MAC1 sees none of MAC2's", 0x3f<<6 | 0x15<<18, 1, Delay{}, nil},
		{"inverted clock bit", 1<<5 | 1<<11 | 1<<17 | 1<<23, 2, Delay{TX: 0x20, RX: 0x20}, nil},
		{"MAC3", 0, 3, Delay{}, ErrBadMAC},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Unpack(tt.scu, tt.mac)
			if !errors.Is(err, tt.err) || got != tt.want {
				t.Fatalf("Unpack = %+v, %v; want %+v, %v", got, err, tt.want, tt.err)
			}
		})
	}
}

func TestPack(t *testing.T) {
	tests := []struct {
		name string
		scu  uint32
		mac  int
		d    Delay
		want uint32
		err  error
	}{
		{"same values", fstartSCU48, 2, Delay{TX: 8, RX: 2}, fstartSCU48, nil},
		{"RX of MAC2 only", fstartSCU48, 2, Delay{TX: 8, RX: 0x1f}, fstartSCU48&^(0x3f<<18) | 0x1f<<18, nil},
		{"TX of MAC1 keeps MAC2 and bit 31", fstartSCU48, 1, Delay{TX: 0x30, RX: 2}, fstartSCU48&^0x3f | 0x30, nil},
		{"clears old bits", 0xffffffff, 2, Delay{}, 0xffffffff &^ (0x3f<<6 | 0x3f<<18), nil},
		{"too wide", 0, 2, Delay{TX: 64}, 0, ErrBadDelay},
		{"MAC0", 0, 0, Delay{}, 0, ErrBadMAC},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Pack(tt.scu, tt.mac, tt.d)
			if !errors.Is(err, tt.err) || got != tt.want {
				t.Fatalf("Pack = %#x, %v; want %#x, %v", got, err, tt.want, tt.err)
			}
		})
	}
}

func TestPackUnpackRoundTrip(t *testing.T) {
	for mac := 1; mac <= 2; mac++ {
		for tx := uint8(0); tx <= MaxDelay; tx += 7 {
			for rx := uint8(0); rx <= MaxDelay; rx += 5 {
				v, err := Pack(fstartSCU48, mac, Delay{tx, rx})
				if err != nil {
					t.Fatal(err)
				}
				if got, _ := Unpack(v, mac); got != (Delay{tx, rx}) {
					t.Fatalf("MAC%d: packed %d/%d, read back %+v", mac, tx, rx, got)
				}
			}
		}
	}
}

type fakeSCU struct {
	regs   map[uint32]uint32
	writes [][2]uint32
}

func (f *fakeSCU) Read(addr uint32) uint32 { return f.regs[addr-SCUBase] }

func (f *fakeSCU) Write(addr, val uint32) {
	f.writes = append(f.writes, [2]uint32{addr - SCUBase, val})
	f.regs[addr-SCUBase] = val
}

// TestSetDelaysOrder checks that the delay only changes while the MAC is in
// reset, and that a MAC another driver holds in reset stays there.
func TestSetDelaysOrder(t *testing.T) {
	f := &fakeSCU{regs: map[uint32]uint32{0x04: 1 << 11, 0x48: fstartSCU48}}
	if err := setDelays(scu.Unit{Registers: f}, 2, Delay{TX: 8, RX: 3}); err != nil {
		t.Fatal(err)
	}
	want := [][2]uint32{
		{0x00, 0x1688a8a8},
		{0x04, 1<<11 | 1<<12},
		{0x48, fstartSCU48&^(0x3f<<18) | 3<<18},
		{0x04, 1 << 11},
		{0x00, 1},
	}
	if !slices.Equal(f.writes, want) {
		t.Errorf("writes %x, want %x", f.writes, want)
	}
	f.writes = nil
	if err := setDelays(scu.Unit{Registers: f}, 3, Delay{}); !errors.Is(err, ErrBadMAC) || len(f.writes) != 0 {
		t.Errorf("MAC3: err = %v, writes %x", err, f.writes)
	}
}
