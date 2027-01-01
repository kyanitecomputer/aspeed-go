// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package uartroute

import (
	"errors"
	"testing"
)

type lpc struct {
	t      *testing.T
	hicra  uint32
	writes int
	dead   bool
}

func (l *lpc) Read(addr uint32) uint32 {
	if addr != 0x1e78909c {
		l.t.Errorf("read of %#x", addr)
	}
	return l.hicra
}

func (l *lpc) Write(addr, val uint32) {
	if addr != 0x1e78909c {
		l.t.Errorf("write to %#x", addr)
	}
	l.writes++
	if !l.dead {
		l.hicra = val
	}
}

func TestConnect(t *testing.T) {
	for _, tt := range []struct {
		name   string
		before uint32
		in     Input
		want   uint32
		writes int
	}{
		{"from reset", 0, Pins, 0x08000000, 1},
		{"type", 0x08000000, BMC, 0x08060000, 1},
		{"give back", 0x08060000, Pins, 0x08000000, 1},
		{"nothing to do", 0x08060000, BMC, 0x08060000, 0},
		{"other routes stay", 0xf1ffffff, BMC, 0xf9feffff, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := &lpc{t: t, hicra: tt.before}
			if err := (Router{Registers: l}).Connect(tt.in); err != nil {
				t.Fatal(err)
			}
			if l.hicra != tt.want || l.writes != tt.writes {
				t.Errorf("HICRA=%#08x after %d writes, want %#08x after %d", l.hicra, l.writes, tt.want, tt.writes)
			}
		})
	}
}

func TestIgnored(t *testing.T) {
	if err := (Router{Registers: &lpc{t: t, dead: true}}).Connect(Pins); !errors.Is(err, ErrIgnored) {
		t.Errorf("Connect = %v", err)
	}
}
