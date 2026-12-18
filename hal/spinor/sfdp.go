// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package spinor

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// SFDP (JEDEC JESD216) is the table a SPI NOR chip returns for opcode 0x5a.
// ParseSFDP reads what a driver needs of the basic flash parameter table: the
// density, the page size, the address modes and the erase types.
const (
	sfdpSignature  = "SFDP"
	sfdpHeaderSize = 8
	// maxParamHeaders bounds the parameter headers looked at: the basic
	// table comes first on every chip, and the header count is a byte.
	maxParamHeaders = 16
	// bfptWords is how much of the basic table is read, the 20 words of
	// JESD216D; a table of 9 words (JESD216) is valid too.
	bfptWords    = 20
	bfptMinWords = 9
	// maxDensityBytes bounds the density a table may claim.
	maxDensityBytes = 1 << 36
	maxEraseExp     = 30
)

// ErrSFDP reports a table that [ParseSFDP] cannot make sense of.
var ErrSFDP = errors.New("spinor: invalid SFDP table")

// AddrMode tells which address lengths a chip takes.
type AddrMode uint8

// The address modes of the basic flash parameter table.
const (
	Addr3Only AddrMode = iota // 3 bytes
	Addr3Or4                  // 3 bytes, or 4 with a mode change or a 4-byte opcode
	Addr4Only                 // 4 bytes
)

// EraseType is one erase size a chip supports and its 3-byte-address opcode.
type EraseType struct {
	Size   int64
	Opcode byte
}

// SFDP is the part of the basic flash parameter table the driver uses.
type SFDP struct {
	Major, Minor uint8
	// Size is the capacity in bytes.
	Size int64
	// PageSize is the program page size, 256 if the table is too old to say.
	PageSize int
	// Addr tells the address lengths.
	Addr AddrMode
	// Erase holds the erase types 1 to 4, a zero Size for each unused one.
	Erase [4]EraseType
}

// SupportsErase reports whether the chip has an erase type of size bytes.
func (s SFDP) SupportsErase(size int64) bool {
	for _, e := range s.Erase {
		if e.Size == size {
			return true
		}
	}
	return false
}

// ParseSFDP reads and checks the basic flash parameter table through read,
// which fills p from the SFDP address space at off. A read error is returned
// as it is; a table that does not make sense gives [ErrSFDP].
func ParseSFDP(read func(off uint32, p []byte) error) (SFDP, error) {
	var hdr [sfdpHeaderSize]byte
	if err := read(0, hdr[:]); err != nil {
		return SFDP{}, err
	}
	if string(hdr[:4]) != sfdpSignature || hdr[5] != 1 {
		return SFDP{}, fmt.Errorf("%w: header %x", ErrSFDP, hdr)
	}
	n := min(int(hdr[6])+1, maxParamHeaders)
	for i := range n {
		var ph [8]byte
		if err := read(sfdpHeaderSize+uint32(i)*8, ph[:]); err != nil {
			return SFDP{}, err
		}
		// The basic flash parameter table has the ID 0xff00.
		if ph[0] != 0x00 || ph[7] != 0xff {
			continue
		}
		words := min(int(ph[3]), bfptWords)
		ptr := uint32(ph[4]) | uint32(ph[5])<<8 | uint32(ph[6])<<16
		if words < bfptMinWords || ph[2] != 1 {
			return SFDP{}, fmt.Errorf("%w: basic table of %d words, revision %d.%d", ErrSFDP, ph[3], ph[2], ph[1])
		}
		var tbl [bfptWords * 4]byte
		if err := read(ptr, tbl[:words*4]); err != nil {
			return SFDP{}, err
		}
		s, err := parseBFPT(tbl[:words*4])
		s.Major, s.Minor = hdr[5], hdr[4]
		return s, err
	}
	return SFDP{}, fmt.Errorf("%w: no basic flash parameter table", ErrSFDP)
}

// parseBFPT decodes the basic table, at least bfptMinWords long.
func parseBFPT(t []byte) (SFDP, error) {
	word := func(i int) uint32 { return binary.LittleEndian.Uint32(t[i*4:]) }
	var s SFDP
	s.Addr = AddrMode(word(0) >> 17 & 3)
	if s.Addr > Addr4Only {
		return SFDP{}, fmt.Errorf("%w: address mode %d", ErrSFDP, s.Addr)
	}

	d := word(1)
	var bits uint64
	if d&(1<<31) != 0 {
		exp := d &^ (1 << 31)
		if exp > 40 {
			return SFDP{}, fmt.Errorf("%w: density 2^%d bits", ErrSFDP, exp)
		}
		bits = 1 << exp
	} else {
		bits = uint64(d) + 1
	}
	if bits%8 != 0 || bits/8 > maxDensityBytes {
		return SFDP{}, fmt.Errorf("%w: density %d bits", ErrSFDP, bits)
	}
	s.Size = int64(bits / 8)

	for i := range 4 {
		w := word(7 + i/2)
		field := w >> (16 * (i % 2))
		exp, op := field&0xff, byte(field>>8)
		if exp == 0 {
			continue
		}
		if exp > maxEraseExp {
			return SFDP{}, fmt.Errorf("%w: erase size 2^%d", ErrSFDP, exp)
		}
		s.Erase[i] = EraseType{Size: 1 << exp, Opcode: op}
	}

	s.PageSize = 256
	if len(t) >= 11*4 {
		s.PageSize = 1 << (word(10) >> 4 & 0xf)
	}
	return s, nil
}
