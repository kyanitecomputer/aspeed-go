// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package frontpanel_test

import (
	"errors"
	"slices"
	"sync"
	"testing"

	"src.kyanite.computer/aspeed-go/hal/frontpanel"
	"src.kyanite.computer/aspeed-go/hal/gpio"
	"src.kyanite.computer/aspeed-go/hal/scu"
)

const (
	gpioBase = 0x1000
	scuBase  = 0x2000

	power gpio.Pin = 24 // D0
	reset gpio.Pin = 26 // D2
	nmi   gpio.Pin = 28 // D4

	d1, d3, d5, d7 = 1 << 25, 1 << 27, 1 << 29, 1 << 31
	hostPins       = d1 | d3 | d5

	pairs      = 0x700
	strap      = 1 << 21
	otherStrap = 0xf100d28a
)

// board models the pins of port D as the host sees them. A pin that nobody
// drives counts as pressed, which is the worst that a board can do. The offsets
// restate the datasheet on purpose.
type board struct {
	mu               sync.Mutex
	latch, dir, keep uint32
	panel            uint32 // levels of the buttons
	scu8c, scu70     uint32
	open             bool
	stuckGPIO        uint32 // pins that take no change
	stuckSCU         bool

	writes  int
	seen    []uint32 // what the host saw, each time that it changed
	exposed uint32   // pins that some watchdog reset would have pressed
}

func newBoard() *board {
	b := &board{panel: ^uint32(0), scu70: otherStrap | strap}
	b.seen = []uint32{b.host()}
	return b
}

func (b *board) host() uint32 { return b.levels(b.latch, b.dir) & (hostPins | d7) }

// afterReset is what the host sees once a watchdog has reset the SoC.
func (b *board) afterReset() uint32 {
	return b.levels(b.latch&b.keep, b.dir&b.keep) & hostPins
}

func (b *board) levels(latch, dir uint32) uint32 {
	v := latch & dir
	for i := range 4 {
		if b.scu8c>>(8+i)&1 != 0 || b.scu70&strap != 0 {
			in, out := uint32(1)<<(24+2*i), uint32(1)<<(25+2*i)
			v &^= out
			if b.panel&in != 0 {
				v |= out
			}
		}
	}
	return v
}

func (b *board) Read(addr uint32) uint32 {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch addr {
	case gpioBase + 0x000:
		const inputs = 0x55000000
		return b.host() | (b.latch&b.dir|b.panel&^b.dir)&inputs
	case gpioBase + 0x004:
		return b.dir
	case gpioBase + 0x01c:
		return b.keep
	case gpioBase + 0x0c0:
		return b.latch
	case scuBase:
		if b.open {
			return 1
		}
		return 0
	case scuBase + 0x70:
		return b.scu70
	case scuBase + 0x7c:
		return 0x04030303
	case scuBase + 0x8c:
		return b.scu8c
	}
	panic("read of an unknown register")
}

func (b *board) Write(addr, val uint32) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.writes++
	free := func(old uint32) uint32 { return old&b.stuckGPIO | val&^b.stuckGPIO }
	switch {
	case addr == gpioBase+0x000:
		b.latch = free(b.latch)
	case addr == gpioBase+0x004:
		b.dir = free(b.dir)
	case addr == gpioBase+0x01c:
		b.keep = val
	case addr == scuBase:
		b.open = val == 0x1688a8a8
	case addr < scuBase:
		panic("write of an unknown register")
	case !b.open || b.stuckSCU:
	case addr == scuBase+0x7c:
		b.scu70 &^= val
	case addr == scuBase+0x8c:
		b.scu8c = val
	default:
		panic("write of an unknown register")
	}
	if h := b.host(); h != b.seen[len(b.seen)-1] {
		b.seen = append(b.seen, h)
	}
	b.exposed |= hostPins &^ b.afterReset()
}

// saw returns what the host saw at the pins D1, D3 and D5 since the last call.
func (b *board) saw() []uint32 {
	var levels []uint32
	for _, v := range b.seen {
		levels = append(levels, v&hostPins)
	}
	b.seen = b.seen[len(b.seen)-1:]
	return slices.Compact(levels)
}

