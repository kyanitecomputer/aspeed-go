// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package spi_test

import (
	"encoding/binary"
	"fmt"

	"src.kyanite.computer/aspeed-go/hal/spinor/spinortest"
)

// The model restates register offsets and bits on purpose, so that a typo in
// the driver's constants fails the tests.
const (
	base   = 0x1e620000
	window = 0x20000000

	offCEType  = 0x00
	offStatus  = 0x08
	offCE0Ctl  = 0x10
	offSeg0    = 0x30
	offDMACtl  = 0x80
	offDMAFlsh = 0x84
	offDMALen  = 0x8c
	offDMASum  = 0x90
	offCmdFlt  = 0xa0
	offAddrFlt = 0xa4

	// What fstart leaves: CE0 reads with the dual output fast read 3Bh at
	// HCLK/3 and one dummy byte, command mode "read command".
	fstartCE0 = 0b010<<28 | 0x3b<<16 | 0xe<<8 | 1<<6 | 0b01

	// The reset values of the segments: 128, 32 and 32 MiB.
	seg0Reset = 0x50400000
	seg1Reset = 0x54500000
	seg2Reset = 0x58540000
)

// fmcModel models the AST2500 FMC as far as the datasheet and the loader's
// flash log routine show it: user mode turns the window into a byte stream to
// the chip while CE# is asserted, the CE's write enable in FMC00 gates it,
// and a write filter turns user mode off.
type fmcModel struct {
	chip *spinortest.Chip
	regs map[uint32]uint32

	// ceTypeLocked drops writes to FMC00, as the lock bits of FMCA8 do.
	ceTypeLocked bool
	// noFilters makes the filter registers mere values, as on the AST2400.
	noFilters bool
	// dmaStuck keeps the DMA from finishing.
	dmaStuck bool

	// state of the user-mode transaction
	asserted bool
	tx       []byte
	rx       []byte
	rxPos    int
	issued   bool

	// log of what reached the chip and of hazards
	windowAccesses int
	strayWrites    int
	ceTypeWrites   []uint32
	commands       [][]byte
}

func newModel(chip *spinortest.Chip) *fmcModel {
	return &fmcModel{
		chip: chip,
		regs: map[uint32]uint32{
			offCEType:   0x8000_002a,
			offCE0Ctl:   fstartCE0,
			offSeg0:     seg0Reset,
			offSeg0 + 4: seg1Reset,
			offSeg0 + 8: seg2Reset,
		},
	}
}

func (m *fmcModel) Read(addr uint32) uint32 {
	off := addr - base
	if addr < base || off >= 0x100 {
		panic(fmt.Sprintf("register read outside the FMC: %#x", addr))
	}
	return m.regs[off]
}

func (m *fmcModel) Write(addr, val uint32) {
	off := addr - base
	if addr < base || off >= 0x100 {
		panic(fmt.Sprintf("register write outside the FMC: %#x", addr))
	}
	switch off {
	case offCEType:
		m.ceTypeWrites = append(m.ceTypeWrites, val)
		if !m.ceTypeLocked {
			m.regs[off] = val
		}
	case offStatus:
		m.regs[off] &^= val & (1<<10 | 1<<9)
	case offCE0Ctl:
		m.setCtl(val)
	case offDMACtl:
		m.regs[off] = val
		m.dma(val)
	default:
		m.regs[off] = val
	}
}

func (m *fmcModel) userModeOff() bool {
	if m.noFilters {
		return false
	}
	if m.regs[offCmdFlt]&1 != 0 {
		return true
	}
	for i := range 5 {
		if m.regs[offAddrFlt]>>(2*i+1)&1 != 0 {
			return true
		}
	}
	return false
}

// setCtl handles a write to the control register of CE0.
func (m *fmcModel) setCtl(val uint32) {
	was := m.asserted
	m.regs[offCE0Ctl] = val
	user := val&3 == 3 && !m.userModeOff()
	m.asserted = user && val&4 == 0
	switch {
	case m.asserted && !was:
		m.tx, m.rx, m.rxPos, m.issued = nil, nil, 0, false
	case !m.asserted && was:
		m.finish()
	}
}

// issue hands the bytes written so far to the chip, with room for the reply.
func (m *fmcModel) issue() {
	m.issued = true
	m.rx = make([]byte, 64<<10)
	if m.ceWritable() {
		m.commands = append(m.commands, append([]byte(nil), m.tx...))
		_ = m.chip.Command(m.tx, m.rx)
	}
}

func (m *fmcModel) finish() {
	if !m.issued && len(m.tx) > 0 {
		m.issue()
	}
	m.tx = nil
}

func (m *fmcModel) ceWritable() bool {
	return m.regs[offCEType]&(1<<16) != 0
}

// Write8 is an AHB byte write to the window of CE0.
func (m *fmcModel) Write8(addr uint32, b uint8) {
	m.windowAccesses++
	if addr < window || addr >= window+128<<20 {
		panic(fmt.Sprintf("window write outside CE0: %#x", addr))
	}
	if !m.asserted {
		// Outside user mode a write to the window is a page program of
		// the chip, if the CE is write enabled.
		if m.ceWritable() {
			m.strayWrites++
		}
		return
	}
	if m.issued {
		return
	}
	m.tx = append(m.tx, b)
}

// Read8 is an AHB byte read from the window of CE0.
func (m *fmcModel) Read8(addr uint32) uint8 {
	m.windowAccesses++
	if !m.asserted {
		return 0xff
	}
	if !m.issued {
		m.issue()
	}
	if m.rxPos >= len(m.rx) {
		return 0xff
	}
	b := m.rx[m.rxPos]
	m.rxPos++
	if !m.ceWritable() {
		return 0
	}
	return b
}

// dma runs the checksum engine when a checksum-only read is started.
func (m *fmcModel) dma(ctl uint32) {
	m.regs[offStatus] &^= 1 << 11
	if ctl&0b101 != 0b101 || m.dmaStuck {
		return
	}
	start := int(m.regs[offDMAFlsh] - window)
	n := int(m.regs[offDMALen]&0x01ff_fffc) + 4
	data := m.chip.Data()
	var sum uint32
	for i := start; i < start+n && i+4 <= len(data); i += 4 {
		sum += binary.LittleEndian.Uint32(data[i:])
	}
	m.regs[offDMASum] = sum
	m.regs[offStatus] |= 1 << 11
}
