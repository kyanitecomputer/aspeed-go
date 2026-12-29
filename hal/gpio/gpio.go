// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package gpio drives the parallel GPIOs of the AST2500.
//
// The data register of a bank reads the levels of the pins, not what was
// written to it. A driver that changes one bit of the value it reads there
// copies the levels of the other pins into their output latches, and with that
// a pressed button into the pin that forwards it. The driver takes the latch
// from the data read registers instead, which return what was written.
//
// The serial GPIO controllers are not covered.
package gpio

import (
	"errors"
	"fmt"
	"sync"

	"src.kyanite.computer/embedded-go-hal/digital"

	"src.kyanite.computer/aspeed-go/reg"
)

// AST2500Base is the base address of the GPIO controller.
const AST2500Base uint32 = 0x1e780000

const (
	portPins = 8
	bankPins = 32
	// portNone is the first port the AST2500 does not have, after AC.
	portNone = 29
	portAB   = 27
	pinsAB   = 4
	letters  = 26

	// W0 to X7 are also the analog inputs.
	inputFirst Pin = 176
	inputLast  Pin = 191

	// regDataRead is GPIO0C0, the latch of the first bank.
	regDataRead = 0x0c0
)

// banks holds the data value, direction and reset tolerant registers of each 32
// pins (AST2500 datasheet v1.8, "GPIO Controller").
var banks = [...]struct{ data, dir, keep uint32 }{
	{0x000, 0x004, 0x01c}, // A to D
	{0x020, 0x024, 0x03c}, // E to H
	{0x070, 0x074, 0x0ac}, // I to L
	{0x078, 0x07c, 0x0fc}, // M to P
	{0x080, 0x084, 0x12c}, // Q to T
	{0x088, 0x08c, 0x15c}, // U to X
	{0x1e0, 0x1e4, 0x18c}, // Y to AB
	{0x1e8, 0x1ec, 0x1bc}, // AC
}

// Errors returned by the package.
var (
	// ErrPin reports a number that is not a pin of the AST2500.
	ErrPin = errors.New("gpio: no such pin")
	// ErrInputOnly reports an attempt to drive one of the pins W0 to X7.
	ErrInputOnly = errors.New("gpio: the pin is an input only")
	// ErrIgnored reports a register that did not take a change: the pin
	// belongs to another command source than the ARM.
	ErrIgnored = errors.New("gpio: the controller ignored the change")
)

// Pin is the number of a GPIO, counted as in Linux: A0 is 0, B0 is 8.
type Pin uint8

// String returns the port and bit of the pin, such as H0 or AC7.
func (p Pin) String() string {
	port, bit := int(p)/portPins, int(p)%portPins
	if port < letters {
		return fmt.Sprintf("%c%d", 'A'+port, bit)
	}
	return fmt.Sprintf("A%c%d", 'A'+port-letters, bit)
}

func (p Pin) valid() bool {
	port, bit := int(p)/portPins, int(p)%portPins
	return port < portNone && (port != portAB || bit < pinsAB)
}

// Config configures a [Controller].
type Config struct {
	// Base is the base address of the controller.
	Base uint32
	// Registers overrides register access, for tests and models.
	Registers reg.Registers
}

// DefaultConfig returns the configuration for the AST2500.
func DefaultConfig() Config { return Config{Base: AST2500Base} }

// Normalize fills defaults.
func (c *Config) Normalize() {
	if c.Base == 0 {
		c.Base = AST2500Base
	}
	if c.Registers == nil {
		c.Registers = reg.Memory{}
	}
}

// Controller is the parallel GPIO controller. It is safe for concurrent use,
// provided that there is only one for the hardware.
type Controller struct {
	cfg Config
	mu  sync.Mutex
}

// New returns the controller. It accesses no register.
func New(cfg Config) *Controller {
	cfg.Normalize()
	return &Controller{cfg: cfg}
}

