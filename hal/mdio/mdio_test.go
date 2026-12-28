// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package mdio

import (
	"testing"
	"time"
)

func TestWithin(t *testing.T) {
	// The first look comes too early, and the next one after the timeout.
	calls := 0
	late := func() bool {
		calls++
		if calls == 1 {
			time.Sleep(2 * time.Millisecond)
			return false
		}
		return true
	}
	if !within(time.Millisecond, late) || calls != 2 {
		t.Errorf("an access that was done late is a timeout after %d calls", calls)
	}
	if within(time.Millisecond, func() bool { return false }) {
		t.Error("an access that never ends is not a timeout")
	}
}
