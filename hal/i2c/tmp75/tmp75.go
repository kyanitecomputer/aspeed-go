// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package tmp75 reads TMP75 temperature sensors, and the LM75 and its many
// relatives that have the temperature in the same place.
//
// The reader leaves the configuration and the limits of the sensor alone: it
// measures from power-on, and its alert pin may be wired to something.
package tmp75

import (
	"errors"
	"fmt"

	hali2c "src.kyanite.computer/embedded-go-hal/i2c"
)

const regTemperature = 0x00

// ErrConfig reports an unusable configuration.
var ErrConfig = errors.New("tmp75: invalid config")

// Sensor is a TMP75.
type Sensor struct {
	bus  hali2c.Bus
	addr uint16
}

// New returns a reader for the sensor at the 7-bit address addr. It does not
// touch the bus yet.
func New(bus hali2c.Bus, addr uint16) (*Sensor, error) {
	if bus == nil || addr == 0 || addr > 0x7f {
		return nil, fmt.Errorf("%w: address %#x", ErrConfig, addr)
	}
	return &Sensor{bus: bus, addr: addr}, nil
}

// Temperature returns the temperature in thousandths of a degree Celsius.
func (s *Sensor) Temperature() (int32, error) {
	var b [2]byte
	if err := hali2c.WriteRead(s.bus, s.addr, []byte{regTemperature}, b[:]); err != nil {
		return 0, fmt.Errorf("tmp75: %w", err)
	}
	// 256ths of a degree, of which the sensor has the upper bits only.
	return int32(int16(uint16(b[0])<<8|uint16(b[1]))) * 1000 / 256, nil
}
