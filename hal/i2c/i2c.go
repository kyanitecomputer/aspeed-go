// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package i2c provides a polled ASPEED AST2500 I2C/SMBus master driver.
//
// The driver implements the embedded-go-hal i2c.Bus interface in byte buffer
// mode: every byte is one command and one status poll on the bus' own
// registers. Pool buffer and DMA mode are faster, but they need the shared
// SRAM enabled (I2CG0C) or a DRAM buffer with a known physical address, and
// the pool is shared by all 14 buses. The boards that use this driver read a
// few kilobytes of identity data at boot and at most poll a sensor now and
// then, so the mode with no shared state and the fewest registers wins.
//
// Interrupts are enabled in the bus registers so that status bits latch, but
// the driver never relies on them: the VIC line stays masked.
//
// Buses are numbered as in the datasheet, I2C1 to I2C14. Linux names the same
// controllers i2c-0 to i2c-13.
package i2c

import (
	"errors"
	"fmt"
	"sync"
	"time"

	hali2c "src.kyanite.computer/embedded-go-hal/i2c"

	"src.kyanite.computer/aspeed-go/reg"
)

// AST2500 I2C register layout (AST2500 datasheet v1.8, "I2C/SMBus Controller").
const (
	// AST2500Base is the base of the global register block.
	AST2500Base uint32 = 0x1e78a000

	// NumBuses is the number of I2C controllers on the AST2500.
	NumBuses = 14

	// Buses 1 to 7 follow the global block, buses 8 to 14 start at 0x300
	// because the 16-byte pool buffers sit between them.
	lowBusOffset  = 0x040
	highBusOffset = 0x300
	busStride     = 0x040
	highBusFirst  = 8

	regFunc     = 0x00 // I2CD00 function control
	regTiming1  = 0x04 // I2CD04 clock and AC timing #1
	regTiming2  = 0x08 // I2CD08 clock and AC timing #2 (timeouts)
	regIntrCtrl = 0x0c // I2CD0C interrupt control
	regIntrSts  = 0x10 // I2CD10 interrupt status, write 1 to clear
	regCmdSts   = 0x14 // I2CD14 command and line status
	regByteBuf  = 0x20 // I2CD20 transmit (7:0) and receive (15:8) byte
)

// I2CD00 bits.
const funcMasterEnable = 1 << 0

// I2CD04 fields. The tBUF/tHDSTA/tACST fields in bits 31:20 are read-only on
// the AST2500 and are left alone.
const (
	timingReadOnly = 0xfff00000
	timingHighPos  = 16
	timingLowPos   = 12
	timingBaseMask = 0xf
	timingMaxBase  = 15
	// timingMinBase keeps clock-high on the "divisor > 1" row of the
	// datasheet's tCKHigh table, where register value n is n+1 cycles.
	timingMinBase = 2
	timingMaxHalf = 16
)

// I2CD0C/I2CD10 interrupt bits.
const (
	intrTxAck      = 1 << 0
	intrTxNak      = 1 << 1
	intrRxDone     = 1 << 2
	intrArbLost    = 1 << 3
	intrNormalStop = 1 << 4
	intrAbnormal   = 1 << 5
	intrRecoverEnd = 1 << 13

	intrEnabled  = intrTxAck | intrTxNak | intrRxDone | intrArbLost | intrNormalStop | intrAbnormal | intrRecoverEnd
	intrClearAll = 0xffffffff
)

// I2CD14 bits.
const (
	cmdStart     = 1 << 0
	cmdTx        = 1 << 1
	cmdRx        = 1 << 3
	cmdRxLast    = 1 << 4
	cmdStop      = 1 << 5
	cmdRecover   = 1 << 11
	stsBusy      = 1 << 16
	stsSDA       = 1 << 17
	stsSCL       = 1 << 18
	stsLinesIdle = stsSDA | stsSCL

	recoverAttempts = 3
)

// Default bus parameters.
const (
	defaultFrequency = 100000
	defaultTimeout   = 100 * time.Millisecond
)

