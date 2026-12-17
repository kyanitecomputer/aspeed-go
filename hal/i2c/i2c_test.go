// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package i2c_test

import (
	"bytes"
	"errors"
	"io"
	"testing"
	"time"

	hali2c "src.kyanite.computer/embedded-go-hal/i2c"

	"src.kyanite.computer/aspeed-go/hal/i2c"
	"src.kyanite.computer/aspeed-go/hal/i2c/at24"
)

const (
	testGlobal = 0x1000
	testBus    = 8
	testBase   = testGlobal + 0x300 // bus 8 is the first block of the high half
	eepromAddr = 0x51
)

func eepromImage(n int) []byte {
	img := make([]byte, n)
	for i := range img {
		img[i] = byte(i*7 + i>>8)
	}
	return img
}

func newController(t *testing.T, h *hw) *i2c.Controller {
	t.Helper()
	cfg := i2c.DefaultConfig()
	cfg.Base = testGlobal
	cfg.Bus = testBus
	cfg.APBClockHz = 49500000
	cfg.Registers = h
	cfg.Now = h.Now
	c, err := i2c.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewProgramsController(t *testing.T) {
	h := newHW(testBase)
	c := newController(t, h)
	if h.regs[offFunc] != 1 {
		t.Errorf("function control = %#x, want master enable only", h.regs[offFunc])
	}
	if got := c.Frequency(); got > 100000 || got < 95000 {
		t.Errorf("Frequency() = %d, want just under 100 kHz", got)
	}
	if h.regs[offTiming1]&0xf == 0 {
		t.Errorf("timing register %#x has no base divisor", h.regs[offTiming1])
	}
	if h.regs[offIntrCtrl] == 0 {
		t.Error("interrupt status bits are not enabled to latch")
	}
}

func TestReadAtThroughController(t *testing.T) {
	img := eepromImage(2048)
	h := newHW(testBase)
	ee := &eeprom24{data: img}
	h.slaves[eepromAddr] = ee
	c := newController(t, h)

	r, err := at24.New(at24.Config{Bus: c, Addr: eepromAddr, Size: len(img), ChunkSize: 100, Retries: 0})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 300)
	n, err := r.ReadAt(got, 0x123)
	if err != nil || n != len(got) {
		t.Fatalf("ReadAt = %d, %v", n, err)
	}
	if !bytes.Equal(got, img[0x123:0x123+300]) {
		t.Error("data mismatch")
	}
	if ee.writes != 0 {
		t.Errorf("EEPROM saw %d data writes", ee.writes)
	}
}

