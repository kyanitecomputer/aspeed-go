// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package tmp75_test

import (
	"errors"
	"testing"

	hali2c "src.kyanite.computer/embedded-go-hal/i2c"

	"src.kyanite.computer/aspeed-go/hal/i2c/tmp75"
)

var errNAK = errors.New("NAK")

type bus [2]byte

func (b bus) Transaction(addr uint16, ops []hali2c.Operation) error {
	if addr != 0x4c {
		return errNAK
	}
	if len(ops) != 2 || len(ops[0].Write) != 1 || ops[0].Write[0] != 0 {
		return errors.New("fake: not a read of the temperature")
	}
	copy(ops[1].Read, b[:])
	return nil
}

func TestTemperature(t *testing.T) {
	// The values are those of the TMP75 datasheet, table "Temperature Data Format".
	for _, tt := range []struct {
		raw  bus
		want int32
	}{
		{bus{0x7f, 0xf0}, 127937},
		{bus{0x50, 0x00}, 80000},
		{bus{0x19, 0x00}, 25000},
		{bus{0x00, 0x40}, 250},
		{bus{0x00, 0x00}, 0},
		{bus{0xff, 0xc0}, -250},
		{bus{0xe7, 0x00}, -25000},
		{bus{0xc9, 0x00}, -55000},
	} {
		s, err := tmp75.New(tt.raw, 0x4c)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.Temperature(); got != tt.want || err != nil {
			t.Errorf("%#x: %d, %v, want %d", tt.raw, got, err, tt.want)
		}
	}
}

func TestErrors(t *testing.T) {
	s, err := tmp75.New(bus{}, 0x4d)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Temperature(); !errors.Is(err, errNAK) {
		t.Errorf("Temperature = %v", err)
	}
	if _, err := tmp75.New(nil, 0x4c); !errors.Is(err, tmp75.ErrConfig) {
		t.Errorf("no bus: %v", err)
	}
	for _, addr := range []uint16{0, 0x80} {
		if _, err := tmp75.New(bus{}, addr); !errors.Is(err, tmp75.ErrConfig) {
			t.Errorf("address %#x: %v", addr, err)
		}
	}
}
