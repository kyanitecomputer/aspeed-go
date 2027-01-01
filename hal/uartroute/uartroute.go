// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package uartroute connects UART4 of the AST2500 to the first serial port of the
// host, which the host sees as COM1 and the SoC calls UART1.
//
// Left alone, UART1 goes to its pins in both directions. What the host sends
// can go to UART4 as well, without a difference for the pins. What the host
// receives comes from one side only: the pins, or UART4.
//
// The routes survive a watchdog reset of the SoC. A program that took the input
// therefore has to give it back at every start.
package uartroute

import (
	"errors"
	"fmt"

	"src.kyanite.computer/aspeed-go/reg"
)

// AST2500LPCBase is the base address of the LPC controller.
const AST2500LPCBase uint32 = 0x1e789000

// HICRA, the routes between the UARTs and the pins (AST2500 datasheet v1.8, "LPC
// Controller").
const (
	hicra = 0x9c

	toUART4Mask = 7 << 25
	toUART4Host = 4 << 25 // UART4 receives what UART1 sends
	toUART1Mask = 7 << 16
	toUART1Pins = 0 << 16
	toUART1BMC  = 6 << 16 // UART1 receives what UART4 sends
)

// ErrIgnored reports an LPC controller that did not take a change.
var ErrIgnored = errors.New("uartroute: the LPC controller ignored the change")

// Input is where the host receives from.
type Input uint8

const (
	// Pins are those of UART1, such as the header for COM1 on a board.
	Pins Input = iota
	// BMC is UART4. What arrives at the pins is lost meanwhile.
	BMC
)

// Router sets the routes. The zero value is the one of the AST2500. There must
// be only one, as the other UARTs have their routes in the same register.
type Router struct {
	// Base is the base address of the LPC controller, [AST2500LPCBase] when
	// zero.
	Base uint32
	// Registers overrides register access, for tests and models.
	Registers reg.Registers
}

// Connect makes UART4 receive what the host sends, and sets where the host
// receives from. Routes of other UARTs stay.
func (r Router) Connect(in Input) error {
	regs := r.Registers
	if regs == nil {
		regs = reg.Memory{}
	}
	addr := r.Base + hicra
	if r.Base == 0 {
		addr = AST2500LPCBase + hicra
	}
	want := uint32(toUART4Host | toUART1Pins)
	if in == BMC {
		want = toUART4Host | toUART1BMC
	}
	old := regs.Read(addr)
	if old&(toUART4Mask|toUART1Mask) == want {
		return nil
	}
	regs.Write(addr, old&^(toUART4Mask|toUART1Mask)|want)
	if got := regs.Read(addr); got&(toUART4Mask|toUART1Mask) != want {
		return fmt.Errorf("%w: HICRA=%#08x", ErrIgnored, got)
	}
	return nil
}
