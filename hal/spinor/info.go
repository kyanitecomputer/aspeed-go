// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package spinor

// Info describes a SPI NOR chip model.
type Info struct {
	// Name is the part number family.
	Name string
	// ID is the JEDEC RDID response: manufacturer, memory type, capacity.
	ID [3]byte
	// Size is the capacity in bytes.
	Size int64
	// FlagStatus tells that the chip has the flag status register (opcode
	// 0x70) that reports failed erases and programs and writes to protected
	// blocks; Micron parts do.
	FlagStatus bool
}

const mib = 1 << 20

// known lists the chips the boards that use this driver have, or that the
// models of the emulator stand for. A chip not listed can still be used if
// its SFDP table is readable.
var known = []Info{
	{"MT25QL128ABA", [3]byte{0x20, 0xba, 0x18}, 16 * mib, true},
	{"MT25QL256ABA", [3]byte{0x20, 0xba, 0x19}, 32 * mib, true},
	{"MT25QL512ABB", [3]byte{0x20, 0xba, 0x20}, 64 * mib, true},
	{"MT25QL01GBBB", [3]byte{0x20, 0xba, 0x21}, 128 * mib, true},
	{"MX25L25645G", [3]byte{0xc2, 0x20, 0x19}, 32 * mib, false},
	{"MX25L51245G", [3]byte{0xc2, 0x20, 0x1a}, 64 * mib, false},
	{"W25Q128JV", [3]byte{0xef, 0x40, 0x18}, 16 * mib, false},
	{"W25Q256JV", [3]byte{0xef, 0x40, 0x19}, 32 * mib, false},
	{"W25Q512JV", [3]byte{0xef, 0x40, 0x20}, 64 * mib, false},
}

// Identify returns the chip with the JEDEC ID id, if the driver knows it.
func Identify(id [3]byte) (Info, bool) {
	for _, i := range known {
		if i.ID == id {
			return i, true
		}
	}
	return Info{}, false
}

// manufacturerMicron is the JEDEC manufacturer ID of Micron, whose chips all
// have the flag status register.
const manufacturerMicron = 0x20
