// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package i2c

import "fmt"

// AST2500 system control unit registers the I2C block depends on (AST2500
// datasheet v1.8, "System Control Unit").
const (
	// AST2500SCUBase is the base of the system control unit.
	AST2500SCUBase uint32 = 0x1e6e2000

	scuProtectKey = 0x00 // SCU00, reads 1 while unlocked
	scuReset      = 0x04 // SCU04 system reset control
	scuClockSel   = 0x08 // SCU08 clock selection
	scuHPLL       = 0x24 // SCU24 H-PLL parameter
	scuStrap      = 0x70 // SCU70 hardware strap
	scuPinsHigh   = 0x90 // SCU90 multi-function pin control #5
	scuPinsLow    = 0xa4 // SCUA4 multi-function pin control #8

	scuUnlockKey   = 0x1688a8a8
	scuLockKey     = 1
	scuResetI2C    = 1 << 2
	scuStrapClk25  = 1 << 23
	scuPinsSD1     = 1 << 0
	scuPinsFirst   = 3 // first bus selected by SCU90
	scuPinsShift   = 16
	scuPinsLowBit  = 12 // SCUA4[12] is SCL1, then SDA1, SCL2, SDA2
	scuPinsSD1From = 10
	scuPinsSD1To   = 13

	hpllBypass    = 1 << 20
	hpllDenumMask = 0x1f
	hpllNumShift  = 5
	hpllNumMask   = 0xff
	hpllPostShift = 13
	hpllPostMask  = 0x3f
	apbDivShift   = 23
	apbDivMask    = 0x7
	apbDivStep    = 4
	apbDivBase    = 4
	clkin24MHz    = 24000000
	clkin25MHz    = 25000000
)

// SCU reaches the system control unit registers the I2C block needs. The zero
// value addresses the AST2500 SCU with direct memory access.
type SCU struct {
	// Base is the SCU base address, [AST2500SCUBase] when zero.
	Base uint32
	// Registers overrides register access, for tests and models.
	Registers Registers
}

func (s SCU) regs() Registers {
	if s.Registers != nil {
		return s.Registers
	}
	return mmio{}
}

func (s SCU) base() uint32 {
	if s.Base != 0 {
		return s.Base
	}
	return AST2500SCUBase
}

// APBClockHz returns the APB (PCLK) frequency: the H-PLL divided by the PCLK
// divider, 4 to 32 in steps of 4 (SCU08[25:23]). The H-PLL runs at
// CLKIN * (M+1) / ((N+1) * (P+1)), and CLKIN is 24 MHz unless strap bit 23
// selects 25 MHz.
func (s SCU) APBClockHz() uint32 {
	r, b := s.regs(), s.base()
	clkin := uint64(clkin24MHz)
	if r.Read(b+scuStrap)&scuStrapClk25 != 0 {
		clkin = clkin25MHz
	}
	pll := r.Read(b + scuHPLL)
	hpll := clkin
	if pll&hpllBypass == 0 {
		num := uint64(pll >> hpllNumShift & hpllNumMask)
		den := uint64(pll & hpllDenumMask)
		post := uint64(pll >> hpllPostShift & hpllPostMask)
		hpll = clkin * (num + 1) / ((den + 1) * (post + 1))
	}
	div := uint64(r.Read(b+scuClockSel)>>apbDivShift&apbDivMask)*apbDivStep + apbDivBase
	return uint32(hpll / div)
}

// ReleaseReset takes the I2C block out of reset if it is held there. The
// block has no clock gate, so releasing the reset is all it takes to start it.
// A reset a loader already released is left alone.
func (s SCU) ReleaseReset() {
	r, b := s.regs(), s.base()
	v := r.Read(b + scuReset)
	if v&scuResetI2C == 0 {
		return
	}
	s.unlocked(func() { r.Write(b+scuReset, v&^scuResetI2C) })
}

// EnablePins routes the SCL and SDA pins of bus (1 to 14) to its controller.
// I2C1 and I2C2 are routed by default and I2C10 to I2C13 share their pins
// with SD1, which has to be off.
func (s SCU) EnablePins(bus int) error {
	r, b := s.regs(), s.base()
	switch {
	case bus < 1 || bus > NumBuses:
		return fmt.Errorf("%w: bus %d", ErrConfig, bus)
	case bus < scuPinsFirst:
		bit := uint32(3) << (scuPinsLowBit + 2*(bus-1))
		s.unlocked(func() { r.Write(b+scuPinsLow, r.Read(b+scuPinsLow)|bit) })
	default:
		if bus >= scuPinsSD1From && bus <= scuPinsSD1To && r.Read(b+scuPinsHigh)&scuPinsSD1 != 0 {
			return fmt.Errorf("%w: I2C%d pins are in use by SD1", ErrConfig, bus)
		}
		bit := uint32(1) << (scuPinsShift + bus - scuPinsFirst)
		s.unlocked(func() { r.Write(b+scuPinsHigh, r.Read(b+scuPinsHigh)|bit) })
	}
	return nil
}

// unlocked runs fn with the SCU write protection lifted, and puts the
// protection back if it was on.
func (s SCU) unlocked(fn func()) {
	r, b := s.regs(), s.base()
	was := r.Read(b + scuProtectKey)
	if was == 0 {
		r.Write(b+scuProtectKey, scuUnlockKey)
	}
	fn()
	if was == 0 {
		r.Write(b+scuProtectKey, scuLockKey)
	}
}
