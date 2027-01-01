// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package pca954x_test

import (
	"errors"
	"slices"
	"sync"
	"testing"

	hali2c "src.kyanite.computer/embedded-go-hal/i2c"

	"src.kyanite.computer/aspeed-go/hal/i2c/pca954x"
)

const addr = 0x71

var errNAK = errors.New("NAK")

// bus has a switch with a part at 0x4c behind every channel, which answers with
// its channel. It is not locked, so that the race detector sees a driver that
// does not lock either.
type bus struct {
	mask  byte
	masks []byte
	fail  []bool // whether the next writes to the switch fail
}

func (b *bus) Transaction(a uint16, ops []hali2c.Operation) error {
	if a == addr {
		b.masks = append(b.masks, ops[0].Write[0])
		if len(b.fail) > 0 {
			fail := b.fail[0]
			b.fail = b.fail[1:]
			if fail {
				return errNAK
			}
		}
		b.mask = ops[0].Write[0]
		return nil
	}
	for n := range uint8(8) {
		if b.mask == 1<<n && a == 0x4c {
			ops[0].Read[0] = n
			return nil
		}
	}
	return errNAK
}

func open(t *testing.T, b *bus, allowed ...uint8) *pca954x.Switch {
	t.Helper()
	s, err := pca954x.New(pca954x.Config{Bus: b, Addr: addr, Channels: allowed})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func channel(t *testing.T, s *pca954x.Switch, n uint8) *pca954x.Channel {
	t.Helper()
	c, err := s.Channel(n)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestChannels(t *testing.T) {
	b := &bus{}
	s := open(t, b, 0, 3)
	var wg sync.WaitGroup
	for _, n := range []uint8{0, 3} {
		c := channel(t, s, n)
		wg.Go(func() {
			for range 50 {
				got := []byte{0xff}
				if err := hali2c.Read(c, 0x4c, got); err != nil || got[0] != n {
					t.Errorf("channel %d: read %d, %v", n, got[0], err)
				}
			}
		})
	}
	wg.Wait()
	if b.mask != 0 {
		t.Errorf("mask %#x is left", b.mask)
	}
	for _, m := range b.masks {
		if m != 0 && m != 1 && m != 8 {
			t.Errorf("connected %#x", m)
		}
	}
}

func TestNotAllowed(t *testing.T) {
	b := &bus{}
	s := open(t, b, 0)
	if _, err := s.Channel(1); !errors.Is(err, pca954x.ErrChannel) {
		t.Errorf("Channel(1) = %v", err)
	}
	if err := hali2c.Write(channel(t, s, 0), addr, []byte{2}); !errors.Is(err, pca954x.ErrAddress) {
		t.Errorf("a write to the switch = %v", err)
	}
	if b.masks != nil {
		t.Errorf("wrote %#x", b.masks)
	}
}

func TestErrors(t *testing.T) {
	for _, tt := range []struct {
		name      string
		addr      uint16
		fail      []bool
		err       error
		connected bool // and reported as such
		masks     []byte
	}{
		{"no such part", 0x4d, nil, errNAK, false, []byte{1, 0}},
		{"no switch", 0x4c, []bool{true, true, true}, errNAK, true, []byte{1, 0, 0}},
		{"connect fails", 0x4c, []bool{true}, errNAK, false, []byte{1, 0}},
		{"disconnect fails once", 0x4c, []bool{false, true}, nil, false, []byte{1, 0, 0}},
		{"disconnect fails", 0x4c, []bool{false, true, true}, errNAK, true, []byte{1, 0, 0}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			b := &bus{fail: tt.fail}
			err := hali2c.Read(channel(t, open(t, b, 0), 0), tt.addr, make([]byte, 1))
			if !errors.Is(err, tt.err) || errors.Is(err, pca954x.ErrConnected) != tt.connected {
				t.Errorf("error: %v", err)
			}
			if !slices.Equal(b.masks, tt.masks) {
				t.Errorf("wrote %#x, want %#x", b.masks, tt.masks)
			}
		})
	}
}

func TestConfig(t *testing.T) {
	for _, cfg := range []pca954x.Config{
		{Addr: addr, Channels: []uint8{0}},
		{Bus: &bus{}, Channels: []uint8{0}},
		{Bus: &bus{}, Addr: 0x78, Channels: []uint8{0}},
		{Bus: &bus{}, Addr: addr},
		{Bus: &bus{}, Addr: addr, Channels: []uint8{8}},
	} {
		if _, err := pca954x.New(cfg); !errors.Is(err, pca954x.ErrConfig) {
			t.Errorf("New(%+v) = %v", cfg, err)
		}
	}
}
