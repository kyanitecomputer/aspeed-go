// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package spinortest models a SPI NOR chip for tests of drivers and of what
// uses them. The model behaves as the datasheets of the Micron MT25Q family
// say: a write enable latch, programming that only clears bits, 4 KiB and
// 64 KiB erases with the time they take, a busy flag that rejects commands,
// block protection, the flag status register and an SFDP table. It can lose
// power in the middle of a program or an erase.
package spinortest

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// ErrPowerCut is returned by a chip that lost power, until [Chip.PowerOn].
var ErrPowerCut = errors.New("spinortest: power cut")

// Opcodes the model knows.
const (
	opWriteDisable = 0x04
	opReadStatus   = 0x05
	opWriteEnable  = 0x06
	opRead3        = 0x03
	opRead4        = 0x13
	opProgram3     = 0x02
	opProgram4     = 0x12
	opErase4K4     = 0x21
	opErase64K4    = 0xdc
	opReadFlag     = 0x70
	opClearFlag    = 0x50
	opReadID       = 0x9f
	opReadSFDP     = 0x5a

	statusWIP = 1 << 0
	statusWEL = 1 << 1

	flagReady     = 1 << 7
	flagEraseErr  = 1 << 5
	flagProgErr   = 1 << 4
	flagProtected = 1 << 1

	pageSize = 256
)

// Kind is the kind of a command that changes the array.
type Kind string

// The kinds of Op.
const (
	Program Kind = "program"
	Erase   Kind = "erase"
)

// Op is a program or erase the chip accepted.
type Op struct {
	Kind Kind
	// Addr is the address the command carried, Len the bytes it covers:
	// the bytes programmed, or the erase size.
	Addr int64
	Len  int
}

// Config describes the chip.
type Config struct {
	// ID is the JEDEC ID.
	ID [3]byte
	// Flag gives the chip the flag status register of Micron parts.
	Flag bool
	// ProgramTime and EraseTime4K, EraseTime64K are how long the chip is
	// busy.
	ProgramTime, EraseTime4K, EraseTime64K time.Duration
	// Now is the clock of the busy time, time.Now if nil. Inside a
	// synctest bubble that is the bubble's clock.
	Now func() time.Time
}

// MicronMT25QL512 is the chip of the Gigabyte MJ11-EC1 BMC, with the typical
// times of the datasheet.
func MicronMT25QL512() Config {
	return Config{
		ID:           [3]byte{0x20, 0xba, 0x20},
		Flag:         true,
		ProgramTime:  500 * time.Microsecond,
		EraseTime4K:  50 * time.Millisecond,
		EraseTime64K: 150 * time.Millisecond,
	}
}

type inflight struct {
	op         Op
	old        []byte
	start, end time.Time
}

// Chip is a SPI NOR chip. It implements spinor.Bus and is safe for
// concurrent use.
type Chip struct {
	mu   sync.Mutex
	cfg  Config
	data []byte
	sfdp []byte

	status    byte
	flag      byte
	busyUntil time.Time
	cur       *inflight

	// protected is the range the block protection bits cover.
	protected [2]int64

	ops        []Op
	violations []string
	cutAfter   int
	cutFrac    float64
	dead       bool
}

// New returns a chip holding data, which it owns and the tests may inspect
// with [Chip.Data]. The size is that of data.
func New(cfg Config, data []byte) *Chip {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &Chip{cfg: cfg, data: data, sfdp: SFDPTable(int64(len(data))), cutAfter: -1}
}

// Erased returns a chip of size bytes that was never written.
func Erased(cfg Config, size int) *Chip {
	d := make([]byte, size)
	if size > 0 {
		d[0] = 0xff
	}
	for n := 1; n < size; n *= 2 {
		copy(d[n:], d[:n])
	}
	return New(cfg, d)
}

// Data returns the array itself.
func (c *Chip) Data() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.settle()
	return c.data
}

// Ops returns the programs and erases the chip accepted, oldest first.
func (c *Chip) Ops() []Op {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Op(nil), c.ops...)
}

// Violations returns what the driver did that a chip rejects or that is not
// allowed: a command while busy, an opcode the model does not have, a read
// of the array while busy.
func (c *Chip) Violations() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.violations...)
}

