// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package i2c

import (
	"fmt"

	"src.kyanite.computer/aspeed-go/hal/scu"
)

// AST2500 system control unit registers the I2C block depends on (AST2500
// datasheet v1.8, "System Control Unit").
const (
	// AST2500SCUBase is the base of the system control unit.
	AST2500SCUBase = scu.AST2500Base

	scuPinsHigh = 0x90 // SCU90 multi-function pin control #5
	scuPinsLow  = 0xa4 // SCUA4 multi-function pin control #8

	scuResetI2C    = 1 << 2
	scuPinsSD1     = 1 << 0
	scuPinsFirst   = 3 // first bus selected by SCU90
	scuPinsShift   = 16
	scuPinsLowBit  = 12 // SCUA4[12] is SCL1, then SDA1, SCL2, SDA2
	scuPinsSD1From = 10
	scuPinsSD1To   = 13
)

// SCU reaches the system control unit registers the I2C block needs. The zero
// value addresses the AST2500 SCU with direct memory access.
type SCU struct {
	// Base is the SCU base address, [AST2500SCUBase] when zero.
	Base uint32
	// Registers overrides register access, for tests and models.
	Registers Registers
}

func (s SCU) unit() scu.Unit { return scu.Unit{Base: s.Base, Registers: s.Registers} }

// APBClockHz returns the APB (PCLK) frequency, see [scu.Unit.APBClockHz].
func (s SCU) APBClockHz() uint32 { return s.unit().APBClockHz() }

// ReleaseReset takes the I2C block out of reset if it is held there. The
// block has no clock gate, so releasing the reset is all it takes to start it.
// A reset a loader already released is left alone.
func (s SCU) ReleaseReset() { s.unit().ReleaseReset(scuResetI2C) }

// EnablePins routes the SCL and SDA pins of bus (1 to 14) to its controller.
// I2C1 and I2C2 are routed by default and I2C10 to I2C13 share their pins
// with SD1, which has to be off.
func (s SCU) EnablePins(bus int) error {
	u := s.unit()
	switch {
	case bus < 1 || bus > NumBuses:
		return fmt.Errorf("%w: bus %d", ErrConfig, bus)
	case bus < scuPinsFirst:
		u.Update(scuPinsLow, 0, 3<<(scuPinsLowBit+2*(bus-1)))
	default:
		if bus >= scuPinsSD1From && bus <= scuPinsSD1To && u.Read(scuPinsHigh)&scuPinsSD1 != 0 {
			return fmt.Errorf("%w: I2C%d pins are in use by SD1", ErrConfig, bus)
		}
		u.Update(scuPinsHigh, 0, 1<<(scuPinsShift+bus-scuPinsFirst))
	}
	return nil
}
