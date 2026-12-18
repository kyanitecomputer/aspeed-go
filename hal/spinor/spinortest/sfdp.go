// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package spinortest

import "encoding/binary"

// SFDPTable returns an SFDP table for a chip of size bytes laid out as a
// Micron MT25Q's is: one parameter header for the 16-word basic table, 3 or
// 4-byte addresses, 256-byte pages and erase types of 4 KiB, 32 KiB and
// 64 KiB.
func SFDPTable(size int64) []byte {
	const (
		words = 16
		ptr   = 0x30
	)
	t := make([]byte, ptr+words*4)
	copy(t, "SFDP")
	t[4], t[5], t[6], t[7] = 6, 1, 0, 0xff // JESD216 1.6, one header

	// Parameter header: ID 0xff00, revision 1.6, length, pointer.
	copy(t[8:], []byte{0x00, 6, 1, words, ptr, 0, 0, 0xff})

	w := func(i int, v uint32) { binary.LittleEndian.PutUint32(t[ptr+i*4:], v) }
	// Word 1: 4 KiB erase supported with 0x20, 3 or 4 byte addresses.
	w(0, 0x20<<8|1<<17|1)
	w(1, uint32(size*8-1))
	// Words 8 and 9: erase types 1 to 3 with their 3-byte opcodes.
	w(7, uint32(12)|0x20<<8|uint32(15)<<16|0x52<<24)
	w(8, uint32(16)|0xd8<<8)
	// Word 11: 256-byte pages.
	w(10, 8<<4)
	return t
}
