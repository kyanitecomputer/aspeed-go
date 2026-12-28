// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package ast2600net starts the Ethernet MACs of the AST2600. A loader sets up
// their clocks, delays and pins, which are up to the board.
package ast2600net

import (
	"errors"
	"fmt"
	"time"

	"src.kyanite.computer/aspeed-go/hal/scu"
)

// The SCU controls resets and clocks through pairs of registers: a one written
// to the first of a pair sets the bit, a one written to the second clears it.
const (
	offReset1     = 0x40
	offReset2     = 0x50
	offClockStop1 = 0x80
	offClockStop2 = 0x90
	offClear      = 0x04 // from the first to the second of a pair

	resetMDIO = 1 << 3 // in offReset2, all four controllers

	resetHold = 100 * time.Microsecond
	clockWait = 10 * time.Millisecond
)

// Errors returned by [EnableMAC].
var (
	ErrNoMAC = errors.New("ast2600net: no such MAC")
	ErrOff   = errors.New("ast2600net: the MAC stays off")
)

// control says where the reset and the clock gate of a MAC are.
type control struct {
	resetReg, reset uint32
	clockReg, clock uint32
}

// macs has MAC 1 first.
var macs = [...]control{
	{offReset1, 1 << 11, offClockStop1, 1 << 20},
	{offReset1, 1 << 12, offClockStop1, 1 << 21},
	{offReset2, 1 << 20, offClockStop2, 1 << 20},
	{offReset2, 1 << 21, offClockStop2, 1 << 21},
}

// EnableMAC takes MAC 1 to 4 out of reset with its clock running, and the MDIO
// controllers out of theirs. It sleeps between the steps, and lets others
// change the SCU meanwhile.
func EnableMAC(mac int) error { return enableMAC(scu.Unit{}, mac) }

func enableMAC(u scu.Unit, mac int) error {
	if mac < 1 || mac > len(macs) {
		return fmt.Errorf("%w: %d", ErrNoMAC, mac)
	}
	c := macs[mac-1]
	write := func(off, bits uint32) {
		u.Unlocked(func(w scu.Writer) { w.Write(off, bits) })
	}
	write(c.resetReg, c.reset)
	time.Sleep(resetHold)
	write(c.clockReg+offClear, c.clock)
	time.Sleep(clockWait)
	write(c.resetReg+offClear, c.reset)
	write(offReset2+offClear, resetMDIO)

	if rst, clk := u.Read(c.resetReg), u.Read(c.clockReg); rst&c.reset != 0 || clk&c.clock != 0 {
		return fmt.Errorf("%w: resets %#08x, stopped clocks %#08x", ErrOff, rst, clk)
	}
	return nil
}
