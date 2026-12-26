// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package hostbridge closes the ways from outside into the registers and the
// memory of the AST2500 that need no firmware on it (CVE-2019-6260).
//
// After power-on all of them are open but the one through X-DMA. Whoever
// controls the host, or has the serial console, is then the owner of the BMC.
// The registers used here keep their values over a watchdog reset of the SoC
// or the ARM. SRST#, which power-on asserts, and a full-chip watchdog reset
// open the bridges again.
//
// Hardware strap bits 13:12 = 2 enable one more, from the SPI slave pins to
// the AHB. The straps belong to the board, so it is left alone.
package hostbridge

import (
	"errors"
	"fmt"
	"strings"

	"src.kyanite.computer/aspeed-go/hal/scu"
	"src.kyanite.computer/aspeed-go/reg"
)

// AST2500LPCBase is the base address of the LPC controller.
const AST2500LPCBase uint32 = 0x1e789000

// Registers (AST2500 datasheet v1.8, "System Control Unit" and "LPC
// Controller").
const (
	scuMisc = 0x2c  // SCU2C miscellaneous control
	scuPCIe = 0x180 // SCU180 PCI Express configuration

	lpcHICR5 = 0x080
	lpcHICRB = 0x100

	hicrbNoILPC2AHB = 1 << 6 // Super I/O logical device D
	hicr5L2A        = 1 << 8 // LPC memory cycles to the AHB
	hicr5FWH        = 1 << 10

	miscNoLPCToSPI = 1 << 0
	miscNoUART     = 1 << 10
	// miscNoP2AWrites masks writes to the flash, the registers, the LPC
	// space and the DRAM, bits 22 to 25.
	miscNoP2AWrites = 0xf << 22

	pcieVGAMMIO = 1 << 1
	pcieVGADMA  = 1 << 6
	pcieBMCMMIO = 1 << 9
	pcieBMCDMA  = 1 << 14

	resetXDMA = 1 << 25
)

// maxPasses is how often Close goes over the registers. A host that keeps
// writing can open one bridge again through another that is not closed yet, and
// has to win that race in every pass to stay in. A pass takes microseconds.
const maxPasses = 100

// ErrOpen reports registers that do not have a bridge closed.
var ErrOpen = errors.New("hostbridge: a bridge is open")

// Config says where the registers are.
type Config struct {
	// SCU is the system control unit.
	SCU scu.Unit
	// LPCBase is the base address of the LPC controller, [AST2500LPCBase]
	// when zero.
	LPCBase uint32
	// Registers overrides access to the LPC controller, for tests and models.
	Registers reg.Registers
}

// DefaultConfig returns the configuration for the AST2500.
func DefaultConfig() Config { return Config{LPCBase: AST2500LPCBase} }

// Normalize fills defaults.
func (c *Config) Normalize() {
	if c.LPCBase == 0 {
		c.LPCBase = AST2500LPCBase
	}
	if c.Registers == nil {
		c.Registers = reg.Memory{}
	}
}

// setting is the bits that a register needs for its bridges to be closed.
type setting struct {
	name       string
	lpc        bool
	off        uint32
	clear, set uint32
}

// settings are in the order they are written. iLPC2AHB comes first, since a
// host with it could undo all others.
var settings = []setting{
	{name: "HICRB", lpc: true, off: lpcHICRB, set: hicrbNoILPC2AHB},
	{name: "HICR5", lpc: true, off: lpcHICR5, clear: hicr5L2A | hicr5FWH},
	{name: "SCU180", off: scuPCIe, clear: pcieVGAMMIO | pcieVGADMA | pcieBMCMMIO | pcieBMCDMA},
	{name: "SCU2C", off: scuMisc, set: miscNoP2AWrites | miscNoUART | miscNoLPCToSPI},
	{name: "SCU04", off: scu.Reset, set: resetXDMA},
}

func (s setting) closed(v uint32) bool { return v&(s.clear|s.set) == s.set }

// Close closes the bridges and reads the registers back:
//
//   - iLPC2AHB, the Super I/O device that reads and writes any address
//   - LPC memory and firmware hub cycles to the AHB
//   - the PCIe BARs of the VGA and the BMC device that lead to the AHB, and
//     the DMA of both. The VGA itself keeps working
//   - the debug commands that a password starts on UART5 or UART1. The UART
//     stays a UART, and so does its routing
//   - LPC to the SPI flash of the host
//   - X-DMA, which stays in reset
//
// A bridge that is closed already is not written. If the host opens one again
// meanwhile, Close repeats all of it, up to a bound, and returns [ErrOpen] if a
// bridge is still open then.
func Close(cfg Config) error {
	cfg.Normalize()
	var err error
	for range maxPasses {
		cfg.pass()
		if err = Check(cfg); err == nil {
			return nil
		}
	}
	return err
}

func (c *Config) pass() {
	for _, s := range settings {
		v := c.read(s)
		if s.closed(v) {
			continue
		}
		if s.lpc {
			c.Registers.Write(c.LPCBase+s.off, v&^s.clear|s.set)
			_ = c.read(s)
			continue
		}
		c.SCU.Update(s.off, s.clear, s.set)
	}
}

// Check returns [ErrOpen] with the registers that leave a bridge open. It
// changes nothing.
func Check(cfg Config) error {
	cfg.Normalize()
	var open []string
	for _, s := range settings {
		if v := cfg.read(s); !s.closed(v) {
			open = append(open, fmt.Sprintf("%s=%#08x", s.name, v))
		}
	}
	if len(open) != 0 {
		return fmt.Errorf("%w: %s", ErrOpen, strings.Join(open, " "))
	}
	return nil
}

func (c *Config) read(s setting) uint32 {
	if s.lpc {
		return c.Registers.Read(c.LPCBase + s.off)
	}
	return c.SCU.Read(s.off)
}
