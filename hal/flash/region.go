// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package flash

// Region is a byte range of a flash device: the part a driver may modify, or
// a part of the flash map. The zero Region is empty.
type Region struct {
	// Base is the offset of the first byte.
	Base int64
	// Size is the length in bytes.
	Size int64
}

// End returns the offset after the last byte.
func (r Region) End() int64 {
	return r.Base + r.Size
}

// Empty reports whether the region holds no bytes, or is not a range at all.
func (r Region) Empty() bool {
	return r.Size <= 0 || r.Base < 0
}

// Contains reports whether the n bytes at addr lie inside the region. An empty
// region contains nothing, not even zero bytes.
func (r Region) Contains(addr, n int64) bool {
	if r.Empty() || addr < r.Base || n < 0 {
		return false
	}
	// Compare the distances, so that addr+n cannot overflow.
	return addr-r.Base <= r.Size && n <= r.Size-(addr-r.Base)
}

// Overlaps reports whether the two regions share a byte.
func (r Region) Overlaps(o Region) bool {
	if r.Empty() || o.Empty() {
		return false
	}
	return r.Base < o.End() && o.Base < r.End()
}
