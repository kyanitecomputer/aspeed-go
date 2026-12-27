// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package an8801r

import (
	"errors"
	"testing"
	"time"
)

// fakeBus has the registers of a PHY. Its link bit latches low: the first read
// after latched is set shows the link down.
type fakeBus struct {
	regs    map[uint16]uint16
	latched bool
	err     error
	once    bool // err comes once
}

func (b *fakeBus) Read(_, _ uint8, reg uint16) (uint16, error) {
	v := b.regs[reg]
	if reg == regBMSR && b.latched {
		b.latched = false
		v &^= bmsrLink
	}
	err := b.err
	if b.once {
		b.err = nil
	}
	return v, err
}

func (b *fakeBus) Write(_, _ uint8, reg, val uint16) error {
	b.regs[reg] = val
	return b.err
}

func TestStatus(t *testing.T) {
	const up = bmsrLink | bmsrANDone
	errBus := errors.New("bus")
	for _, tt := range []struct {
		name string
		bus  fakeBus
		want Link
		up   bool
		err  error
	}{
		{name: "no cable", bus: fakeBus{regs: map[uint16]uint16{}}},
		{name: "negotiating", bus: fakeBus{regs: map[uint16]uint16{regBMSR: bmsrLink}}},
		{
			name: "gigabit",
			bus:  fakeBus{regs: map[uint16]uint16{regBMSR: up, regGBCR: gbcr1000Full, regGBSR: gbsr1000Full}},
			want: Link{SpeedMbps: 1000, FullDuplex: true}, up: true,
		},
		{
			name: "up again after a loss",
			bus:  fakeBus{latched: true, regs: map[uint16]uint16{regBMSR: up, regANAR: anar100Full, regANLPAR: anar100Full | anar10Full}},
			want: Link{SpeedMbps: 100, FullDuplex: true}, up: true,
		},
		{name: "nothing in common", bus: fakeBus{regs: map[uint16]uint16{regBMSR: up}}, err: ErrNoLink},
		{name: "bus error", bus: fakeBus{err: errBus}, err: errBus},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := Device{MDIO: &tt.bus}
			got, isUp, err := d.Status()
			if got != tt.want || isUp != tt.up || !errors.Is(err, tt.err) {
				t.Errorf("Status = %+v, %v, %v, want %+v, %v, %v", got, isUp, err, tt.want, tt.up, tt.err)
			}
		})
	}
}

func TestWaitLinkSurvivesTheFirstRead(t *testing.T) {
	d := Device{MDIO: &fakeBus{
		err: errors.New("bus"), once: true,
		regs: map[uint16]uint16{regBMSR: bmsrLink | bmsrANDone, regGBCR: gbcr1000Full, regGBSR: gbsr1000Full},
	}}
	if l, err := d.WaitLink(time.Minute); err != nil || l.SpeedMbps != 1000 {
		t.Errorf("WaitLink = %+v, %v", l, err)
	}
}
