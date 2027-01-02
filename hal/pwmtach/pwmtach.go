// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package pwmtach measures the speed of fans with the PWM and fan tachometer
// controller of the AST2500, and drives them.
//
// An output is released at first: its pin is no PWM output and floats, which a
// fan takes as full speed. [Outputs.SetDuty] takes the pin and
// [Outputs.Release] lets go of it again. A pin that is a PWM output while the
// controller does not run stops its fan, so the pin is always the last thing to
// be taken and the first to be let go of. As a GPIO it has to be an input, which
// it is after a reset, or it does not float once it is let go of.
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
	// NumOutputs is the number of PWM outputs.
	NumOutputs = 8
)

// Registers (AST2500 datasheet v1.8, "PWM & Fan Tacho Controller"). Outputs
// and inputs use one of three sets of clocks, here always type M.
const (
	regControl  = 0x00 // PTCR00 general control
	regClock    = 0x04 // PTCR04 clock control
	regDuty     = 0x08 // PTCR08 duty of the outputs 0 and 1, 2 and 3 after it
	regTypeM0   = 0x10 // PTCR10 type M control 0
	regTypeM1   = 0x14 // PTCR14 type M control 1
	regSource   = 0x20 // PTCR20 PWM output of each tach, for its type
	regTrigger  = 0x28 // PTCR28 trigger
	regResult   = 0x2c // PTCR2C result
	regIntr     = 0x30 // PTCR30 interrupt control
	regControlE = 0x40 // PTCR40 general control extension
	regDutyE    = 0x48 // PTCR48 duty of the outputs 4 and 5, 6 and 7 after it
	regSourceE  = 0x60 // PTCR60 PWM output of each tach, bit 2

	ctrlClock = 1 << 0
	ctrlTachs = 16
	ctrlPorts = 8 // in both control registers, four outputs each
	tachMask  = 0xffff << ctrlTachs

	// A PWM period of 256 clocks of 6 MHz, 23.4 kHz.
	clockValue = 0x0000ff11
	pwmPeriod  = 256
	// The edges of an output in its half of a duty register. It rises at 0,
	// and equal edges keep it high.
	dutyFall = 8
	dutyBits = 16
	dutyMask = 1<<dutyBits - 1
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
	percent          = 100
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
	// ErrOutput reports an output that does not exist or is not enabled.
	ErrOutput = errors.New("pwmtach: no such output")
	// ErrDuty reports a duty below the lowest one, or above 100 %.
	ErrDuty = errors.New("pwmtach: duty out of range")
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
	// Outputs has a bit for each PWM output that may be driven. The default
	// is none.
	Outputs uint8
	// MinDuty is the lowest duty of an output in percent. It is required to
	// drive any.
	MinDuty int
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
	if c.Outputs != 0 && (c.MinDuty < 1 || c.MinDuty > percent) {
		return fmt.Errorf("%w: lowest duty %d", ErrConfig, c.MinDuty)
	}
	return nil
}

// Controller is a running controller. It is safe for concurrent use.
type Controller struct {
	cfg Config
	mu  sync.Mutex // guards the trigger of the tachometers
	out sync.Mutex // guards the outputs, which do not wait for a measurement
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

// Outputs are the PWM outputs that the config of a controller names.
type Outputs struct{ c *Controller }

// Drive returns the outputs of c. It is a function and the outputs have a type of
// their own so that a program that does not call it has no code that takes a pin:
// the linker may keep all methods of a type.
func Drive(c *Controller) *Outputs { return &Outputs{c: c} }

// SetDuty drives output n with a duty in percent, rounded up to the next of 256
// steps. The first one after a release takes the pin, once the controller has
// shown that it kept the duty. If it has not, the pin is released.
func (o *Outputs) SetDuty(n, duty int) error {
	c := o.c
	if !c.drives(n) {
		return fmt.Errorf("%w: %d", ErrOutput, n)
	}
	if duty < c.cfg.MinDuty || duty > percent {
		return fmt.Errorf("%w: %d %%", ErrDuty, duty)
	}
	c.out.Lock()
	defer c.out.Unlock()
	fall := uint32(duty*pwmPeriod+percent-1) / percent % pwmPeriod
	dutyReg, shift := dutyOf(n)
	dutyWord := c.read(dutyReg)&^(dutyMask<<shift) | fall<<dutyFall<<shift
	c.write(dutyReg, dutyWord)
	ctrlReg, port := portOf(n)
	c.write(ctrlReg, c.read(ctrlReg)|port)
	if err := c.check(); err != nil {
		return errors.Join(err, o.Release(n))
	}
	if d, v := c.read(dutyReg), c.read(ctrlReg); d != dutyWord || v&port == 0 {
		err := fmt.Errorf("%w: output %d has duty %#08x and control %#08x", ErrDead, n, d, v)
		return errors.Join(err, o.Release(n))
	}
	if pin := uint32(1) << n; c.cfg.SCU.Read(scuPWMPins)&pin == 0 {
		c.cfg.SCU.Update(scuPWMPins, 0, pin)
		if c.cfg.SCU.Read(scuPWMPins)&pin == 0 {
			return fmt.Errorf("%w: the pin of output %d cannot be taken", ErrDead, n)
		}
	}
	return nil
}

// Release lets go of the pin of output n, so that its fan runs at full speed. The
// output itself stays on, as its pin could still be taken if this fails.
func (o *Outputs) Release(n int) error {
	c := o.c
	if !c.drives(n) {
		return fmt.Errorf("%w: %d", ErrOutput, n)
	}
	pin := uint32(1) << n
	c.cfg.SCU.Update(scuPWMPins, pin, 0)
	if c.cfg.SCU.Read(scuPWMPins)&pin != 0 {
		return fmt.Errorf("%w: the pin of output %d cannot be released", ErrDead, n)
	}
	return nil
}

// Abandon lets go of the pins of all outputs before a reset, whatever state the
// program is in. It takes no lock and does not allocate.
func (o *Outputs) Abandon() {
	c := o.c
	if c.cfg.Outputs != 0 {
		c.cfg.SCU.UpdateInCrash(scuPWMPins, uint32(c.cfg.Outputs), 0)
	}
}

// Duty returns the duty of output n in percent, rounded down, and whether the pin
// is taken. Without the pin, the fan runs at full speed whatever the duty.
func (o *Outputs) Duty(n int) (duty int, driven bool) {
	c := o.c
	if !c.drives(n) {
		return percent, false
	}
	dutyReg, shift := dutyOf(n)
	fall := (c.read(dutyReg) >> (shift + dutyFall)) % pwmPeriod
	if fall == 0 {
		fall = pwmPeriod
	}
	return int(fall) * percent / pwmPeriod, c.cfg.SCU.Read(scuPWMPins)>>n&1 != 0
}

func (c *Controller) drives(n int) bool {
	return n >= 0 && n < NumOutputs && c.cfg.Outputs>>n&1 != 0
}

// dutyOf returns where the edges of output n are.
func dutyOf(n int) (off uint32, shift int) {
	off = regDuty
	if n >= NumOutputs/2 {
		off, n = regDutyE, n-NumOutputs/2
	}
	return off + uint32(n/2)*4, n % 2 * dutyBits
}

// portOf returns the bit that switches output n on.
func portOf(n int) (off, bit uint32) {
	off = regControl
	if n >= NumOutputs/2 {
		off, n = regControlE, n-NumOutputs/2
	}
	return off, 1 << (ctrlPorts + n)
}
