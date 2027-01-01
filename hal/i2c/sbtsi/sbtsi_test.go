// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package sbtsi_test

import (
	"errors"
	"testing"

	hali2c "src.kyanite.computer/embedded-go-hal/i2c"

	"src.kyanite.computer/aspeed-go/hal/i2c/sbtsi"
)

var errNAK = errors.New("NAK")

// cpu is a processor whose temperature rises by 0.875 degrees with every read
// of a part, except that the first part holds the other one.
type cpu struct {
	eighths int
	config  byte
	held    int
	fail    int // the read that fails, from 1
	reads   int
}

func (c *cpu) Transaction(addr uint16, ops []hali2c.Operation) error {
	c.reads++
	if addr != 0x4c || c.reads == c.fail {
		return errNAK
	}
	if len(ops) != 2 || len(ops[0].Write) != 1 || len(ops[1].Read) != 1 {
		return errors.New("fake: not a byte read")
	}
	first := byte(0x01)
	if c.config&0x20 != 0 {
		first = 0x10
	}
	reg := ops[0].Write[0]
	value := c.held
	if reg == first {
		value, c.held = c.eighths, c.eighths
		c.eighths += 7
	}
	switch reg {
	case 0x01:
		ops[1].Read[0] = byte(value >> 3)
	case 0x03:
		ops[1].Read[0] = c.config
	case 0x10:
		ops[1].Read[0] = byte(value&7) << 5
	default:
		return errors.New("fake: no such register")
	}
	return nil
}

func TestTemperature(t *testing.T) {
	for _, tt := range []struct {
		name    string
		eighths int
		config  byte
		want    int32
	}{
		{"zero", 0, 0, 0},
		{"with a fraction", 25*8 + 1, 0, 25125},
		{"highest", 0x7ff, 0, 255875},
		{"decimal part first", 61*8 + 7, 0x20, 61875},
		{"extended range", 25 * 8, 0x04, -24000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s, err := sbtsi.New(&cpu{eighths: tt.eighths, config: tt.config}, 0x4c)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := s.Temperature(); got != tt.want || err != nil {
				t.Errorf("Temperature = %d, %v, want %d", got, err, tt.want)
			}
		})
	}
}

func TestErrors(t *testing.T) {
	for fail := 1; fail <= 3; fail++ {
		s, err := sbtsi.New(&cpu{eighths: 400, fail: fail}, 0x4c)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := s.Temperature(); got != 0 || !errors.Is(err, errNAK) {
			t.Errorf("read %d fails: %d, %v", fail, got, err)
		}
	}
	if _, err := sbtsi.New(nil, 0x4c); !errors.Is(err, sbtsi.ErrConfig) {
		t.Errorf("no bus: %v", err)
	}
	for _, addr := range []uint16{0, 0x80} {
		if _, err := sbtsi.New(&cpu{}, addr); !errors.Is(err, sbtsi.ErrConfig) {
			t.Errorf("address %#x: %v", addr, err)
		}
	}
}
