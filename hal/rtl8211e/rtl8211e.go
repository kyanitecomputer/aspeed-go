// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package rtl8211e drives the Realtek RTL8211E(G) gigabit Ethernet PHY over
// Clause 22 MDIO: identification, reset, auto-negotiation and link status.
//
// It leaves the RGMII delays at the PHY's strap setting (the RXDLY and TXDLY
// pins, 2 ns each, datasheet 1.6 Table 13), which is what the vendor boot
// firmware of the boards using it relies on. The datasheet documents no
// register that reads the strap back, so the driver neither reads nor writes
// the delays.
package rtl8211e

import (
	"errors"
	"fmt"
	"time"
)

// PHYID is the value of the identifier registers (ID1<<16 | ID2) of an
// RTL8211E, with no revision bits to mask (Linux phy_id 0x001cc915, mask
// 0x001fffff).
const PHYID = 0x001cc915

// IEEE 802.3 Clause 22 registers and bits.
const (
	regBMCR   = 0x00
	regBMSR   = 0x01
	regID1    = 0x02
	regID2    = 0x03
	regANAR   = 0x04
	regANLPAR = 0x05
	regGBCR   = 0x09
	regGBSR   = 0x0a

	bmcrReset     = 1 << 15
	bmcrANEnable  = 1 << 12
	bmcrANRestart = 1 << 9

	bmsrLink   = 1 << 2
	bmsrANDone = 1 << 5

	anarSelector = 0x0001 // IEEE 802.3
	anar10Half   = 1 << 5
	anar10Full   = 1 << 6
	anar100Half  = 1 << 7
	anar100Full  = 1 << 8

	// GBCR holds our 1000BASE-T advertisement and GBSR the partner's, two
	// bits further up.
	gbcr1000Full = 1 << 9
	gbsr1000Full = 1 << 11

	// PHYSR is the RTL8211E's specific status register: speed [15:14],
	// duplex [13], speed and duplex resolved [11], link [10].
	regPHYSR       = 0x11
	physrSpeedMask = 3 << 14
	physrSpeed1000 = 2 << 14
	physrSpeed100  = 1 << 14
	physrFull      = 1 << 13
	physrResolved  = 1 << 11
	physrLink      = 1 << 10

	resetTimeout = 500 * time.Millisecond
	resetPoll    = 10 * time.Millisecond

	maxAddr = 31
)

// Errors returned by the driver.
var (
	ErrBadID   = errors.New("rtl8211e: unexpected phy id")
	ErrTimeout = errors.New("rtl8211e: reset timeout")
)

// MDIOBus is the Clause 22 access the driver needs.
type MDIOBus interface {
	Read(phyAddr, devAddr uint8, regAddr uint16) (uint16, error)
	Write(phyAddr, devAddr uint8, regAddr, value uint16) error
}

// Link is a negotiated link mode.
type Link struct {
	SpeedMbps  int
	FullDuplex bool
}

// Status is the PHY's view of the link.
type Status struct {
	// Up is set once the link is up and auto-negotiation has completed.
	Up   bool
	Link Link
	// BMSR and PHYSR are the raw registers, for diagnostics. A generic PHY
	// has no PHYSR.
	BMSR, PHYSR uint16
}

// Entry is one PHY found by [Scan].
type Entry struct {
	Addr uint8
	ID   uint32
}

// Device is an RTL8211E at one address on an MDIO bus.
type Device struct {
	MDIO MDIOBus
	Addr uint8
	// Generic says that it is another PHY, of which the driver then uses only
	// the registers that every gigabit PHY has.
	Generic bool
}

// Scan reads the identifier of every address and returns those that answer.
// An address with no PHY reads all ones; a bus stuck low reads all zeros, and
// both are skipped.
func Scan(bus MDIOBus) ([]Entry, error) {
	var found []Entry
	for addr := uint8(0); addr <= maxAddr; addr++ {
		d := Device{MDIO: bus, Addr: addr}
		id, err := d.ID()
		if err != nil {
			return found, fmt.Errorf("address %d: %w", addr, err)
		}
		if id != 0xffffffff && id != 0 {
			found = append(found, Entry{Addr: addr, ID: id})
		}
	}
	return found, nil
}

// Select picks the RTL8211E to drive from the result of [Scan]. The PHY
// answers at the address its PHYAD strap sets (1 to 7) and, as every PHY on a
// bus may, at the broadcast address 0 (RTL8211E datasheet 1.6, Table 13: "PHY
// address 0 is a broadcast from the MAC; each PHY device should respond").
// A scan therefore sees one device twice, and the strapped address is the
// one to use: address 0 would also answer for a second PHY on the bus, and a
// write to it reaches them all. Address 0 is only chosen when nothing else
// answers.
func Select(found []Entry) (Entry, bool) {
	var broadcast Entry
	var haveBroadcast bool
	for _, e := range found {
		switch {
		case e.ID != PHYID:
		case e.Addr != 0:
			return e, true
		default:
			broadcast, haveBroadcast = e, true
		}
	}
	return broadcast, haveBroadcast
}

