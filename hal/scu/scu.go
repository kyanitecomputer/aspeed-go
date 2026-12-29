// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package scu writes the AST2500 system control unit on behalf of the drivers
// that need a reset, a clock or a pin function from it.
//
// Its registers are shared twice over: one register holds bits of several
// blocks, and one key in SCU00 opens all of them. Two goroutines that unlock,
// change and lock on their own lose each other's writes, so every driver goes
// through [Unit], which takes one lock for the whole program.
package scu

import (
	"sync"

	"src.kyanite.computer/aspeed-go/reg"
)

// AST2500 register offsets (AST2500 datasheet v1.8, "System Control Unit").
const (
	// AST2500Base is the base address of the system control unit.
	AST2500Base uint32 = 0x1e6e2000

	// Reset is SCU04, System Reset Control. A set bit holds a block in reset.
	Reset uint32 = 0x04
	// ClockSelection is SCU08.
	ClockSelection uint32 = 0x08
	// HPLL is SCU24, the H-PLL parameters.
	HPLL uint32 = 0x24
	// Strap is SCU70, the hardware strapping.
	Strap uint32 = 0x70
	// StrapClear is SCU7C. A bit written as 1 clears that bit of the strap,
	// which writes to SCU70 can only set. It reads as the silicon revision.
	StrapClear uint32 = 0x7c
	// PinControl4 is SCU8C, Multi-function Pin Control #4.
	PinControl4 uint32 = 0x8c

	protect   uint32 = 0x00 // reads 1 while unlocked
	unlockKey uint32 = 0x1688a8a8
	lockKey   uint32 = 1
)

const (
	strapClock25 = 1 << 23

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

// mu serialises the writers of all units: the hardware has only one.
var mu sync.Mutex

// Unit is a system control unit. The zero value is the one of the AST2500.
type Unit struct {
	// Base is the base address, [AST2500Base] when zero.
	Base uint32
	// Registers overrides register access, for tests and models.
	Registers reg.Registers
}

// Writer changes registers while the write protection is off. Offsets are
// relative to the unit.
type Writer struct{ u Unit }

// Read returns the register at off.
func (w Writer) Read(off uint32) uint32 { return w.u.Read(off) }

// Write stores val in the register at off. It reads the register afterwards:
// the write is done before the key goes back, and before the caller goes on to
// a block that it released.
func (w Writer) Write(off, val uint32) {
	w.u.regs().Write(w.u.base()+off, val)
	_ = w.Read(off)
}

func (u Unit) regs() reg.Registers {
	if u.Registers != nil {
		return u.Registers
	}
	return reg.Memory{}
}

func (u Unit) base() uint32 {
	if u.Base != 0 {
		return u.Base
	}
	return AST2500Base
}

// Read returns the register at off. Reading needs no lock.
func (u Unit) Read(off uint32) uint32 { return u.regs().Read(u.base() + off) }

// Unlocked runs fn with the write protection lifted and no other writer at
// work, and puts the protection back if it was on. fn must not call a method
// of Unit that writes, which would wait for itself.
func (u Unit) Unlocked(fn func(Writer)) {
	mu.Lock()
	defer mu.Unlock()
	w := Writer{u}
	if u.Read(protect) == 0 {
		w.Write(protect, unlockKey)
		defer w.Write(protect, lockKey)
	}
	fn(w)
}

// Lock turns the write protection on and reports whether it was off. A loader
// may leave it off, and [Unit.Unlocked] then would for good.
func (u Unit) Lock() (wasOpen bool) {
	mu.Lock()
	defer mu.Unlock()
	if u.Read(protect) == 0 {
		return false
	}
	Writer{u}.Write(protect, lockKey)
	return true
}

// Update clears and then sets bits of the register at off.
func (u Unit) Update(off, clearBits, setBits uint32) {
	u.Unlocked(func(w Writer) { w.Write(off, w.Read(off)&^clearBits|setBits) })
}

// UpdateInCrash is [Unit.Update] without the lock of the program, whose owner may
// be dead. It is only for the last writes before a reset, when nobody else runs.
func (u Unit) UpdateInCrash(off, clearBits, setBits uint32) {
	w := Writer{u}
	w.Write(protect, unlockKey)
	w.Write(off, w.Read(off)&^clearBits|setBits)
	w.Write(protect, lockKey)
}

// ReleaseReset takes the blocks of bits, as in SCU04, out of reset. It writes
// nothing if a loader already did.
func (u Unit) ReleaseReset(bits uint32) {
	if u.Read(Reset)&bits != 0 {
		u.Update(Reset, bits, 0)
	}
}

// APBClockHz returns the APB (PCLK) frequency: the H-PLL divided by the PCLK
// divider, 4 to 32 in steps of 4 (SCU08[25:23]). The H-PLL runs at
// CLKIN * (M+1) / ((N+1) * (P+1)), and CLKIN is 24 MHz unless strap bit 23
// selects 25 MHz.
func (u Unit) APBClockHz() uint32 {
	clkin := uint64(clkin24MHz)
	if u.Read(Strap)&strapClock25 != 0 {
		clkin = clkin25MHz
	}
	pll := u.Read(HPLL)
	hpll := clkin
	if pll&hpllBypass == 0 {
		num := uint64(pll >> hpllNumShift & hpllNumMask)
		den := uint64(pll & hpllDenumMask)
		post := uint64(pll >> hpllPostShift & hpllPostMask)
		hpll = clkin * (num + 1) / ((den + 1) * (post + 1))
	}
	div := uint64(u.Read(ClockSelection)>>apbDivShift&apbDivMask)*apbDivStep + apbDivBase
	return uint32(hpll / div)
}
