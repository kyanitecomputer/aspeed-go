// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package rtl8211e

import (
	"errors"
	"slices"
	"testing"
	"testing/synctest"
)

// fakeBus is a set of PHYs, each a register file, that answers all ones at an
// empty address like a floating MDIO line.
type fakeBus struct {
	phys     map[uint8]map[uint16]uint16
	reads    map[uint8][]uint16
	failRead bool
	// onWrite lets a test model side effects such as the reset bit clearing.
	onWrite func(phy uint8, reg, value uint16)
}

func newFakeBus() *fakeBus {
	return &fakeBus{phys: map[uint8]map[uint16]uint16{}, reads: map[uint8][]uint16{}}
}

func (b *fakeBus) add(addr uint8, regs map[uint16]uint16) { b.phys[addr] = regs }

func (b *fakeBus) Read(phyAddr, devAddr uint8, regAddr uint16) (uint16, error) {
	if b.failRead {
		return 0, errors.New("bus error")
	}
	b.reads[phyAddr] = append(b.reads[phyAddr], regAddr)
	regs, ok := b.phys[phyAddr]
	if !ok {
		return 0xffff, nil
	}
	return regs[regAddr], nil
}

func (b *fakeBus) Write(phyAddr, devAddr uint8, regAddr, value uint16) error {
	if regs, ok := b.phys[phyAddr]; ok {
		regs[regAddr] = value
	}
	if b.onWrite != nil {
		b.onWrite(phyAddr, regAddr, value)
	}
	return nil
}

func rtl(regs map[uint16]uint16) map[uint16]uint16 {
	regs[regID1] = PHYID >> 16
	regs[regID2] = PHYID & 0xffff
	return regs
}

