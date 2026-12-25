// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package reg

// Registers is 32-bit register access. Drivers take one so that tests and
// models can stand in for the hardware, which is [Memory].
type Registers interface {
	// Read returns the register at addr.
	Read(addr uint32) uint32
	// Write stores val in the register at addr.
	Write(addr, val uint32)
}

// Memory is the [Registers] of the physical memory.
type Memory struct{}

// Read returns the register at addr.
func (Memory) Read(addr uint32) uint32 { return Read(addr) }

// Write stores val in the register at addr.
func (Memory) Write(addr, val uint32) { Write(addr, val) }
