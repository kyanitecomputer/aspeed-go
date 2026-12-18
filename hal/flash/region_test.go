// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package flash

import (
	"math"
	"testing"
)

func TestRegionContains(t *testing.T) {
	r := Region{Base: 100, Size: 50}
	tests := []struct {
		name    string
		addr, n int64
		want    bool
	}{
		{"all of it", 100, 50, true},
		{"inside", 110, 10, true},
		{"nothing at the end", 150, 0, true},
		{"one byte before", 99, 1, false},
		{"across the start", 90, 20, false},
		{"across the end", 140, 11, false},
		{"after", 150, 1, false},
		{"negative length", 110, -1, false},
		{"overflow", 110, math.MaxInt64, false},
		{"overflowing address", math.MaxInt64, 1, false},
	}
	for _, tt := range tests {
		if got := r.Contains(tt.addr, tt.n); got != tt.want {
			t.Errorf("%s: Contains(%d, %d) = %v, want %v", tt.name, tt.addr, tt.n, got, tt.want)
		}
	}
	for _, empty := range []Region{{}, {Base: 10}, {Base: -1, Size: 5}, {Base: 0, Size: -3}} {
		if empty.Contains(0, 0) || empty.Contains(empty.Base, 1) {
			t.Errorf("%+v contains something", empty)
		}
	}
}

func TestRegionOverlaps(t *testing.T) {
	a := Region{Base: 0, Size: 100}
	tests := []struct {
		name string
		o    Region
		want bool
	}{
		{"same", a, true},
		{"touching", Region{Base: 100, Size: 10}, false},
		{"one byte in", Region{Base: 99, Size: 10}, true},
		{"inside", Region{Base: 10, Size: 10}, true},
		{"enclosing", Region{Base: -10, Size: 200}, false},
		{"empty", Region{Base: 50}, false},
	}
	for _, tt := range tests {
		if got := a.Overlaps(tt.o); got != tt.want {
			t.Errorf("%s: Overlaps = %v, want %v", tt.name, got, tt.want)
		}
		if got := tt.o.Overlaps(a); got != tt.want {
			t.Errorf("%s: reverse Overlaps = %v, want %v", tt.name, got, tt.want)
		}
	}
}