// Errors returned by [Controller].
var (
	// ErrNACK reports that the addressed device did not acknowledge its
	// address or a data byte.
	ErrNACK = errors.New("i2c: not acknowledged")
	// ErrArbitrationLost reports that another master won the bus.
	ErrArbitrationLost = errors.New("i2c: arbitration lost")
	// ErrBus reports an illegal start or stop condition on the bus.
	ErrBus = errors.New("i2c: bus protocol error")
	// ErrTimeout reports that the controller did not finish a command in time.
	ErrTimeout = errors.New("i2c: timeout")
	// ErrBusStuck reports a bus that stays busy or held low after recovery.
	ErrBusStuck = errors.New("i2c: bus stuck")
	// ErrAddress reports an address that is not a 7-bit address.
	ErrAddress = errors.New("i2c: invalid address")
	// ErrOperation reports a transaction with no operations, or an operation
	// that reads and writes at once or neither.
	ErrOperation = errors.New("i2c: invalid operation")
	// ErrConfig reports an unusable [Config].
	ErrConfig = errors.New("i2c: invalid config")
)

// Registers is 32-bit register access. The default reads and writes physical
// memory; tests and models substitute their own.
type Registers interface {
	// Read returns the register at addr.
	Read(addr uint32) uint32
	// Write stores val in the register at addr.
	Write(addr, val uint32)
}

type mmio struct{}

func (mmio) Read(addr uint32) uint32 { return reg.Read(addr) }

func (mmio) Write(addr, val uint32) { reg.Write(addr, val) }

// BusBase returns the base address of the register block of bus (1 to 14) in
// the I2C block starting at global.
func BusBase(global uint32, bus int) (uint32, error) {
	switch {
	case bus < 1 || bus > NumBuses:
		return 0, fmt.Errorf("%w: bus %d", ErrConfig, bus)
	case bus < highBusFirst:
		return global + lowBusOffset + uint32(bus-1)*busStride, nil
	default:
		return global + highBusOffset + uint32(bus-highBusFirst)*busStride, nil
	}
}

// Config configures a [Controller].
type Config struct {
	// Base is the base of the global register block.
	Base uint32
	// Bus selects the controller, 1 to 14. It has no default.
	Bus int
	// APBClockHz is the APB (PCLK) frequency the controller derives its
	// timing from; see [SCU.APBClockHz]. It has no default.
	APBClockHz uint32
	// Frequency is the SCL frequency in hertz; the controller never exceeds it.
	Frequency uint32
	// Timeout bounds every command, and the wait for a busy bus to go idle.
	Timeout time.Duration
	// Registers overrides register access, for tests and models.
	Registers Registers
	// Now overrides the clock the timeouts run on.
	Now func() time.Time
}

// DefaultConfig returns a 100 kHz configuration for the AST2500 I2C block.
// Bus and APBClockHz still have to be set.
func DefaultConfig() Config {
	return Config{
		Base:      AST2500Base,
		Frequency: defaultFrequency,
		Timeout:   defaultTimeout,
	}
}