func newPanel(t *testing.T, b *board) *frontpanel.Panel {
	t.Helper()
	p, err := frontpanel.New(config(b))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func config(b *board) frontpanel.Config {
	return frontpanel.Config{
		GPIO:    gpio.New(gpio.Config{Base: gpioBase, Registers: b}),
		SCU:     scu.Unit{Base: scuBase, Registers: b},
		Buttons: []gpio.Pin{power, reset, nmi},
	}
}

func ok(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// quiet fails the test if the host saw a button, or would have after a reset.
func (b *board) quiet(t *testing.T, when string) {
	t.Helper()
	if s := b.saw(); !slices.Equal(s, []uint32{hostPins}) {
		t.Errorf("%s: the host saw %x", when, s)
	}
	if b.exposed != 0 {
		t.Errorf("%s: a reset could have pressed %#x", when, b.exposed)
	}
}

func TestNobodyPressesByAccident(t *testing.T) {
	b := newBoard()
	p := newPanel(t, b)
	b.quiet(t, "New")
	if b.scu70 != otherStrap || b.scu8c != pairs || b.open {
		t.Errorf("SCU70 = %#x, SCU8C = %#x, open = %v", b.scu70, b.scu8c, b.open)
	}
	ok(t, p.TakeOver())
	b.quiet(t, "TakeOver")
	if b.scu8c != 0 || !p.TakenOver() {
		t.Errorf("SCU8C = %#x, taken over = %v", b.scu8c, p.TakenOver())
	}
	n := b.writes
	ok(t, p.TakeOver())
	if b.writes != n {
		t.Error("taking over again writes")
	}
	// The next program after a reset in this state.
	b.latch, b.dir = b.latch&b.keep, b.dir&b.keep
	p = newPanel(t, b)
	b.quiet(t, "New after a reset")
	ok(t, p.TakeOver())
	ok(t, p.PassOn())
	b.quiet(t, "PassOn")
	if b.scu8c != pairs || b.keep != 0 || p.TakenOver() {
		t.Errorf("SCU8C = %#x, keep = %#x, taken over = %v", b.scu8c, b.keep, p.TakenOver())
	}
}

func TestThePanelReachesTheHost(t *testing.T) {
	b := newBoard()
	p := newPanel(t, b)
	b.panel &^= 1 << power
	if b.host()&hostPins != d3|d5 {
		t.Errorf("passed on: the host sees %#x", b.host())
	}
	if held, err := p.Held(power); err != nil || !held {
		t.Errorf("Held = %v, %v", held, err)
	}
	if err := p.TakeOver(); !errors.Is(err, frontpanel.ErrHeld) || b.scu8c != pairs {
		t.Errorf("TakeOver with a finger on the button: %v, SCU8C = %#x", err, b.scu8c)
	}
	b.panel |= 1 << power
	ok(t, p.TakeOver())
	b.panel &^= 1 << power
	if b.host()&hostPins != hostPins {
		t.Errorf("taken over: the host sees %#x", b.host())
	}
	if held, err := p.Held(power); err != nil || !held {
		t.Errorf("taken over: Held = %v, %v", held, err)
	}
	// The finger does it from here on.
	ok(t, p.PassOn())
	if b.host()&hostPins != d3|d5 {
		t.Errorf("passed on again: the host sees %#x", b.host())
	}
}

func TestPress(t *testing.T) {
	for _, taken := range []bool{false, true} {
		b := newBoard()
		p := newPanel(t, b)
		if taken {
			ok(t, p.TakeOver())
		}
		for pin, others := range map[gpio.Pin]uint32{power: d3 | d5, reset: d1 | d5, nmi: d1 | d3} {
			b.saw()
			b.exposed = 0
			ok(t, p.Press(pin))
			ok(t, p.Press(pin))
			if b.keep&hostPins&^others != 0 {
				t.Errorf("taken %v: %s stays pressed over a reset", taken, pin)
			}
			// The other buttons go on as before.
			if b.exposed&others != 0 {
				t.Errorf("taken %v: a reset while %s is pressed could press %#x", taken, pin, b.exposed)
			}
			ok(t, p.Release(pin))
			ok(t, p.Release(pin))
			if s := b.saw(); !slices.Equal(s, []uint32{hostPins, others, hostPins}) {
				t.Errorf("taken %v: for %s the host saw %x", taken, pin, s)
			}
			if b.afterReset() != hostPins || (b.scu8c == 0) != taken {
				t.Errorf("taken %v: after %s SCU8C = %#x, keep = %#x", taken, pin, b.scu8c, b.keep)
			}
		}
	}
}

func TestPressWithAFingerOnTheButton(t *testing.T) {
	b := newBoard()
	p := newPanel(t, b)
	b.panel &^= 1 << power
	n := b.writes
	if err := p.Press(power); !errors.Is(err, frontpanel.ErrHeld) || b.writes != n {
		t.Errorf("Press = %v with %d writes", err, b.writes-n)
	}
	ok(t, p.Press(reset))
	ok(t, p.Release(reset))
	b.panel |= 1 << power
	ok(t, p.TakeOver())
	b.panel &^= 1 << power
	ok(t, p.Press(power)) // On behalf of the finger.
	ok(t, p.Release(power))
}

// TestStateChangesDuringAPress must not cut the press short.
func TestStateChangesDuringAPress(t *testing.T) {
	b := newBoard()
	p := newPanel(t, b)
	ok(t, p.Press(power))
	if err := p.TakeOver(); !errors.Is(err, frontpanel.ErrHeld) {
		t.Errorf("TakeOver during a press = %v", err)
	}
	ok(t, p.Release(power))
	ok(t, p.TakeOver())
	ok(t, p.Press(power))
	b.saw()
	ok(t, p.PassOn())
	if s := b.saw(); !slices.Equal(s, []uint32{d3 | d5}) || b.scu8c != 0x600 {
		t.Errorf("PassOn during a press: the host saw %x, SCU8C = %#x", s, b.scu8c)
	}
	ok(t, p.Release(power))
	if b.scu8c != pairs || b.host()&hostPins != hostPins {
		t.Errorf("after the release: SCU8C = %#x, the host sees %#x", b.scu8c, b.host())
	}
}

func TestAbandon(t *testing.T) {
	b := newBoard()
	cfg := config(b)
	p, err := frontpanel.New(cfg)
	ok(t, err)
	ok(t, p.TakeOver())
	ok(t, p.Press(power))
	// Whoever crashed may have had the lock.
	cfg.SCU.Unlocked(func(scu.Writer) {
		if n := testing.AllocsPerRun(1, p.Abandon); n != 0 {
			t.Errorf("%v allocations", n)
		}
	})
	if b.host()&hostPins != hostPins || b.afterReset() != hostPins || b.scu8c != pairs || b.open {
		t.Errorf("the host sees %#x, SCU8C = %#x, open = %v", b.host(), b.scu8c, b.open)
	}
}

// TestPanelPinWasAnOutput has an earlier program that drove the pin of a button.
func TestPanelPinWasAnOutput(t *testing.T) {
	b := newBoard()
	b.latch, b.dir = 1<<power, 1<<power
	p := newPanel(t, b)
	b.quiet(t, "New")
	b.panel &^= 1 << power
	if held, err := p.Held(power); err != nil || !held {
		t.Errorf("Held = %v, %v", held, err)
	}
}

func TestBrokenRegisters(t *testing.T) {
	b := newBoard()
	b.stuckGPIO = d3
	if _, err := frontpanel.New(config(b)); !errors.Is(err, gpio.ErrIgnored) || b.scu70&strap == 0 {
		t.Errorf("a pin that cannot be driven: %v, SCU70 = %#x", err, b.scu70)
	}
	b = newBoard()
	b.stuckSCU = true
	if _, err := frontpanel.New(config(b)); !errors.Is(err, frontpanel.ErrIgnored) || b.host()&hostPins != hostPins {
		t.Errorf("a locked SCU: %v, the host sees %#x", err, b.host())
	}

	b = newBoard()
	p := newPanel(t, b)
	b.stuckSCU = true
	if err := p.TakeOver(); !errors.Is(err, frontpanel.ErrIgnored) || p.TakenOver() {
		t.Errorf("TakeOver = %v", err)
	}
	if err := p.Press(power); !errors.Is(err, frontpanel.ErrIgnored) {
		t.Errorf("Press = %v", err)
	}
	b.quiet(t, "a SCU that takes nothing")

	// A pair that cannot be connected again stays released over a reset.
	b = newBoard()
	p = newPanel(t, b)
	ok(t, p.Press(power))
	b.stuckSCU = true
	if err := p.Release(power); !errors.Is(err, frontpanel.ErrIgnored) || b.host()&hostPins != hostPins || b.afterReset() != hostPins {
		t.Errorf("Release = %v, the host sees %#x, after a reset %#x", err, b.host(), b.afterReset())
	}
	b.stuckSCU = false
	ok(t, p.Release(power))
	if b.keep != 0 || b.scu8c != pairs {
		t.Errorf("after another release: keep = %#x, SCU8C = %#x", b.keep, b.scu8c)
	}

	// A pin that stays low while its pair is cut is let go of by the pair.
	b = newBoard()
	p = newPanel(t, b)
	ok(t, p.TakeOver())
	ok(t, p.Press(power))
	b.stuckGPIO = d1
	if err := p.Release(power); !errors.Is(err, gpio.ErrIgnored) || b.host()&hostPins != hostPins {
		t.Errorf("Release = %v, the host sees %#x", err, b.host())
	}
	b.stuckGPIO = 0
	ok(t, p.Release(power))
	if b.scu8c != 0 || b.host()&hostPins != hostPins || b.afterReset() != hostPins {
		t.Errorf("after another release: SCU8C = %#x, the host sees %#x", b.scu8c, b.host())
	}
}

func TestConfig(t *testing.T) {
	c := gpio.New(gpio.Config{Base: gpioBase, Registers: newBoard()})
	for name, cfg := range map[string]frontpanel.Config{
		"no controller":    {Buttons: []gpio.Pin{power}},
		"no buttons":       {GPIO: c},
		"side of the host": {GPIO: c, Buttons: []gpio.Pin{25}},
		"port C":           {GPIO: c, Buttons: []gpio.Pin{22}},
		"port F":           {GPIO: c, Buttons: []gpio.Pin{40}},
		"twice":            {GPIO: c, Buttons: []gpio.Pin{power, power}},
	} {
		if _, err := frontpanel.New(cfg); !errors.Is(err, frontpanel.ErrConfig) {
			t.Errorf("%s: %v", name, err)
		}
	}
	p := newPanel(t, newBoard())
	_, held := p.Held(30)
	for name, err := range map[string]error{"Held": held, "Press": p.Press(30), "Release": p.Release(25)} {
		if !errors.Is(err, frontpanel.ErrButton) {
			t.Errorf("%s of another pin: %v", name, err)
		}
	}
}

func TestConcurrent(t *testing.T) {
	b := newBoard()
	p := newPanel(t, b)
	var wg sync.WaitGroup
	for _, pin := range []gpio.Pin{power, reset, nmi} {
		wg.Go(func() {
			for range 100 {
				if err := errors.Join(p.Press(pin), p.Release(pin)); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Go(func() {
		for range 100 {
			if err := p.TakeOver(); err != nil && !errors.Is(err, frontpanel.ErrHeld) {
				t.Error(err)
			}
			if err := p.PassOn(); err != nil {
				t.Error(err)
			}
		}
	})
	wg.Wait()
	if b.scu8c != pairs || b.host()&hostPins != hostPins || b.keep != 0 {
		t.Errorf("SCU8C = %#x, the host sees %#x, keep = %#x", b.scu8c, b.host(), b.keep)
	}
}
