// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package uart

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"src.kyanite.computer/aspeed-go/hal/scu"
)

const (
	uart4   = 0x1e78f000
	scuBase = scu.AST2500Base
)

// chip is UART4 and the system control unit.
type chip struct {
	mu      sync.Mutex
	scu     map[uint32]uint32
	regs    [6]uint32
	divisor [2]uint32
	rx      []uint32 // characters, with the status they have in the upper half
	overrun bool
	stuck   bool

	sent   []byte
	fifo   int // what is not out yet
	filled time.Time
	tooFar bool // more was written than fits
	strays []uint32
}

func newChip() *chip { return &chip{scu: map[uint32]uint32{scuMisc: miscDiv13}} }

func (c *chip) Read(addr uint32) uint32 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if off := addr - scuBase; off < 0x1000 {
		return c.scu[off]
	}
	switch addr - uart4 {
	case rbrThr:
		if len(c.rx) == 0 {
			return 0xee
		}
		b := c.rx[0]
		c.rx = c.rx[1:]
		return b & 0xff
	case lsr:
		s := uint32(0)
		if len(c.rx) != 0 {
			s |= lsrDR | c.rx[0]>>16
		}
		if c.overrun {
			s |= lsrOE
		}
		c.overrun = false
		if !c.stuck && time.Since(c.filled) >= time.Duration(c.fifo)*10*time.Second/115200 {
			s |= lsrTHRE
			c.fifo = 0
		}
		return s
	}
	return 0
}

func (c *chip) Write(addr, val uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if off := addr - scuBase; off < 0x1000 {
		c.scu[off] = val
		return
	}
	off := addr - uart4
	latch := c.regs[lcr/4]&lcrDLAB != 0
	switch {
	case off > lsr:
		c.strays = append(c.strays, addr)
	case latch && off <= ier:
		c.divisor[off/4] = val
	case off == rbrThr:
		c.sent = append(c.sent, byte(val))
		c.fifo++
		c.filled = time.Now()
		c.tooFar = c.tooFar || c.fifo > fifoSize
	default:
		c.regs[off/4] = val
	}
}

func (c *chip) arrive(s string, status uint32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range []byte(s) {
		if len(c.rx) == fifoSize {
			c.overrun = true
			return
		}
		c.rx = append(c.rx, uint32(b)|status<<16)
	}
}

// chunk is a call of Received.
type chunk struct {
	data string
	lost bool
}

func open(t *testing.T, c *chip) (*Port, *[]chunk) {
	t.Helper()
	var got []chunk
	p, err := Open(PortConfig{
		Number: 4, SCU: scu.Unit{Registers: c}, Registers: c,
		Received: func(b []byte, lost bool) { got = append(got, chunk{string(b), lost}) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return p, &got
}

func TestOpen(t *testing.T) {
	for _, tt := range []struct {
		name     string
		misc     uint32
		divisor  uint32
		stop, c2 uint32
	}{
		{"as fstart leaves it", miscDiv13, 1, 0, 0},
		{"undivided, stopped and fast", 0, 13, 1<<26 | 1<<25, 0xf << 24},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newChip()
			c.scu[scuMisc], c.scu[scuStop], c.scu[scuMisc2] = tt.misc, tt.stop, tt.c2
			c.overrun = true
			p, got := open(t, c)
			if c.divisor != [2]uint32{tt.divisor, 0} {
				t.Errorf("divisor %v, want %d", c.divisor, tt.divisor)
			}
			if c.regs[lcr/4] != 3 || c.regs[iirFcr/4] != 0x47 || c.regs[ier/4] != 1 || c.strays != nil {
				t.Errorf("registers %#x, writes to %#x", c.regs, c.strays)
			}
			if c.scu[scuStop] != tt.stop&^(1<<26) || c.scu[scuMisc2] != tt.c2&^(1<<27) {
				t.Errorf("SCU0C=%#x SCU4C=%#x: only UART4 may change", c.scu[scuStop], c.scu[scuMisc2])
			}
			if p.Interrupt(); len(*got) != 0 {
				t.Errorf("an overrun from before: %v", *got)
			}
		})
	}
}

func TestReceive(t *testing.T) {
	c := newChip()
	p, got := open(t, c)
	c.arrive("hello", 0)
	p.Interrupt()
	p.Interrupt()
	c.arrive(strings.Repeat("x", 20), 0)
	p.Interrupt()
	c.arrive("\x00", lsrBI)
	p.Interrupt()
	c.arrive("\x00", 0)
	p.Interrupt()
	want := []chunk{{"hello", false}, {strings.Repeat("x", 16), true}, {"\x00", false}}
	if !slices.Equal(*got, want) {
		t.Errorf("received %+v, want %+v", *got, want)
	}
}

// TestSendKeepsOverrun: the transmitter reads the same status as the receiver.
func TestSendKeepsOverrun(t *testing.T) {
	c := newChip()
	p, got := open(t, c)
	c.arrive(strings.Repeat("x", 17), 0)
	if _, err := p.Write([]byte("y")); err != nil {
		t.Fatal(err)
	}
	p.Interrupt()
	if len(*got) != 1 || !(*got)[0].lost {
		t.Errorf("received %+v, and no loss", *got)
	}
}

func TestStuckStatus(t *testing.T) {
	c := newChip()
	p, got := open(t, c)
	c.rx = make([]uint32, 10*maxDrain)
	p.Interrupt()
	if len(*got) != 1 || len((*got)[0].data) != maxDrain {
		t.Errorf("one interrupt read %d chunks", len(*got))
	}
}

func TestSend(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := newChip()
		p, _ := open(t, c)
		text := bytes.Repeat([]byte("0123456789"), 10)
		start := time.Now()
		if n, err := p.Write(text); n != len(text) || err != nil {
			t.Errorf("Write = %d, %v", n, err)
		}
		if !bytes.Equal(c.sent, text) || c.tooFar {
			t.Errorf("sent %q, overfilled: %v", c.sent, c.tooFar)
		}
		if d := time.Since(start); d > 20*time.Millisecond {
			t.Errorf("100 bytes took %v", d)
		}
		c.stuck = true
		if n, err := p.Write(text); n != 0 || !errors.Is(err, ErrTimeout) {
			t.Errorf("a stuck transmitter: %d, %v", n, err)
		}
	})
}

func TestConfig(t *testing.T) {
	received := func([]byte, bool) {}
	for _, cfg := range []PortConfig{{Number: 4}, {Received: received}, {Number: 5, Received: received}} {
		if _, err := Open(cfg); !errors.Is(err, ErrConfig) {
			t.Errorf("UART%d: %v", cfg.Number, err)
		}
	}
}
