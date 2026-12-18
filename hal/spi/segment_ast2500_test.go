// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package spi_test

import (
	"testing"

	"src.kyanite.computer/aspeed-go/hal/spi"
)

func TestSegmentAST2500(t *testing.T) {
	tests := []struct {
		name      string
		reg       uint32
		wantStart int64
		wantSize  int64
	}{
		{"CE0 reset", 0x50400000, 0, 128 << 20},
		{"CE1 reset", 0x54500000, 128 << 20, 32 << 20},
		{"CE2 reset", 0x58540000, 160 << 20, 32 << 20},
		{"CE0 64 MiB", 0x4840_0000, 0, 64 << 20},
		{"disabled", 0x60600000, 256 << 20, 0},
		{"boot alias", 0x0800_0000, 0, 64 << 20},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, size, ok := spi.SegmentDecode(spi.AST2500, tt.reg)
			if !ok || start != tt.wantStart || size != tt.wantSize {
				t.Errorf("decode %#x = %#x, %#x, %v; want %#x, %#x", tt.reg, start, size, ok, tt.wantStart, tt.wantSize)
			}
		})
	}
	for _, tt := range tests[:5] {
		if tt.wantSize == 0 {
			continue
		}
		got, ok := spi.SegmentEncode(spi.AST2500, tt.wantStart, tt.wantSize)
		if !ok || got != tt.reg {
			t.Errorf("%s: encode = %#x, %v; want %#x", tt.name, got, ok, tt.reg)
		}
	}
	for _, bad := range [][2]int64{{1, 8 << 20}, {0, 1 << 20}, {-8 << 20, 8 << 20}, {0, 600 << 20}} {
		if _, ok := spi.SegmentEncode(spi.AST2500, bad[0], bad[1]); ok {
			t.Errorf("encode(%#x, %#x) was accepted", bad[0], bad[1])
		}
	}
}

func FuzzSegmentAST2500(f *testing.F) {
	for _, r := range []uint32{0x50400000, 0x54500000, 0x58540000, 0, 0xffffffff} {
		f.Add(r)
	}
	f.Fuzz(func(t *testing.T, r uint32) {
		start, size, ok := spi.SegmentDecode(spi.AST2500, r)
		if !ok || size < 0 || start < 0 && start < -window {
			t.Fatalf("decode %#x = %d, %d, %v", r, start, size, ok)
		}
		if size == 0 || start < 0 {
			return
		}
		got, ok := spi.SegmentEncode(spi.AST2500, start, size)
		if !ok {
			return
		}
		start2, size2, _ := spi.SegmentDecode(spi.AST2500, got)
		if start2 != start || size2 != size {
			t.Fatalf("%#x -> %#x, %#x -> %#x -> %#x, %#x", r, start, size, got, start2, size2)
		}
	})
}
