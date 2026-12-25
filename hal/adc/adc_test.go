// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package adc_test

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"src.kyanite.computer/aspeed-go/hal/adc"
	"src.kyanite.computer/aspeed-go/hal/scu"
)

type write struct{ addr, val uint32 }

// fake is the SCU and an engine that takes its time to start and to calibrate,
// and that reads offset steps too low.
type fake struct {
	regs       map[uint32]uint32
	inputs     [adc.NumChannels]int
	offset     int
	busy       time.Time
	neverReady bool
	neverDone  bool
	writes     []write
}

func newFake() *fake {
	return &fake{regs: map[uint32]uint32{
		0x1e6e2004: 0xf7cfe6d8, // as cairn finds it
		0x1e6e2024: 0x93000400, // H-PLL 792 MHz
		0x1e6e2008: 7 << 23,    // PCLK 24.75 MHz
	}}
}

func (f *fake) Read(addr uint32) uint32 {
	ctrl := f.regs[0x1e6e9000]
	switch {
	case addr == 0x1e6e9000 && !time.Now().Before(f.busy):
		if !f.neverReady && ctrl&1 != 0 {
			ctrl |= 1 << 8
		}
		if !f.neverDone {
			ctrl &^= 1 << 5
		}
		return ctrl
	case addr == 0x1e6e90c4:
		return uint32(0x200-f.offset) << 16
	case addr >= 0x1e6e9010 && addr < 0x1e6e9030:
		n := int(addr-0x1e6e9010) / 2
		return f.sample(n) | f.sample(n+1)<<16
	}
	return f.regs[addr]
}

func (f *fake) sample(n int) uint32 {
	if f.regs[0x1e6e9000]>>(16+n)&1 == 0 {
		return 0
	}
	return uint32(max(f.inputs[n]-f.offset, 0))
}

func (f *fake) Write(addr, val uint32) {
	f.writes = append(f.writes, write{addr, val})
	f.regs[addr] = val
	if addr == 0x1e6e9000 {
		f.busy = time.Now().Add(5 * time.Millisecond)
	}
}

func (f *fake) config(channels uint16) adc.Config {
	cfg := adc.DefaultConfig()
	cfg.Channels, cfg.Registers, cfg.SCU = channels, f, scu.Unit{Registers: f}
	return cfg
}

func TestStartOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newFake()
		if _, err := adc.New(f.config(0xf0d7)); err != nil {
			t.Fatal(err)
		}
		want := []write{
			{0x1e6e2000, 0x1688a8a8}, {0x1e6e2004, 0xf74fe6d8}, {0x1e6e2000, 1},
			{0x1e6e9004, 0}, {0x1e6e900c, 0xf},
			{0x1e6e9000, 0x0f}, {0x1e6e9000, 0x2f}, {0x1e6e9000, 0xf0d7000f},
		}
		if !slices.Equal(f.writes, want) {
			t.Errorf("writes %x, want %x", f.writes, want)
		}
	})
}

func TestRead(t *testing.T) {
	for _, offset := range []int{0, 7, -7} {
		synctest.Test(t, func(t *testing.T) {
			f := newFake()
			f.offset = offset
			f.inputs = [adc.NumChannels]int{0: 755, 1: 779, 14: 1000, 15: 800}
			e, err := adc.New(f.config(1<<0 | 1<<1 | 1<<14 | 1<<15))
			if err != nil {
				t.Fatal(err)
			}
			if e.Offset() != offset {
				t.Errorf("Offset = %d, want %d", e.Offset(), offset)
			}
			for _, n := range []int{0, 1, 14, 15} {
				ch, err := e.Channel(n)
				if err != nil {
					t.Fatal(err)
				}
				if s, err := ch.Read(); err != nil || int(s.Value) != f.inputs[n] || s.Bits != 10 {
					t.Errorf("channel %d = %+v, %v, want %d", n, s, err, f.inputs[n])
				}
			}
		})
	}
}

func TestReadStaysInRange(t *testing.T) {
	for _, tt := range []struct{ offset, input, want int }{{-9, -9, 0}, {9, 1030, 1023}} {
		synctest.Test(t, func(t *testing.T) {
			f := newFake()
			f.offset, f.inputs[0] = tt.offset, tt.input
			e, err := adc.New(f.config(1))
			if err != nil {
				t.Fatal(err)
			}
			ch, _ := e.Channel(0)
			if s, _ := ch.Read(); int(s.Value) != tt.want {
				t.Errorf("input %d with offset %d = %d, want %d", tt.input, tt.offset, s.Value, tt.want)
			}
		})
	}
}

func TestImplausibleCalibration(t *testing.T) {
	for _, tt := range []struct {
		offset int
		ok     bool
	}{{32, true}, {-32, true}, {33, false}, {-33, false}, {0x200, false}} {
		synctest.Test(t, func(t *testing.T) {
			f := newFake()
			f.offset = tt.offset
			_, err := adc.New(f.config(1))
			if (err == nil) != tt.ok || err != nil && !errors.Is(err, adc.ErrCalibration) {
				t.Errorf("offset %d: %v, want ok = %v", tt.offset, err, tt.ok)
			}
		})
	}
}

func TestErrors(t *testing.T) {
	tests := []struct {
		name string
		set  func(*fake, *adc.Config)
		want error
	}{
		{"no channels", func(_ *fake, c *adc.Config) { c.Channels = 0 }, adc.ErrConfig},
		{"clock too fast", func(_ *fake, c *adc.Config) { c.ClockHz = 6000001 }, adc.ErrConfig},
		{"clock too slow", func(_ *fake, c *adc.Config) { c.ClockHz = 1000 }, adc.ErrConfig},
		{"never ready", func(f *fake, _ *adc.Config) { f.neverReady = true }, adc.ErrTimeout},
		{"never calibrated", func(f *fake, _ *adc.Config) { f.neverDone = true }, adc.ErrTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := newFake()
				cfg := f.config(1)
				tt.set(f, &cfg)
				if _, err := adc.New(cfg); !errors.Is(err, tt.want) {
					t.Errorf("New = %v, want %v", err, tt.want)
				}
			})
		})
	}
}

func TestChannel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, err := adc.New(newFake().config(1 << 3))
		if err != nil {
			t.Fatal(err)
		}
		for n := -1; n <= adc.NumChannels; n++ {
			if _, err := e.Channel(n); (err == nil) != (n == 3) || err != nil && !errors.Is(err, adc.ErrChannel) {
				t.Errorf("Channel(%d): %v", n, err)
			}
		}
	})
}