// ID reads the PHY identifier.
func (d *Device) ID() (uint32, error) {
	id1, err := d.MDIO.Read(d.Addr, 0, regID1)
	if err != nil {
		return 0, err
	}
	id2, err := d.MDIO.Read(d.Addr, 0, regID2)
	if err != nil {
		return 0, err
	}
	return uint32(id1)<<16 | uint32(id2), nil
}

// Probe checks that an RTL8211E answers at the address.
func (d *Device) Probe() error {
	id, err := d.ID()
	if err != nil {
		return fmt.Errorf("read id: %w", err)
	}
	if id != PHYID {
		return fmt.Errorf("%w: %#08x at address %d", ErrBadID, id, d.Addr)
	}
	return nil
}

// Reset resets the PHY and waits for the reset bit to clear.
func (d *Device) Reset() error {
	if err := d.MDIO.Write(d.Addr, 0, regBMCR, bmcrReset); err != nil {
		return err
	}
	for waited := time.Duration(0); waited < resetTimeout; waited += resetPoll {
		time.Sleep(resetPoll)
		bmcr, err := d.MDIO.Read(d.Addr, 0, regBMCR)
		if err != nil {
			return err
		}
		if bmcr&bmcrReset == 0 {
			return nil
		}
	}
	return ErrTimeout
}

// StartAutoNegotiation advertises 10 and 100 Mbit/s in both duplex modes and
// 1000 Mbit/s full duplex, and restarts auto-negotiation. The MAC runs 1000
// Mbit/s in full duplex only (AST2500 datasheet 16.2).
func (d *Device) StartAutoNegotiation() error {
	anar := uint16(anarSelector | anar10Half | anar10Full | anar100Half | anar100Full)
	if err := d.MDIO.Write(d.Addr, 0, regANAR, anar); err != nil {
		return err
	}
	if err := d.MDIO.Write(d.Addr, 0, regGBCR, gbcr1000Full); err != nil {
		return err
	}
	return d.MDIO.Write(d.Addr, 0, regBMCR, bmcrANEnable|bmcrANRestart)
}

// Status reads the link state. BMSR's link bit latches low, so it is read
// twice to see the present state.
func (d *Device) Status() (Status, error) {
	var st Status
	if _, err := d.MDIO.Read(d.Addr, 0, regBMSR); err != nil {
		return st, err
	}
	bmsr, err := d.MDIO.Read(d.Addr, 0, regBMSR)
	if err != nil {
		return st, err
	}
	st.BMSR = bmsr
	if !d.Generic {
		if st.PHYSR, err = d.MDIO.Read(d.Addr, 0, regPHYSR); err != nil {
			return st, err
		}
	}
	if bmsr&bmsrLink == 0 || bmsr&bmsrANDone == 0 {
		return st, nil
	}
	if link, ok := linkFromPHYSR(st.PHYSR); ok {
		st.Up, st.Link = true, link
		return st, nil
	}
	link, err := d.resolve()
	if err != nil {
		return st, err
	}
	st.Up, st.Link = link.SpeedMbps != 0, link
	return st, nil
}

func (d *Device) resolve() (Link, error) {
	var regs [4]uint16
	for i, r := range []uint16{regANAR, regANLPAR, regGBCR, regGBSR} {
		v, err := d.MDIO.Read(d.Addr, 0, r)
		if err != nil {
			return Link{}, err
		}
		regs[i] = v
	}
	return linkFromAN(regs[0], regs[1], regs[2], regs[3]), nil
}

// linkFromPHYSR decodes the PHY-specific status; ok is false until the PHY
// has resolved speed and duplex.
func linkFromPHYSR(physr uint16) (Link, bool) {
	if physr&physrResolved == 0 || physr&physrLink == 0 {
		return Link{}, false
	}
	link := Link{FullDuplex: physr&physrFull != 0}
	switch physr & physrSpeedMask {
	case physrSpeed1000:
		link.SpeedMbps = 1000
	case physrSpeed100:
		link.SpeedMbps = 100
	default:
		link.SpeedMbps = 10
	}
	return link, true
}

// linkFromAN resolves the highest common mode of the advertisement and the
// partner's abilities (IEEE 802.3 Annex 28B.3). The zero Link means none.
func linkFromAN(anar, anlpar, gbcr, gbsr uint16) Link {
	if gbcr&gbcr1000Full != 0 && gbsr&gbsr1000Full != 0 {
		return Link{SpeedMbps: 1000, FullDuplex: true}
	}
	common := anar & anlpar
	switch {
	case common&anar100Full != 0:
		return Link{SpeedMbps: 100, FullDuplex: true}
	case common&anar100Half != 0:
		return Link{SpeedMbps: 100}
	case common&anar10Full != 0:
		return Link{SpeedMbps: 10, FullDuplex: true}
	case common&anar10Half != 0:
		return Link{SpeedMbps: 10}
	}
	return Link{}
}
