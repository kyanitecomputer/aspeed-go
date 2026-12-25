// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package adc reads the analog inputs of the AST2500.
//
// The engine scans its channels on its own, a read returns the last value of
// one. Each engine has an offset of a few steps, which it measures against
// half its reference when the driver starts, and which every read corrects.
// The driver changes the function of no pin.
package adc

import (
	"errors"
	"fmt"
	"time"

	haladc "src.kyanite.computer/embedded-go-hal/adc"

	"src.kyanite.computer/aspeed-go/hal/scu"
	"src.kyanite.computer/aspeed-go/reg"
)

const (
	// AST2500Base is the base address of the ADC.
	AST2500Base uint32 = 0x1e6e9000
	// NumChannels is the number of inputs of the AST2500.
	NumChannels = 16
	// Bits is the resolution.
	Bits = 10
	// ReferenceMillivolts is the input voltage of the full scale.
	ReferenceMillivolts = 1800
)

// Registers (AST2500 datasheet v1.8, "ADC").
const (
	regControl    = 0x00 // ADC00 engine control
	regInterrupt  = 0x04 // ADC04 interrupt enable and status
	regClock      = 0x0c // ADC0C clock divisor, [31:17] pre-divisor
	regData       = 0x10 // ADC10 channels 0 and 1, two per register
	regCompensate = 0xc4 // ADCC4[25:16] reading at half the reference

	ctrlNormal     = 0xf // engine enable and normal mode
	ctrlCompensate = 1 << 5
	ctrlReady      = 1 << 8
	ctrlChannels   = 16

	scuResetADC = 1 << 23

	fullScale  = 1<<Bits - 1
	halfScale  = 1 << (Bits - 1)
	clockMax   = 1 << 10
	scanClocks = 12 // for each channel

	// maxOffset is far more than the converter is off by.
	maxOffset = 32
)

const (
	defaultClockHz = 800000
	maxClockHz     = 6000000 // the datasheet recommends less
	defaultTimeout = 100 * time.Millisecond
	defaultPoll    = time.Millisecond
)

// Errors returned by the package.
var (
	// ErrChannel reports a channel that does not exist or is not enabled.
	ErrChannel = errors.New("adc: no such channel")
	// ErrConfig reports an unusable [Config].
	ErrConfig = errors.New("adc: invalid config")
	// ErrCalibration reports an offset that no working engine has.
	ErrCalibration = errors.New("adc: implausible calibration")
	// ErrTimeout reports an engine that did not start or calibrate in time.
	ErrTimeout = errors.New("adc: timeout")
)

// Config configures an [Engine].
type Config struct {
	// Base is the base address of the engine.
	Base uint32
	// Channels has a bit for each channel to scan. It has no default.
	Channels uint16
	// ClockHz is the ADC clock, which the engine does not exceed. One
	// channel takes 12 clocks.
	ClockHz uint32
	// Timeout bounds the start and the calibration, each.
	Timeout time.Duration
	// SCU releases the reset of the engine and gives its input clock.
	SCU scu.Unit
	// Registers overrides register access, for tests and models.
	Registers reg.Registers
}

// DefaultConfig returns the configuration for the AST2500. Channels has to be
// set.
func DefaultConfig() Config {
	return Config{Base: AST2500Base, ClockHz: defaultClockHz, Timeout: defaultTimeout}
}

// Normalize fills defaults and reports whether the configuration is usable.
func (c *Config) Normalize() error {
	if c.Base == 0 {
		c.Base = AST2500Base
	}
	if c.ClockHz == 0 {
		c.ClockHz = defaultClockHz
	}
	if c.Timeout <= 0 {
		c.Timeout = defaultTimeout
	}
	if c.Registers == nil {
		c.Registers = reg.Memory{}
	}
	if c.Channels == 0 {
		return fmt.Errorf("%w: no channels", ErrConfig)
	}
	if c.ClockHz > maxClockHz {
		return fmt.Errorf("%w: clock of %d Hz", ErrConfig, c.ClockHz)
	}
	return nil
}

// Engine is a running ADC. It is safe for concurrent use.
type Engine struct {
	cfg    Config
	offset int
}

var _ haladc.Channel = Channel{}

// New starts the engine, measures its offset and starts scanning. It takes a
// few milliseconds.
func New(cfg Config) (*Engine, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	e := &Engine{cfg: cfg}
	cfg.SCU.ReleaseReset(scuResetADC)

	pclk := cfg.SCU.APBClockHz()
	div := (pclk + 2*cfg.ClockHz - 1) / (2 * cfg.ClockHz)
	if div == 0 || div > clockMax {
		return nil, fmt.Errorf("%w: no divisor from %d to %d Hz", ErrConfig, pclk, cfg.ClockHz)
	}
	e.write(regInterrupt, 0)
	e.write(regClock, div-1)
	e.write(regControl, ctrlNormal)
	if !e.wait(ctrlReady, ctrlReady) {
		return nil, fmt.Errorf("%w: start", ErrTimeout)
	}
	e.write(regControl, ctrlNormal|ctrlCompensate)
	if !e.wait(ctrlCompensate, 0) {
		return nil, fmt.Errorf("%w: calibration", ErrTimeout)
	}
	e.offset = halfScale - int(e.read(regCompensate)>>16&fullScale)
	if e.offset < -maxOffset || e.offset > maxOffset {
		return nil, fmt.Errorf("%w: offset of %d steps", ErrCalibration, e.offset)
	}

	e.write(regControl, uint32(cfg.Channels)<<ctrlChannels|ctrlNormal)
	clock := time.Duration(pclk / (2 * div))
	time.Sleep(2 * NumChannels * scanClocks * time.Second / clock)
	return e, nil
}

// Offset returns what is added to each reading, in steps.
func (e *Engine) Offset() int { return e.offset }

// Channel returns input n, from 0.
func (e *Engine) Channel(n int) (Channel, error) {
	if n < 0 || n >= NumChannels || e.cfg.Channels>>n&1 == 0 {
		return Channel{}, fmt.Errorf("%w: %d", ErrChannel, n)
	}
	return Channel{e: e, n: n}, nil
}

// Channel is one input of an [Engine].
type Channel struct {
	e *Engine
	n int
}

// Read returns the last value of the channel, corrected by the offset. A step
// is [ReferenceMillivolts] divided by 1024. The error is always nil.
func (c Channel) Read() (haladc.Sample, error) {
	word := c.e.read(regData + uint32(c.n/2)*4)
	raw := int(word >> (16 * (c.n % 2)) & fullScale)
	return haladc.Sample{Value: uint32(min(max(raw+c.e.offset, 0), fullScale)), Bits: Bits}, nil
}

func (e *Engine) read(off uint32) uint32 { return e.cfg.Registers.Read(e.cfg.Base + off) }

func (e *Engine) write(off, val uint32) { e.cfg.Registers.Write(e.cfg.Base+off, val) }

// wait polls the control register until the bits of mask have the value want.
func (e *Engine) wait(mask, want uint32) bool {
	for deadline := time.Now().Add(e.cfg.Timeout); ; time.Sleep(defaultPoll) {
		if e.read(regControl)&mask == want {
			return true
		}
		if !time.Now().Before(deadline) {
			return false
		}
	}
}