// Line returns pin p. It changes nothing: a pin keeps its level and direction
// until a method of the line changes them.
func (c *Controller) Line(p Pin) (*Line, error) {
	if !p.valid() {
		return nil, fmt.Errorf("%w: %d", ErrPin, uint8(p))
	}
	bank := int(p) / bankPins
	return &Line{
		c:     c,
		pin:   p,
		data:  c.cfg.Base + banks[bank].data,
		dir:   c.cfg.Base + banks[bank].dir,
		keep:  c.cfg.Base + banks[bank].keep,
		latch: c.cfg.Base + regDataRead + uint32(4*bank),
		bit:   1 << (p % bankPins),
	}, nil
}

// Line is one pin. The pin has to be a GPIO in the system control unit; the
// line does not select that function.
type Line struct {
	c                      *Controller
	pin                    Pin
	data, dir, keep, latch uint32
	bit                    uint32
}

var (
	_ digital.InputPin          = (*Line)(nil)
	_ digital.StatefulOutputPin = (*Line)(nil)
)

// Pin returns the number of the line.
func (l *Line) Pin() Pin { return l.pin }

// IsHigh reports the level at the pin, whoever drives it. The error is always
// nil.
func (l *Line) IsHigh() (bool, error) { return l.has(l.data), nil }

// IsSetHigh reports the output latch, which the pin follows while it is an
// output. The error is always nil.
func (l *Line) IsSetHigh() (bool, error) { return l.has(l.latch), nil }

// IsOutput reports whether the pin is an output.
func (l *Line) IsOutput() bool { return l.has(l.dir) }

// SetHigh sets the latch. It does not turn an input into an output, see
// [Line.Drive].
func (l *Line) SetHigh() error { return l.set(true) }

// SetLow clears the latch. It does not turn an input into an output, see
// [Line.Drive].
func (l *Line) SetLow() error { return l.set(false) }

func (l *Line) set(high bool) error {
	if l.inputOnly() {
		return fmt.Errorf("%w: %s", ErrInputOnly, l.pin)
	}
	l.c.mu.Lock()
	defer l.c.mu.Unlock()
	return l.setLatch(high)
}

// Drive makes the pin an output of the given level. The latch comes first, so
// that the pin never shows the level of an earlier use: if the latch does not
// take the level, the direction stays as it is.
func (l *Line) Drive(high bool) error {
	if l.inputOnly() {
		return fmt.Errorf("%w: %s", ErrInputOnly, l.pin)
	}
	l.c.mu.Lock()
	defer l.c.mu.Unlock()
	if err := l.setLatch(high); err != nil {
		return err
	}
	return l.update(l.dir, l.dir, true)
}

// Release makes the pin an input. The latch stays as it is.
func (l *Line) Release() error {
	if l.inputOnly() {
		return nil
	}
	l.c.mu.Lock()
	defer l.c.mu.Unlock()
	return l.update(l.dir, l.dir, false)
}

// KeepOverReset says whether the pin keeps its level and direction when a
// watchdog resets the SoC. Without it the pin becomes an input then. A full-chip
// watchdog reset and SRST# take the setting itself back.
func (l *Line) KeepOverReset(keep bool) error {
	if l.inputOnly() {
		return fmt.Errorf("%w: %s", ErrInputOnly, l.pin)
	}
	l.c.mu.Lock()
	defer l.c.mu.Unlock()
	return l.update(l.keep, l.keep, keep)
}

func (l *Line) inputOnly() bool { return l.pin >= inputFirst && l.pin <= inputLast }

func (l *Line) setLatch(high bool) error { return l.update(l.latch, l.data, high) }

// update sets the bit of the line in the value of from and stores it in to.
// from then has to show the change.
func (l *Line) update(from, to uint32, on bool) error {
	r := l.c.cfg.Registers
	v := r.Read(from) &^ l.bit
	if on {
		v |= l.bit
	}
	r.Write(to, v)
	if l.has(from) != on {
		return fmt.Errorf("%w: %s", ErrIgnored, l.pin)
	}
	return nil
}

func (l *Line) has(addr uint32) bool { return l.c.cfg.Registers.Read(addr)&l.bit != 0 }