// SetSFDP replaces the SFDP table, nil for a chip without one.
func (c *Chip) SetSFDP(t []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sfdp = t
}

// Protect sets the block protection: programs and erases of [base, end) do
// nothing but report an error on a chip with the flag status register, and
// the status register shows BP bits.
func (c *Chip) Protect(base, end int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.protected = [2]int64{base, end}
	c.status |= 1 << 2
}

// PowerCutAfter makes the chip lose power in the middle of the nth program or
// erase counted from now: frac of the command's work is done, the rest is
// not, and that command and all later ones fail with [ErrPowerCut] until
// [Chip.PowerOn]. n of 0 disables a cut.
func (c *Chip) PowerCutAfter(n int, frac float64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cutAfter, c.cutFrac = n-1, frac
	if n <= 0 {
		c.cutAfter = -1
	}
}

// Cut loses power at once, tearing the command in progress if there is one.
func (c *Chip) Cut() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.tear(c.progress())
}

// PowerOn restores power after a cut: the chip is idle, with no write enable
// and no flags.
func (c *Chip) PowerOn() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dead = false
	c.cur = nil
	c.busyUntil = time.Time{}
	c.status &^= statusWIP | statusWEL
	c.flag = 0
}

// busy reports whether a command is in progress at the time of the call.
func (c *Chip) busy() bool {
	return c.cfg.Now().Before(c.busyUntil)
}

// settle ends a command whose time is up.
func (c *Chip) settle() {
	if c.cur != nil && !c.busy() {
		c.cur = nil
	}
}

// progress returns the fraction of the current command that is done.
func (c *Chip) progress() float64 {
	if c.cur == nil || !c.busy() {
		return 1
	}
	span := c.cur.end.Sub(c.cur.start)
	return float64(c.cfg.Now().Sub(c.cur.start)) / float64(span)
}

// tear undoes the part of the command in progress that is not done yet and
// kills the chip. Torn bytes of an erase read as neither the old nor the new
// value, as cells that are half erased do.
func (c *Chip) tear(done float64) {
	if cur := c.cur; cur != nil && done < 1 {
		c.tearRange(cur, done)
	}
	c.cur = nil
	c.dead = true
}

func (c *Chip) tearRange(cur *inflight, done float64) {
	base := int(cur.op.Addr)
	keep := int(float64(len(cur.old)) * done)
	for i := keep; i < len(cur.old); i++ {
		switch cur.op.Kind {
		case Erase:
			c.data[base+i] = cur.old[i] | 0xa5
		default:
			c.data[base+i] = cur.old[i]
		}
	}
}

// Command implements spinor.Bus.
func (c *Chip) Command(tx, rx []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dead {
		return ErrPowerCut
	}
	c.settle()
	if len(tx) == 0 {
		return nil
	}
	for i := range rx {
		rx[i] = 0xff
	}
	switch op := tx[0]; op {
	case opWriteEnable:
		if !c.busy() {
			c.status |= statusWEL
		}
	case opWriteDisable:
		c.status &^= statusWEL
	case opReadStatus:
		fill(rx, c.status|c.busyBit())
	case opReadFlag:
		fill(rx, c.flag|flagReady&^c.busyFlag())
	case opClearFlag:
		c.flag = 0
	case opReadID:
		copy(rx, c.cfg.ID[:])
	case opReadSFDP:
		c.readSFDP(tx, rx)
	case opRead3, opRead4:
		return c.read(tx, rx)
	case opProgram3, opProgram4, opErase4K4, opErase64K4:
		return c.mutate(tx)
	default:
		c.violate("unknown opcode %#02x", op)
	}
	return nil
}

func fill(rx []byte, b byte) {
	if len(rx) > 0 {
		rx[0] = b
	}
}

func (c *Chip) busyBit() byte {
	if c.busy() {
		return statusWIP
	}
	return 0
}

// busyFlag is the ready bit to clear while busy.
func (c *Chip) busyFlag() byte {
	if c.busy() {
		return flagReady
	}
	return 0
}

func (c *Chip) violate(format string, args ...any) {
	c.violations = append(c.violations, fmt.Sprintf(format, args...))
}