// Normalize fills defaults and reports whether the configuration is usable.
func (c *Config) Normalize() error {
	if c.Base == 0 {
		c.Base = AST2500Base
	}
	if c.Frequency == 0 {
		c.Frequency = defaultFrequency
	}
	if c.Timeout <= 0 {
		c.Timeout = defaultTimeout
	}
	if c.Registers == nil {
		c.Registers = mmio{}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if _, err := BusBase(c.Base, c.Bus); err != nil {
		return err
	}
	if c.APBClockHz == 0 {
		return fmt.Errorf("%w: APB clock not set", ErrConfig)
	}
	if _, err := timing(c.APBClockHz, c.Frequency); err != nil {
		return err
	}
	return nil
}

// Controller is one AST2500 I2C controller operating as a bus master. It
// implements [hali2c.Bus]. It is safe for concurrent use.
type Controller struct {
	cfg  Config
	base uint32
	tim  uint32
	mu   sync.Mutex
}

var _ hali2c.Bus = (*Controller)(nil)

// New configures the controller selected by cfg as an idle master. The pins
// and the I2C block's reset must already be released; see [SCU].
func New(cfg Config) (*Controller, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	base, _ := BusBase(cfg.Base, cfg.Bus)
	tim, _ := timing(cfg.APBClockHz, cfg.Frequency)
	c := &Controller{cfg: cfg, base: base, tim: tim}
	c.program()
	return c, nil
}

// Frequency returns the SCL frequency the timing registers produce, in hertz.
func (c *Controller) Frequency() uint32 {
	return actualFrequency(c.cfg.APBClockHz, c.tim)
}

func (c *Controller) read(off uint32) uint32 { return c.cfg.Registers.Read(c.base + off) }

func (c *Controller) write(off, val uint32) { c.cfg.Registers.Write(c.base+off, val) }

// program resets the controller by switching master and slave function off,
// as the datasheet prescribes, and brings it back up as an idle master.
func (c *Controller) program() {
	c.write(regFunc, 0)
	c.write(regFunc, funcMasterEnable)
	c.write(regTiming1, c.read(regTiming1)&timingReadOnly|c.tim)
	c.write(regTiming2, 0)
	c.write(regIntrSts, intrClearAll)
	c.write(regIntrCtrl, intrEnabled)
}

// Transaction performs ops against the 7-bit device addr. Adjacent operations
// in the same direction form one transfer; a change of direction issues a
// repeated start, and the transaction ends with a stop.
func (c *Controller) Transaction(addr uint16, ops []hali2c.Operation) error {
	if addr > 0x7f {
		return fmt.Errorf("%w: %#x", ErrAddress, addr)
	}
	if err := checkOps(ops); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	err := c.run(uint8(addr), ops)
	if err != nil && !errors.Is(err, ErrNACK) && !errors.Is(err, ErrBusStuck) {
		c.program()
		_ = c.recoverBus()
	}
	return err
}

func checkOps(ops []hali2c.Operation) error {
	if len(ops) == 0 {
		return fmt.Errorf("%w: no operations", ErrOperation)
	}
	for _, op := range ops {
		if (len(op.Read) > 0) == (len(op.Write) > 0) {
			return fmt.Errorf("%w: exactly one of read and write must be set", ErrOperation)
		}
	}
	return nil
}

func (c *Controller) run(addr uint8, ops []hali2c.Operation) error {
	if err := c.waitIdle(); err != nil {
		return err
	}
	var inRead, started bool
	for i, op := range ops {
		isRead := len(op.Read) > 0
		if !started || isRead != inRead {
			if err := c.start(addr, isRead); err != nil {
				return err
			}
			inRead, started = isRead, true
		}
		var err error
		if isRead {
			endOfRun := i == len(ops)-1 || len(ops[i+1].Read) == 0
			err = c.readBytes(op.Read, endOfRun)
		} else {
			err = c.writeBytes(op.Write)
		}
		if err != nil {
			return err
		}
	}
	return c.stop()
}

// start sends a (repeated) start and the address byte.
func (c *Controller) start(addr uint8, read bool) error {
	b := uint32(addr) << 1
	if read {
		b |= 1
	}
	c.write(regIntrSts, intrClearAll)
	c.write(regByteBuf, b)
	c.write(regCmdSts, cmdStart|cmdTx)
	sts, err := c.wait(intrTxAck | intrTxNak)
	if err != nil {
		return err
	}
	if sts&intrTxNak != 0 {
		c.abortNAK()
		return fmt.Errorf("%w: address %#02x", ErrNACK, addr)
	}
	return nil
}

func (c *Controller) writeBytes(buf []byte) error {
	for i, b := range buf {
		c.write(regIntrSts, intrClearAll)
		c.write(regByteBuf, uint32(b))
		c.write(regCmdSts, cmdTx)
		sts, err := c.wait(intrTxAck | intrTxNak)
		if err != nil {
			return err
		}
		if sts&intrTxNak != 0 {
			c.abortNAK()
			return fmt.Errorf("%w: data byte %d", ErrNACK, i)
		}
	}
	return nil
}

// readBytes receives len(buf) bytes. The last byte of a run is answered with
// a NACK so the device releases the bus before the stop or repeated start.
func (c *Controller) readBytes(buf []byte, endOfRun bool) error {
	for i := range buf {
		cmd := uint32(cmdRx)
		if endOfRun && i == len(buf)-1 {
			cmd |= cmdRxLast
		}
		c.write(regIntrSts, intrClearAll)
		c.write(regCmdSts, cmd)
		if _, err := c.wait(intrRxDone); err != nil {
			return err
		}
		buf[i] = byte(c.read(regByteBuf) >> 8)
	}
	return nil
}

func (c *Controller) stop() error {
	c.write(regIntrSts, intrClearAll)
	c.write(regCmdSts, cmdStop)
	_, err := c.wait(intrNormalStop)
	return err
}

// abortNAK ends a transaction the device refused. A stop that does not
// complete is left to the caller's reset, so the NACK is still reported.
func (c *Controller) abortNAK() {
	_ = c.stop()
}

// wait polls the interrupt status until one of want is set, acknowledges the
// bits it saw and returns them. Arbitration loss and illegal start/stop
// conditions end the wait with an error, a missing event with ErrTimeout.
func (c *Controller) wait(want uint32) (uint32, error) {
	deadline := c.cfg.Now().Add(c.cfg.Timeout)
	for {
		sts := c.read(regIntrSts)
		switch {
		case sts&intrArbLost != 0:
			c.write(regIntrSts, sts)
			return sts, ErrArbitrationLost
		case sts&intrAbnormal != 0:
			c.write(regIntrSts, sts)
			return sts, ErrBus
		case sts&want != 0:
			c.write(regIntrSts, sts)
			return sts, nil
		}
		if c.cfg.Now().After(deadline) {
			return sts, ErrTimeout
		}
	}
}

// waitIdle waits for the bus to be free with both lines high, and recovers it
// when it does not become free in time.
func (c *Controller) waitIdle() error {
	if c.pollIdle() {
		return nil
	}
	c.program()
	if err := c.recoverBus(); err != nil {
		return err
	}
	if !c.pollIdle() {
		return ErrBusStuck
	}
	return nil
}

func (c *Controller) pollIdle() bool {
	deadline := c.cfg.Now().Add(c.cfg.Timeout)
	for {
		sts := c.read(regCmdSts)
		if sts&stsBusy == 0 && sts&stsLinesIdle == stsLinesIdle {
			return true
		}
		if c.cfg.Now().After(deadline) {
			return false
		}
	}
}

// Recover frees a bus on which a device holds SDA low by clocking SCL until
// the device lets go (datasheet 49.8.11, auto recover mode). It cannot help
// when SCL itself is held low.
func (c *Controller) Recover() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.recoverBus()
}

// recoverBus assumes the controller was just reprogrammed. It does not finish
// with the datasheet's start and stop: that would clock an address onto the
// bus, and the controller is already idle.
func (c *Controller) recoverBus() error {
	for range recoverAttempts {
		sts := c.read(regCmdSts)
		if sts&stsSCL == 0 {
			if !c.pollSCLHigh() {
				return ErrBusStuck
			}
			continue
		}
		if sts&stsSDA != 0 {
			return nil
		}
		c.write(regIntrSts, intrClearAll)
		c.write(regCmdSts, cmdRecover)
		_, _ = c.wait(intrRecoverEnd)
	}
	if c.read(regCmdSts)&stsLinesIdle == stsLinesIdle {
		return nil
	}
	return ErrBusStuck
}

// pollSCLHigh waits for a clock-stretching device to release SCL.
func (c *Controller) pollSCLHigh() bool {
	deadline := c.cfg.Now().Add(c.cfg.Timeout)
	for !c.cfg.Now().After(deadline) {
		if c.read(regCmdSts)&stsSCL != 0 {
			return true
		}
	}
	return false
}
