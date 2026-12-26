// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package pwmtach measures the speed of fans with the PWM and fan tachometer
// controller of the AST2500. It drives no fan: every PWM output is off, and
// its pin stays what it is.
package pwmtach

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"src.kyanite.computer/aspeed-go/hal/scu"
	"src.kyanite.computer/aspeed-go/reg"
)

const (
	// AST2500Base is the base address of the controller.
	AST2500Base uint32 = 0x1e786000
	// NumTachs is the number of tachometer inputs.
	NumTachs = 16
)

// Registers (AST2500 datasheet v1.8, "PWM & Fan Tacho Controller"). Outputs
// and inputs use one of three sets of clocks, here always type M.
const (
	regControl  = 0x00 // PTCR00 general control
	regClock    = 0x04 // PTCR04 clock control
	regTypeM0   = 0x10 // PTCR10 type M control 0
	regTypeM1   = 0x14 // PTCR14 type M control 1
	regSource   = 0x20 // PTCR20 PWM output of each tach, for its type
	regTrigger  = 0x28 // PTCR28 trigger
	regResult   = 0x2c // PTCR2C result
	regIntr     = 0x30 // PTCR30 interrupt control
	regControlE = 0x40 // PTCR40 general control extension
	regSourceE  = 0x60 // PTCR60 PWM output of each tach, bit 2

	ctrlClock = 1 << 0
	ctrlTachs = 16
	tachMask  = 0xffff << ctrlTachs

	// A PWM period of 256 clocks of 6 MHz, 23.4 kHz.
	clockValue = 0x0000ff11
	// Falling edges, counted with 6 MHz, in a window of 4096 PWM clocks.
	typeM0Value = 0x10000001
	typeM1Value = 0x10000000

	resultDone = 1 << 31
	resultMask = 0xfffff

	// The counter runs at a quarter of the 24 MHz crystal.
	countHz = 24000000 / 4

	scuResetPWM    = 1 << 9
	scuPWMPins     = 0x88 // SCU88[7:0] PWM function of the pins N0 to N7
	scuPWMPinsMask = 0xff

	secondsPerMinute = 60
)

const (
	defaultPulses = 2
	// One window takes 0.7 s by the formula that Linux has for this block.
	defaultTimeout = 2 * time.Second
	defaultPoll    = time.Millisecond
)

// Errors returned by the package.
var (
	// ErrTach reports an input that does not exist or is not enabled.
	ErrTach = errors.New("pwmtach: no such tachometer")
	// ErrConfig reports an unusable [Config].
	ErrConfig = errors.New("pwmtach: invalid config")
	// ErrDead reports a controller that does not keep its settings: it is in
	// reset, or somebody else changed them.
	ErrDead = errors.New("pwmtach: the controller is not running")
	// ErrPWMPins reports pins that are PWM outputs already. The driver would
	// switch the outputs off and stop the fans on them.
	ErrPWMPins = errors.New("pwmtach: PWM pins are in use")
)

// Config configures a [Controller].
type Config struct {
	// Base is the base address of the controller.
	Base uint32
	// Tachs has a bit for each input to enable. It has no default.
	Tachs uint16
	// PulsesPerTurn is what a fan gives in one turn, 2 for nearly all.
	PulsesPerTurn uint32
	// Timeout bounds one measurement. A fan without a pulse in that time
	// stands still.
	Timeout time.Duration
	// SCU releases the reset of the controller.
	SCU scu.Unit
	// Registers overrides register access, for tests and models.
	Registers reg.Registers
}

// DefaultConfig returns the configuration for the AST2500. Tachs has to be
// set.
func DefaultConfig() Config {
	return Config{Base: AST2500Base, PulsesPerTurn: defaultPulses, Timeout: defaultTimeout}
}

// Normalize fills defaults and reports whether the configuration is usable.
func (c *Config) Normalize() error {
	if c.Base == 0 {
		c.Base = AST2500Base
	}
	if c.PulsesPerTurn == 0 {
		c.PulsesPerTurn = defaultPulses
	}
	if c.Timeout <= 0 {
		c.Timeout = defaultTimeout
	}
	if c.Registers == nil {
		c.Registers = reg.Memory{}
	}
	if c.Tachs == 0 {
		return fmt.Errorf("%w: no tachometers", ErrConfig)
	}
	return nil
}

// Controller is a running controller. It is safe for concurrent use.
type Controller struct {
	cfg Config
	mu  sync.Mutex
}

// New starts the clocks and the tachometer inputs.
func New(cfg Config) (*Controller, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	if pins := cfg.SCU.Read(scuPWMPins) & scuPWMPinsMask; pins != 0 {
		return nil, fmt.Errorf("%w: %#02x", ErrPWMPins, pins)
	}
	c := &Controller{cfg: cfg}
	cfg.SCU.ReleaseReset(scuResetPWM)
	c.write(regControlE, 0)
	c.write(regClock, clockValue)
	c.write(regTypeM0, typeM0Value)
	c.write(regTypeM1, typeM1Value)
	c.write(regSource, 0)
	c.write(regSourceE, 0)
	c.write(regTrigger, 0)
	c.write(regIntr, 0)
	c.write(regControl, c.control())
	if err := c.check(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Controller) control() uint32 { return uint32(c.cfg.Tachs)<<ctrlTachs | ctrlClock }

// check returns an error if the controller cannot measure. Without it, a dead
// one looks like a fan that stands still.
func (c *Controller) check() error {
	if c.cfg.SCU.Read(scu.Reset)&scuResetPWM != 0 {
		return fmt.Errorf("%w: held in reset", ErrDead)
	}
	if v := c.read(regControl); v&(tachMask|ctrlClock) != c.control() {
		return fmt.Errorf("%w: PTCR00 is %#08x", ErrDead, v)
	}
	return nil
}

// RPM measures the speed at input n, from 0, and returns 0 for a fan that
// stands still. That takes the whole timeout to find out, and other callers
// wait meanwhile: the controller measures one input at a time.
func (c *Controller) RPM(n int) (uint32, error) {
	if n < 0 || n >= NumTachs || c.cfg.Tachs>>n&1 == 0 {
		return 0, fmt.Errorf("%w: %d", ErrTach, n)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.write(regTrigger, 0)
	c.write(regTrigger, 1<<n)
	for deadline := time.Now().Add(c.cfg.Timeout); ; time.Sleep(defaultPoll) {
		if v := c.read(regResult); v&resultDone != 0 {
			if err := c.check(); err != nil {
				return 0, err
			}
			return c.rpm(v & resultMask), nil
		}
		if !time.Now().Before(deadline) {
			return 0, c.check()
		}
	}
}

// rpm converts the counts between two pulses. A full counter ran over.
func (c *Controller) rpm(count uint32) uint32 {
	if count == 0 || count == resultMask {
		return 0
	}
	return uint32(countHz * secondsPerMinute / (uint64(count) * uint64(c.cfg.PulsesPerTurn)))
}

func (c *Controller) read(off uint32) uint32 { return c.cfg.Registers.Read(c.cfg.Base + off) }

func (c *Controller) write(off, val uint32) { c.cfg.Registers.Write(c.cfg.Base+off, val) }
