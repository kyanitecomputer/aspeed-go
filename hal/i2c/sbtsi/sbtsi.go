// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package sbtsi reads the temperature of AMD processors over their sideband
// temperature sensor interface (SB-TSI).
//
// The value is Tctl, the temperature a fan is controlled by, which some
// processors report with an offset to the one of the die. The processor only
// answers while it has power.
package sbtsi

import (
	"errors"
	"fmt"

	hali2c "src.kyanite.computer/embedded-go-hal/i2c"
)

// Registers (AMD SB-TSI specification, publication 40821).
const (
	regInteger = 0x01
	regConfig  = 0x03
	regDecimal = 0x10 // in bits 7:5

	configExtended  = 1 << 2 // the value has an offset of 49 degrees
	configReadOrder = 1 << 5 // the decimal part has to be read first

	extendedOffset = 49000
)

// ErrConfig reports an unusable configuration.
var ErrConfig = errors.New("sbtsi: invalid config")

// Sensor is the sensor interface of one processor.
type Sensor struct {
	bus  hali2c.Bus
	addr uint16
}

// New returns a reader for the processor at the 7-bit address addr, which is
// 0x4c for the first socket. It does not touch the bus yet.
func New(bus hali2c.Bus, addr uint16) (*Sensor, error) {
	if bus == nil || addr == 0 || addr > 0x7f {
		return nil, fmt.Errorf("%w: address %#x", ErrConfig, addr)
	}
	return &Sensor{bus: bus, addr: addr}, nil
}

// Temperature returns the temperature in thousandths of a degree Celsius.
func (s *Sensor) Temperature() (int32, error) {
	// The processor loses its configuration with its power, so it is read
	// every time.
	config, err := s.read(regConfig)
	if err != nil {
		return 0, err
	}
	// Reading the first part holds the second one.
	order := [2]byte{regInteger, regDecimal}
	if config&configReadOrder != 0 {
		order = [2]byte{regDecimal, regInteger}
	}
	var parts [2]byte
	for i, reg := range order {
		if parts[i], err = s.read(reg); err != nil {
			return 0, err
		}
	}
	integer, decimal := parts[0], parts[1]
	if order[0] == regDecimal {
		integer, decimal = decimal, integer
	}
	t := (int32(integer)<<3 | int32(decimal>>5)) * 125
	if config&configExtended != 0 {
		t -= extendedOffset
	}
	return t, nil
}

// read reads one register. The interface knows no longer transfers.
func (s *Sensor) read(reg byte) (byte, error) {
	var b [1]byte
	if err := hali2c.WriteRead(s.bus, s.addr, []byte{reg}, b[:]); err != nil {
		return 0, fmt.Errorf("sbtsi: register %#02x: %w", reg, err)
	}
	return b[0], nil
}