func (c *Chip) readSFDP(tx, rx []byte) {
	if len(tx) != 5 {
		c.violate("SFDP read of %d bytes, want opcode, 3 address bytes and a dummy", len(tx))
		return
	}
	off := int(tx[1])<<16 | int(tx[2])<<8 | int(tx[3])
	for i := range rx {
		if c.sfdp != nil && off+i < len(c.sfdp) {
			rx[i] = c.sfdp[off+i]
		}
	}
}

// addr decodes the address of tx, whose opcode takes n address bytes.
func addr(tx []byte, n int) (int64, bool) {
	if len(tx) < 1+n {
		return 0, false
	}
	var a int64
	for _, b := range tx[1 : 1+n] {
		a = a<<8 | int64(b)
	}
	return a, true
}

func (c *Chip) read(tx, rx []byte) error {
	n := 4
	if tx[0] == opRead3 {
		n = 3
	}
	a, ok := addr(tx, n)
	if !ok || len(tx) != 1+n {
		c.violate("read command of %d bytes", len(tx))
		return nil
	}
	if c.busy() {
		c.violate("array read while busy")
		return nil
	}
	for i := range rx {
		if a+int64(i) < int64(len(c.data)) {
			rx[i] = c.data[a+int64(i)]
		}
	}
	return nil
}

// ReadWindow implements spinor.Bus with 4-byte reads.
func (c *Chip) ReadWindow(dst []byte, off int64) error {
	tx := []byte{opRead4, byte(off >> 24), byte(off >> 16), byte(off >> 8), byte(off)}
	return c.Command(tx, dst)
}

// mutate runs a program or an erase.
func (c *Chip) mutate(tx []byte) error {
	opc := tx[0]
	n := 4
	if opc == opProgram3 {
		n = 3
	}
	a, ok := addr(tx, n)
	if !ok {
		c.violate("opcode %#02x without an address", opc)
		return nil
	}
	if c.busy() {
		c.violate("opcode %#02x while busy", opc)
		return nil
	}
	if c.status&statusWEL == 0 {
		return nil
	}
	c.status &^= statusWEL

	var op Op
	var dur time.Duration
	var errBit byte
	switch opc {
	case opProgram3, opProgram4:
		data := tx[1+n:]
		if len(data) == 0 || len(data) > pageSize {
			c.violate("program of %d bytes", len(data))
			return nil
		}
		op, dur, errBit = Op{Program, a, len(data)}, c.cfg.ProgramTime, flagProgErr
	case opErase4K4:
		op, dur, errBit = Op{Erase, a &^ 0xfff, 4096}, c.cfg.EraseTime4K, flagEraseErr
	default:
		op, dur, errBit = Op{Erase, a &^ 0xffff, 65536}, c.cfg.EraseTime64K, flagEraseErr
	}
	if op.Addr+int64(op.Len) > int64(len(c.data)) {
		c.violate("%s at %#x outside the %#x byte array", op.Kind, a, len(c.data))
		return nil
	}
	if op.Kind == Program && (op.Addr%pageSize)+int64(op.Len) > pageSize {
		c.violate("program of %d bytes at %#x crosses a page", op.Len, op.Addr)
		return nil
	}
	if c.protected != [2]int64{} && op.Addr < c.protected[1] && op.Addr+int64(op.Len) > c.protected[0] {
		if c.cfg.Flag {
			c.flag |= errBit | flagProtected
		}
		return nil
	}

	end := int(op.Addr) + op.Len
	cur := &inflight{op: op, old: append([]byte(nil), c.data[op.Addr:end]...)}
	if op.Kind == Program {
		for i, b := range tx[1+n:] {
			c.data[int(op.Addr)+i] &= b
		}
	} else {
		for i := int(op.Addr); i < end; i++ {
			c.data[i] = 0xff
		}
	}
	c.ops = append(c.ops, op)
	c.cur = cur
	cur.start = c.cfg.Now()
	cur.end = cur.start.Add(dur)
	c.busyUntil = cur.end

	if c.cutAfter == 0 {
		c.cutAfter = -1
		c.tear(c.cutFrac)
		return ErrPowerCut
	}
	if c.cutAfter > 0 {
		c.cutAfter--
	}
	return nil
}