func TestTransactionSequences(t *testing.T) {
	tests := []struct {
		name string
		ops  func() []hali2c.Operation
		want string
	}{
		{
			name: "pointer write then read repeats start",
			ops: func() []hali2c.Operation {
				return []hali2c.Operation{{Write: []byte{0x00, 0x02}}, {Read: make([]byte, 2)}}
			},
			want: "S 51 W tx 00 tx 02 S 51 R rx0 rx1! P",
		},
		{
			name: "adjacent reads form one transfer",
			ops: func() []hali2c.Operation {
				return []hali2c.Operation{{Write: []byte{0, 0}}, {Read: make([]byte, 2)}, {Read: make([]byte, 1)}}
			},
			want: "S 51 W tx 00 tx 00 S 51 R rx0 rx1 rx2! P",
		},
		{
			name: "adjacent writes form one transfer",
			ops: func() []hali2c.Operation {
				return []hali2c.Operation{{Write: []byte{0}}, {Write: []byte{3}}}
			},
			want: "S 51 W tx 00 tx 03 P",
		},
		{
			name: "read between writes ends with NACK before the restart",
			ops: func() []hali2c.Operation {
				return []hali2c.Operation{{Write: []byte{0, 0}}, {Read: make([]byte, 1)}, {Write: []byte{0, 1}}}
			},
			want: "S 51 W tx 00 tx 00 S 51 R rx0! S 51 W tx 00 tx 01 P",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHW(testBase)
			h.slaves[eepromAddr] = &eeprom24{data: eepromImage(16)}
			c := newController(t, h)
			ops := tc.ops()
			if err := c.Transaction(eepromAddr, ops); err != nil {
				t.Fatal(err)
			}
			if got := h.transcript(); got != tc.want {
				t.Errorf("bus = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTransactionReadValues(t *testing.T) {
	img := eepromImage(32)
	h := newHW(testBase)
	h.slaves[eepromAddr] = &eeprom24{data: img}
	c := newController(t, h)

	got := make([]byte, 5)
	if err := hali2c.WriteRead(c, eepromAddr, []byte{0, 9}, got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, img[9:14]) {
		t.Errorf("read %x, want %x", got, img[9:14])
	}
}

func TestTransactionRejects(t *testing.T) {
	h := newHW(testBase)
	c := newController(t, h)
	tests := []struct {
		name string
		addr uint16
		ops  []hali2c.Operation
		want error
	}{
		{"10-bit address", 0x80, []hali2c.Operation{{Write: []byte{1}}}, i2c.ErrAddress},
		{"no operations", 0x50, nil, i2c.ErrOperation},
		{"empty operation", 0x50, []hali2c.Operation{{}}, i2c.ErrOperation},
		{"read and write in one", 0x50, []hali2c.Operation{{Read: []byte{0}, Write: []byte{0}}}, i2c.ErrOperation},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := len(h.log)
			if err := c.Transaction(tc.addr, tc.ops); !errors.Is(err, tc.want) {
				t.Errorf("err = %v, want %v", err, tc.want)
			}
			if len(h.log) != before {
				t.Errorf("rejected transaction touched the bus: %q", h.transcript())
			}
		})
	}
}

func TestNACK(t *testing.T) {
	t.Run("absent device", func(t *testing.T) {
		h := newHW(testBase)
		c := newController(t, h)
		err := c.Transaction(0x2a, []hali2c.Operation{{Write: []byte{1, 2}}})
		if !errors.Is(err, i2c.ErrNACK) {
			t.Fatalf("err = %v, want ErrNACK", err)
		}
		if got, want := h.transcript(), "S 2a W P"; got != want {
			t.Errorf("bus = %q, want %q (stop after the refused address)", got, want)
		}
		if h.resets != 1 {
			t.Errorf("controller reset %d times, a NACK needs no reset", h.resets-1)
		}
	})
	t.Run("data byte", func(t *testing.T) {
		h := newHW(testBase)
		h.slaves[eepromAddr] = &eeprom24{data: eepromImage(16)}
		h.nakDataAfter = 1
		c := newController(t, h)
		err := c.Transaction(eepromAddr, []hali2c.Operation{{Write: []byte{0, 0, 9}}})
		if !errors.Is(err, i2c.ErrNACK) {
			t.Fatalf("err = %v, want ErrNACK", err)
		}
		if got, want := h.transcript(), "S 51 W tx 00 tx 00 P"; got != want {
			t.Errorf("bus = %q, want %q", got, want)
		}
	})
}

func TestTimeoutResetsController(t *testing.T) {
	h := newHW(testBase)
	h.slaves[eepromAddr] = &eeprom24{data: eepromImage(16)}
	c := newController(t, h)
	h.hang = true
	start := h.now

	err := c.Transaction(eepromAddr, []hali2c.Operation{{Read: make([]byte, 1)}})
	if !errors.Is(err, i2c.ErrTimeout) {
		t.Fatalf("err = %v, want ErrTimeout", err)
	}
	if h.resets != 2 {
		t.Errorf("function control cleared %d times, want 2 (init and recovery)", h.resets)
	}
	if elapsed := h.now.Sub(start); elapsed < 100*time.Millisecond {
		t.Errorf("gave up after %v, before the 100ms timeout", elapsed)
	}

	h.hang = false
	if err := c.Transaction(eepromAddr, []hali2c.Operation{{Read: make([]byte, 1)}}); err != nil {
		t.Errorf("controller unusable after timeout: %v", err)
	}
}

func TestArbitrationLost(t *testing.T) {
	h := newHW(testBase)
	h.slaves[eepromAddr] = &eeprom24{data: eepromImage(16)}
	c := newController(t, h)
	h.arbLost = true
	err := c.Transaction(eepromAddr, []hali2c.Operation{{Read: make([]byte, 1)}})
	if !errors.Is(err, i2c.ErrArbitrationLost) {
		t.Fatalf("err = %v, want ErrArbitrationLost", err)
	}
}

func TestStuckSDARecovery(t *testing.T) {
	img := eepromImage(16)
	h := newHW(testBase)
	h.slaves[eepromAddr] = &eeprom24{data: img}
	c := newController(t, h)
	h.sdaLow = 2

	got := make([]byte, 2)
	if err := hali2c.WriteRead(c, eepromAddr, []byte{0, 4}, got); err != nil {
		t.Fatalf("transaction on a recoverable bus: %v", err)
	}
	if h.recovers != 2 {
		t.Errorf("recover commands = %d, want 2", h.recovers)
	}
	if !bytes.Equal(got, img[4:6]) {
		t.Errorf("read %x, want %x", got, img[4:6])
	}
}

func TestUnrecoverableBus(t *testing.T) {
	t.Run("SDA never released", func(t *testing.T) {
		h := newHW(testBase)
		c := newController(t, h)
		h.sdaLow = 1 << 30
		err := c.Transaction(eepromAddr, []hali2c.Operation{{Read: make([]byte, 1)}})
		if !errors.Is(err, i2c.ErrBusStuck) {
			t.Fatalf("err = %v, want ErrBusStuck", err)
		}
		if h.recovers != 3 {
			t.Errorf("recover commands = %d, want 3 attempts", h.recovers)
		}
		if len(h.log) != 0 {
			t.Errorf("traffic on a stuck bus: %q", h.transcript())
		}
	})
	t.Run("SCL held low", func(t *testing.T) {
		h := newHW(testBase)
		c := newController(t, h)
		h.sclLow = true
		err := c.Transaction(eepromAddr, []hali2c.Operation{{Read: make([]byte, 1)}})
		if !errors.Is(err, i2c.ErrBusStuck) {
			t.Fatalf("err = %v, want ErrBusStuck", err)
		}
		if h.recovers != 0 {
			t.Errorf("recover clocked a bus whose SCL is low")
		}
	})
}

func TestBusyBusBecomesIdle(t *testing.T) {
	h := newHW(testBase)
	h.slaves[eepromAddr] = &eeprom24{data: eepromImage(16)}
	c := newController(t, h)
	h.busyReads = 50

	if err := c.Transaction(eepromAddr, []hali2c.Operation{{Read: make([]byte, 1)}}); err != nil {
		t.Fatal(err)
	}
	if h.resets != 1 {
		t.Error("a bus that went idle in time was reset")
	}
}

func TestConfig(t *testing.T) {
	good := func() i2c.Config {
		c := i2c.DefaultConfig()
		c.Bus = 3
		c.APBClockHz = 24750000
		return c
	}
	tests := []struct {
		name   string
		mutate func(*i2c.Config)
		ok     bool
	}{
		{"defaults plus required", func(*i2c.Config) {}, true},
		{"bus 1", func(c *i2c.Config) { c.Bus = 1 }, true},
		{"bus 14", func(c *i2c.Config) { c.Bus = 14 }, true},
		{"bus 0", func(c *i2c.Config) { c.Bus = 0 }, false},
		{"bus 15", func(c *i2c.Config) { c.Bus = 15 }, false},
		{"no APB clock", func(c *i2c.Config) { c.APBClockHz = 0 }, false},
		{"400 kHz", func(c *i2c.Config) { c.Frequency = 400000 }, true},
		{"faster than the APB clock", func(c *i2c.Config) { c.Frequency = 30000000 }, false},
		{"too slow to divide", func(c *i2c.Config) { c.Frequency = 1 }, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg := good()
			tc.mutate(&cfg)
			err := cfg.Normalize()
			if (err == nil) != tc.ok {
				t.Fatalf("Normalize() = %v, want ok=%v", err, tc.ok)
			}
			if err != nil && !errors.Is(err, i2c.ErrConfig) {
				t.Errorf("error %v does not wrap ErrConfig", err)
			}
		})
	}
}

func TestReadAtBeyondEOFThroughController(t *testing.T) {
	img := eepromImage(64)
	h := newHW(testBase)
	h.slaves[eepromAddr] = &eeprom24{data: img}
	c := newController(t, h)
	r, err := at24.New(at24.Config{Bus: c, Addr: eepromAddr, Size: len(img)})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	n, err := r.ReadAt(buf, 56)
	if n != 8 || !errors.Is(err, io.EOF) {
		t.Fatalf("ReadAt = %d, %v; want 8, EOF", n, err)
	}
}