func TestScan(t *testing.T) {
	tests := []struct {
		name string
		bus  func() *fakeBus
		want []Entry
	}{
		{"empty bus", newFakeBus, nil},
		{"one phy at 0", func() *fakeBus {
			b := newFakeBus()
			b.add(0, rtl(map[uint16]uint16{}))
			return b
		}, []Entry{{0, PHYID}}},
		{"two phys", func() *fakeBus {
			b := newFakeBus()
			b.add(1, rtl(map[uint16]uint16{}))
			b.add(31, map[uint16]uint16{regID1: 0x0022, regID2: 0x1622})
			return b
		}, []Entry{{1, PHYID}, {31, 0x00221622}}},
		{"stuck low is not a phy", func() *fakeBus {
			b := newFakeBus()
			b.add(5, map[uint16]uint16{})
			return b
		}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := Scan(tt.bus())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("Scan = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestScanBusError(t *testing.T) {
	b := newFakeBus()
	b.failRead = true
	if _, err := Scan(b); err == nil {
		t.Fatal("Scan on a failing bus returned no error")
	}
}

func TestProbe(t *testing.T) {
	tests := []struct {
		name    string
		regs    map[uint16]uint16
		wantErr error
	}{
		{"rtl8211e", rtl(map[uint16]uint16{}), nil},
		{"rtl8211f", map[uint16]uint16{regID1: 0x001c, regID2: 0xc916}, ErrBadID},
		{"no phy", nil, ErrBadID},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newFakeBus()
			if tt.regs != nil {
				b.add(3, tt.regs)
			}
			d := Device{MDIO: b, Addr: 3}
			if err := d.Probe(); !errors.Is(err, tt.wantErr) {
				t.Fatalf("Probe = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestReset(t *testing.T) {
	tests := []struct {
		name      string
		clearsAt  int // reads of BMCR before the reset bit clears; 0 never
		wantError error
	}{
		{"clears at once", 1, nil},
		{"clears after a while", 5, nil},
		{"never clears", 0, ErrTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newFakeBus()
				regs := rtl(map[uint16]uint16{})
				b.add(0, regs)
				d := Device{MDIO: b}
				bmcrReads := 0
				b.onWrite = func(_ uint8, reg, value uint16) {
					if reg == regBMCR && value&bmcrReset != 0 {
						regs[regBMCR] = bmcrReset
					}
				}
				wrapped := &countingBus{fakeBus: b, onBMCR: func() {
					bmcrReads++
					if tt.clearsAt != 0 && bmcrReads >= tt.clearsAt {
						regs[regBMCR] = 0
					}
				}}
				d.MDIO = wrapped
				if err := d.Reset(); !errors.Is(err, tt.wantError) {
					t.Fatalf("Reset = %v, want %v", err, tt.wantError)
				}
			})
		})
	}
}

// countingBus runs a hook after each read of BMCR.
type countingBus struct {
	*fakeBus
	onBMCR func()
}

func (c *countingBus) Read(phyAddr, devAddr uint8, regAddr uint16) (uint16, error) {
	v, err := c.fakeBus.Read(phyAddr, devAddr, regAddr)
	if regAddr == regBMCR {
		c.onBMCR()
	}
	return v, err
}

func TestStartAutoNegotiation(t *testing.T) {
	b := newFakeBus()
	regs := rtl(map[uint16]uint16{})
	b.add(0, regs)
	d := Device{MDIO: b}
	if err := d.StartAutoNegotiation(); err != nil {
		t.Fatal(err)
	}
	if got := regs[regANAR]; got != 0x01e1 {
		t.Errorf("ANAR = %#04x, want 0x01e1 (10/100 half and full)", got)
	}
	if got := regs[regGBCR]; got != gbcr1000Full {
		t.Errorf("GBCR = %#04x, want 1000 full only", got)
	}
	if got := regs[regBMCR]; got != bmcrANEnable|bmcrANRestart {
		t.Errorf("BMCR = %#04x, want AN enable and restart", got)
	}
}

func TestStatus(t *testing.T) {
	tests := []struct {
		name string
		regs map[uint16]uint16
		want Status
	}{
		{
			name: "link down",
			regs: rtl(map[uint16]uint16{regBMSR: 0}),
			want: Status{},
		},
		{
			name: "link up but negotiation running",
			regs: rtl(map[uint16]uint16{regBMSR: bmsrLink}),
			want: Status{BMSR: bmsrLink},
		},
		{
			name: "gigabit from PHYSR",
			regs: rtl(map[uint16]uint16{
				regBMSR:  bmsrLink | bmsrANDone,
				regPHYSR: physrSpeed1000 | physrFull | physrResolved | physrLink,
			}),
			want: Status{
				Up: true, Link: Link{1000, true},
				BMSR: bmsrLink | bmsrANDone, PHYSR: physrSpeed1000 | physrFull | physrResolved | physrLink,
			},
		},
		{
			name: "100 half from PHYSR",
			regs: rtl(map[uint16]uint16{
				regBMSR:  bmsrLink | bmsrANDone,
				regPHYSR: physrSpeed100 | physrResolved | physrLink,
			}),
			want: Status{
				Up: true, Link: Link{100, false},
				BMSR: bmsrLink | bmsrANDone, PHYSR: physrSpeed100 | physrResolved | physrLink,
			},
		},
		{
			name: "PHYSR unresolved falls back to the AN registers",
			regs: rtl(map[uint16]uint16{
				regBMSR: bmsrLink | bmsrANDone, regPHYSR: physrLink,
				regANAR: anarSelector | anar10Full | anar100Full, regANLPAR: anar10Full | anar100Full,
			}),
			want: Status{Up: true, Link: Link{100, true}, BMSR: bmsrLink | bmsrANDone, PHYSR: physrLink},
		},
		{
			name: "no common mode is not a link",
			regs: rtl(map[uint16]uint16{
				regBMSR: bmsrLink | bmsrANDone, regANAR: anar100Full, regANLPAR: anar10Half,
			}),
			want: Status{BMSR: bmsrLink | bmsrANDone},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := newFakeBus()
			b.add(0, tt.regs)
			d := Device{MDIO: b}
			got, err := d.Status()
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("Status = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestStatusOfAnotherPHY(t *testing.T) {
	b := newFakeBus()
	b.add(0, map[uint16]uint16{
		regBMSR: bmsrLink | bmsrANDone, regPHYSR: physrResolved | physrLink,
		regGBCR: gbcr1000Full, regGBSR: gbsr1000Full,
	})
	got, err := (&Device{MDIO: b, Generic: true}).Status()
	want := Status{Up: true, Link: Link{1000, true}, BMSR: bmsrLink | bmsrANDone}
	if err != nil || got != want {
		t.Fatalf("Status = %+v, %v, want %+v", got, err, want)
	}
}

func TestStatusReadsBMSRTwice(t *testing.T) {
	b := newFakeBus()
	b.add(0, rtl(map[uint16]uint16{}))
	d := Device{MDIO: b}
	if _, err := d.Status(); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, r := range b.reads[0] {
		if r == regBMSR {
			n++
		}
	}
	if n != 2 {
		t.Fatalf("BMSR read %d times, want 2 to clear the latched link-down", n)
	}
}

func TestLinkFromAN(t *testing.T) {
	tests := []struct {
		name               string
		anar, anlpar, gbcr uint16
		gbsr               uint16
		want               Link
	}{
		{"gigabit", 0, 0, gbcr1000Full, gbsr1000Full, Link{1000, true}},
		{"gigabit not advertised by us", anar100Full, anar100Full, 0, gbsr1000Full, Link{100, true}},
		{"gigabit not offered by partner", anar100Full, anar100Full, gbcr1000Full, 0, Link{100, true}},
		{"100 half", anar100Half | anar10Full, anar100Half | anar10Full, 0, 0, Link{100, false}},
		{"10 full beats 10 half", anar10Half | anar10Full, anar10Half | anar10Full, 0, 0, Link{10, true}},
		{"10 half", anar10Half, anar10Half | anar100Full, 0, 0, Link{10, false}},
		{"nothing in common", anar100Full, anar10Full, 0, 0, Link{}},
		{"partner without negotiation", anar100Full, 0, 0, 0, Link{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := linkFromAN(tt.anar, tt.anlpar, tt.gbcr, tt.gbsr); got != tt.want {
				t.Fatalf("linkFromAN = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestLinkFromPHYSR(t *testing.T) {
	tests := []struct {
		name   string
		physr  uint16
		want   Link
		wantOK bool
	}{
		{"10 half", physrResolved | physrLink, Link{10, false}, true},
		{"10 full", physrResolved | physrLink | physrFull, Link{10, true}, true},
		{"100 full", physrSpeed100 | physrFull | physrResolved | physrLink, Link{100, true}, true},
		{"1000 full", physrSpeed1000 | physrFull | physrResolved | physrLink, Link{1000, true}, true},
		{"not resolved", physrSpeed1000 | physrLink, Link{}, false},
		{"no link", physrSpeed1000 | physrResolved, Link{}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := linkFromPHYSR(tt.physr)
			if got != tt.want || ok != tt.wantOK {
				t.Fatalf("linkFromPHYSR = %+v, %v; want %+v, %v", got, ok, tt.want, tt.wantOK)
			}
		})
	}
}

func TestSelect(t *testing.T) {
	other := uint32(0x00221622)
	tests := []struct {
		name  string
		found []Entry
		want  Entry
		ok    bool
	}{
		{"nothing", nil, Entry{}, false},
		{"only the broadcast address", []Entry{{0, PHYID}}, Entry{0, PHYID}, true},
		{"strapped address", []Entry{{3, PHYID}}, Entry{3, PHYID}, true},
		{"strapped address and its broadcast alias", []Entry{{0, PHYID}, {3, PHYID}}, Entry{3, PHYID}, true},
		{"lowest strapped address of several", []Entry{{0, PHYID}, {5, PHYID}, {7, PHYID}}, Entry{5, PHYID}, true},
		{"other PHYs are not ours", []Entry{{1, other}, {2, other}}, Entry{}, false},
		{"alias of ours next to another PHY", []Entry{{0, PHYID}, {1, other}}, Entry{0, PHYID}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := Select(tt.found)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("Select = %+v, %v; want %+v, %v", got, ok, tt.want, tt.ok)
			}
		})
	}
}
