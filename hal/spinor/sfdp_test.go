// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package spinor_test

import (
	"encoding/binary"
	"errors"
	"testing"

	"src.kyanite.computer/aspeed-go/hal/spinor"
	"src.kyanite.computer/aspeed-go/hal/spinor/spinortest"
)

// reader serves the SFDP address space from a table; the part past the table
// reads as ones, as on a chip.
func reader(table []byte) func(uint32, []byte) error {
	return func(off uint32, p []byte) error {
		for i := range p {
			p[i] = 0xff
			if int(off)+i < len(table) {
				p[i] = table[int(off)+i]
			}
		}
		return nil
	}
}

func TestParseSFDP(t *testing.T) {
	got, err := spinor.ParseSFDP(reader(spinortest.SFDPTable(64 << 20)))
	if err != nil {
		t.Fatal(err)
	}
	if got.Size != 64<<20 || got.PageSize != 256 || got.Addr != spinor.Addr3Or4 {
		t.Errorf("table = %+v", got)
	}
	want := [4]spinor.EraseType{{4096, 0x20}, {32768, 0x52}, {65536, 0xd8}, {}}
	if got.Erase != want {
		t.Errorf("erase types = %+v, want %+v", got.Erase, want)
	}
	if !got.SupportsErase(65536) || got.SupportsErase(8192) {
		t.Error("SupportsErase is wrong")
	}
}

func TestParseSFDPDensityForms(t *testing.T) {
	tests := []struct {
		name string
		word uint32
		want int64
	}{
		{"N+1 bits", 1<<30 - 1, 128 << 20},
		{"2^N bits", 1<<31 | 33, 1 << 30},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := spinortest.SFDPTable(16 << 20)
			binary.LittleEndian.PutUint32(table[0x30+4:], tt.word)
			got, err := spinor.ParseSFDP(reader(table))
			if err != nil || got.Size != tt.want {
				t.Errorf("Size = %d, %v; want %d", got.Size, err, tt.want)
			}
		})
	}
}

func TestParseSFDPRejects(t *testing.T) {
	tests := []struct {
		name   string
		mutate func([]byte) []byte
	}{
		{"signature", func(b []byte) []byte { b[0] = 'X'; return b }},
		{"major revision", func(b []byte) []byte { b[5] = 2; return b }},
		{"erased chip", func([]byte) []byte { return nil }},
		{"no basic table", func(b []byte) []byte { b[8] = 0x81; return b }},
		{"short basic table", func(b []byte) []byte { b[11] = 4; return b }},
		{"huge density", func(b []byte) []byte { binary.LittleEndian.PutUint32(b[0x34:], 1<<31|60); return b }},
		{"reserved address mode", func(b []byte) []byte { b[0x30+2] |= 3 << 1; return b }},
		{"erase size 2^31", func(b []byte) []byte { b[0x30+28] = 31; return b }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			table := tt.mutate(spinortest.SFDPTable(64 << 20))
			if _, err := spinor.ParseSFDP(reader(table)); !errors.Is(err, spinor.ErrSFDP) {
				t.Errorf("error = %v, want ErrSFDP", err)
			}
		})
	}
}

func TestParseSFDPReadError(t *testing.T) {
	boom := errors.New("bus")
	if _, err := spinor.ParseSFDP(func(uint32, []byte) error { return boom }); !errors.Is(err, boom) {
		t.Errorf("error = %v, want the bus error", err)
	}
}

// FuzzParseSFDP checks that no table makes the parser panic, and that what it
// accepts is something a driver can size a chip from.
func FuzzParseSFDP(f *testing.F) {
	f.Add(spinortest.SFDPTable(64 << 20))
	f.Add(spinortest.SFDPTable(1 << 20))
	f.Add([]byte("SFDP\x06\x01\x00\xff"))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, table []byte) {
		s, err := spinor.ParseSFDP(reader(table))
		if err != nil {
			return
		}
		if s.Size <= 0 || s.Size > 1<<36 || s.PageSize < 1 || s.PageSize > 1<<15 {
			t.Fatalf("implausible geometry from %x: %+v", table, s)
		}
		for _, e := range s.Erase {
			if e.Size < 0 || e.Size > 1<<30 {
				t.Fatalf("implausible erase type from %x: %+v", table, e)
			}
		}
	})
}
