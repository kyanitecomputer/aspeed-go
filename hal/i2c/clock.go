// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package i2c

import "fmt"

// timing returns the I2CD04 clock fields for an SCL of at most busHz.
//
// SCL = APB / (2^base * (tCKLow + tCKHigh)) with each of tCKLow and tCKHigh
// 1 to 16 base clock cycles (datasheet 49.5). The base is the smallest that
// fits, so the cycle counts, and with them the timing resolution, stay large.
// The low phase gets the odd cycle, as I2C requires it to be the longer one.
func timing(apbHz, busHz uint32) (uint32, error) {
	if busHz == 0 || apbHz < busHz {
		return 0, fmt.Errorf("%w: SCL %d Hz from APB %d Hz", ErrConfig, busHz, apbHz)
	}
	divisor := (uint64(apbHz) + uint64(busHz) - 1) / uint64(busHz)
	for base := uint(timingMinBase); base <= timingMaxBase; base++ {
		cycles := (divisor + 1<<base - 1) >> base
		if cycles > 2*timingMaxHalf {
			continue
		}
		cycles = max(cycles, 2)
		high := cycles / 2
		low := cycles - high
		return uint32(high-1)<<timingHighPos | uint32(low-1)<<timingLowPos | uint32(base), nil
	}
	return 0, fmt.Errorf("%w: SCL %d Hz is out of reach from APB %d Hz", ErrConfig, busHz, apbHz)
}

// actualFrequency is the SCL frequency produced by the clock fields tim.
func actualFrequency(apbHz, tim uint32) uint32 {
	base := tim & timingBaseMask
	high := tim>>timingHighPos&0xf + 1
	low := tim>>timingLowPos&0xf + 1
	return uint32(uint64(apbHz) / (uint64(1<<base) * uint64(high+low)))
}
