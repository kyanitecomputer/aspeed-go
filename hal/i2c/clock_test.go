// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package i2c

import (
	"errors"
	"testing"
)

func TestBusBase(t *testing.T) {
	const global = 0x1e78a000
	tests := []struct {
		bus  int
		want uint32
	}{
		{1, 0x1e78a040},
		{2, 0x1e78a080},
		{7, 0x1e78a1c0},
		{8, 0x1e78a300},
		{9, 0x1e78a340},
		{14, 0x1e78a480},
	}
	for _, tc := range tests {
		got, err := BusBase(global, tc.bus)
		if err != nil || got != tc.want {
			t.Errorf("BusBase(bus %d) = %#x, %v; want %#x", tc.bus, got, err, tc.want)
		}
	}
	for _, bus := range []int{-1, 0, 15, 100} {
		if _, err := BusBase(global, bus); !errors.Is(err, ErrConfig) {
			t.Errorf("BusBase(bus %d) error = %v, want ErrConfig", bus, err)
		}
	}
}

func TestBusBasesDoNotOverlap(t *testing.T) {
	seen := map[uint32]int{}
	for bus := 1; bus <= NumBuses; bus++ {
		b, err := BusBase(0, bus)
		if err != nil {
			t.Fatal(err)
		}
		if prev, dup := seen[b]; dup {
			t.Fatalf("buses %d and %d share base %#x", prev, bus, b)
		}
		seen[b] = bus
		if b < 0x40 || b >= 0x4c0 || (b >= 0x200 && b < 0x300) {
			t.Errorf("bus %d base %#x is outside the device register blocks", bus, b)
		}
	}
}

func TestTiming(t *testing.T) {
	tests := []struct {
		name            string
		apb, bus        uint32
		base, high, low uint32
		atLeast         uint32
	}{
		{"49.5 MHz 100 kHz", 49500000, 100000, 4, 15, 16, 99000},
		{"24.75 MHz 100 kHz", 24750000, 100000, 3, 15, 16, 99000},
		{"49.5 MHz 400 kHz", 49500000, 400000, 2, 15, 16, 390000},
		{"24 MHz 100 kHz", 24000000, 100000, 3, 15, 15, 100000},
		{"fastest allowed base", 24000000, 3000000, 2, 1, 1, 3000000},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tim, err := timing(tc.apb, tc.bus)
			if err != nil {
				t.Fatal(err)
			}
			base := tim & timingBaseMask
			high, low := tim>>timingHighPos&0xf+1, tim>>timingLowPos&0xf+1
			if base != tc.base || high != tc.high || low != tc.low {
				t.Errorf("base %d, high %d, low %d cycles; want %d, %d, %d", base, high, low, tc.base, tc.high, tc.low)
			}
			if hz := actualFrequency(tc.apb, tim); hz > tc.bus || hz < tc.atLeast {
				t.Errorf("SCL %d Hz, want %d..%d Hz", hz, tc.atLeast, tc.bus)
			}
			if tim&^(0xf<<timingHighPos|0xf<<timingLowPos|timingBaseMask) != 0 {
				t.Errorf("timing %#x sets bits outside the clock fields", tim)
			}
		})
	}
}

func TestTimingNeverExceedsRequest(t *testing.T) {
	for apb := uint32(10000000); apb <= 60000000; apb += 1234567 {
		for _, bus := range []uint32{10000, 50000, 100000, 400000} {
			tim, err := timing(apb, bus)
			if err != nil {
				continue
			}
			if hz := actualFrequency(apb, tim); hz > bus || hz < bus*8/10 {
				t.Errorf("apb %d bus %d: SCL %d Hz", apb, bus, hz)
			}
		}
	}
}
