// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package spinor provides a JEDEC SPI NOR flash driver.
//
// A [NOR] made by [New] may only erase and program the region it is granted;
// anything else fails before a command goes out. That is how a store on the
// chip a loader boots from keeps away from the firmware.
package spinor

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"src.kyanite.computer/aspeed-go/hal/flash"
)

// SPI NOR opcodes. Erase and program use the 4-byte-address opcodes, so the
// whole device (including addresses above 16 MiB) is reachable without EN4B
// mode changes, which a boot ROM that fetches with 3-byte addresses would not
// survive.
const (
	cmdReadStatus  = 0x05
	cmdWriteEnable = 0x06
	cmdReadID      = 0x9f
	cmdReadSFDP    = 0x5a
	cmdPageProgram = 0x12 // page program, 4-byte address
	cmdSectorErase = 0x21 // sector erase (4 KiB), 4-byte address
	cmdBlockErase  = 0xdc // sector erase (64 KiB), 4-byte address
	cmdReadFlag    = 0x70 // read flag status register (Micron)
	cmdClearFlag   = 0x50 // clear flag status register (Micron)

	statusWIP = 1 << 0 // write in progress
	statusWEL = 1 << 1 // write enable latch
	// statusProtect is the block protection bits of the status register as
	// they are on Micron and Macronix chips: BP0 to BP2 and BP3.
	statusProtect = 1<<2 | 1<<3 | 1<<4 | 1<<6

	flagEraseError = 1 << 5
	flagProgError  = 1 << 4
	flagProtected  = 1 << 1

	defaultPageSize  = 256
	defaultEraseSize = 4096
	// BlockEraseSize is the larger erase size, one 64 KiB sector.
	BlockEraseSize = 64 << 10

	// Worst-case bounds for a Macronix-class device; polling exits as soon as
	// WIP clears, so these only cap a stuck operation.
	eraseTimeout   = 5 * time.Second
	programTimeout = 1 * time.Second

	// A busy chip is polled in a tight loop at first, as a page program ends
	// within a millisecond, then with a growing wait.
	spinPolls = 8
	minPoll   = 50 * time.Microsecond
	maxPoll   = 2 * time.Millisecond

	// A floating or shorted bus reads an ID of all zeros or all ones.
	idZero = 0x00
	idOnes = 0xff

	// threeByteLimit is what 3-byte addresses reach.
	threeByteLimit = 16 << 20
)

// Errors returned by the SPI NOR driver.
var (
	ErrOutOfRange  = errors.New("spinor: out of range")
	ErrTimeout     = errors.New("spinor: operation timeout")
	ErrWriteEnable = errors.New("spinor: write enable not latched")
	ErrWriteFail   = errors.New("spinor: program failed")
	ErrEraseFail   = errors.New("spinor: erase failed")

	// ErrNotWritable reports an erase or program outside the region the
	// driver was granted. No command went out.
	ErrNotWritable = errors.New("spinor: outside the writable region")
	// ErrProtected reports that the chip refused a write because of its
	// block protection bits.
	ErrProtected = errors.New("spinor: chip write protection")
	// ErrNoDevice reports a bus that reads no chip ID.
	ErrNoDevice = errors.New("spinor: no chip answers")
	// ErrUnknownChip reports a chip that is not in the table and has no
	// readable SFDP table.
	ErrUnknownChip = errors.New("spinor: unknown chip")
	// ErrGeometry reports a chip that does not match the configured size, or
	// cannot do what the configuration asks.
	ErrGeometry = errors.New("spinor: chip does not fit the configuration")
	// ErrConfig reports an unusable [Config].
	ErrConfig = errors.New("spinor: invalid config")
)

// Bus is the SPI controller side of a chip: the commands and the reads.
type Bus interface {
	// Command clocks out tx and then clocks in len(rx) bytes in one
	// transaction, with the chip selected throughout.
	Command(tx, rx []byte) error
	// ReadWindow reads len(dst) bytes at the chip offset off.
	ReadWindow(dst []byte, off int64) error
}

// windowSizer is implemented by buses that know the size of their chip
// window.
type windowSizer interface {
	WindowSizeBytes() int64
}

// NOR is a byte-addressed SPI NOR flash device.
//
// Its public operations are mutually exclusive: the underlying SPI controller
// has global per-CE state (command mode, CE assert) that a user-mode command
// mutates, so concurrent transactions would corrupt each other. The mutex lets
// several logical volumes (e.g. a JetStream store and a config store carved
// from disjoint regions of the same chip) share one NOR safely.
//
// Build one with [New]. A NOR set up with a struct literal and [NOR.Init], as
// the AST2700 board does, may write anywhere on the chip.
type NOR struct {
	Bus       Bus
	Size      int64
	PageSize  int
	EraseSize int

	// Writable confines erases and programs to a region. Nil, the zero
	// value, leaves the whole chip writable; [New] always sets it.
	Writable *flash.Region

	// Now and Sleep are the clock of the busy polling, time.Now and
	// time.Sleep if nil.
	Now   func() time.Time
	Sleep func(time.Duration)

	info Info
	buf  []byte
	mu   sync.Mutex
}

// Config configures a [NOR] made by [New].
type Config struct {
	// Bus is the controller side of the chip. It has no default.
	Bus Bus
	// Size is the capacity the board has. The chip must have at least that;
	// 0 takes what the chip says.
	Size int64
	// PageSize is the size of one program command, 256 bytes.
	PageSize int
	// EraseSize is 4096 or [BlockEraseSize] bytes, and what EraseBlock
	// erases. It defaults to 4096.
	EraseSize int
	// Writable is the region erases and programs may touch. The zero
	// region makes the NOR read-only. Its ends must lie on erase blocks.
	Writable flash.Region
	// Now and Sleep override the clock of the busy polling.
	Now   func() time.Time
	Sleep func(time.Duration)
}

// DefaultConfig returns 256-byte pages, 4 KiB erase blocks and no writable
// region. Bus and Writable still have to be set.
func DefaultConfig() Config {
	return Config{PageSize: defaultPageSize, EraseSize: defaultEraseSize}
}

// Normalize fills defaults and reports whether the configuration is usable.
func (c *Config) Normalize() error {
	if c.PageSize == 0 {
		c.PageSize = defaultPageSize
	}
	if c.EraseSize == 0 {
		c.EraseSize = defaultEraseSize
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Sleep == nil {
		c.Sleep = time.Sleep
	}
	switch {
	case c.Bus == nil:
		return fmt.Errorf("%w: no bus", ErrConfig)
	case c.PageSize < 1 || c.PageSize > 4096 || c.PageSize&(c.PageSize-1) != 0:
		return fmt.Errorf("%w: page size %d", ErrConfig, c.PageSize)
	case c.EraseSize != defaultEraseSize && c.EraseSize != BlockEraseSize:
		return fmt.Errorf("%w: erase size %d", ErrConfig, c.EraseSize)
	case c.Size < 0:
		return fmt.Errorf("%w: size %d", ErrConfig, c.Size)
	}
	w := c.Writable
	if w.Empty() {
		return nil
	}
	e := int64(c.EraseSize)
	if w.Base%e != 0 || w.Size%e != 0 {
		return fmt.Errorf("%w: writable region %#x+%#x is not on %d byte erase blocks", ErrConfig, w.Base, w.Size, e)
	}
	if c.Size != 0 && w.End() > c.Size {
		return fmt.Errorf("%w: writable region ends at %#x, past the %#x byte chip", ErrConfig, w.End(), c.Size)
	}
	return nil
}

// New identifies the chip on the bus, checks it against the configuration and
// returns a driver that writes only inside cfg.Writable.
func New(cfg Config) (*NOR, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	w := cfg.Writable
	n := &NOR{
		Bus:       cfg.Bus,
		Size:      cfg.Size,
		PageSize:  cfg.PageSize,
		EraseSize: cfg.EraseSize,
		Writable:  &w,
		Now:       cfg.Now,
		Sleep:     cfg.Sleep,
	}
	if err := n.Probe(); err != nil {
		return nil, err
	}
	if !w.Empty() && w.End() > n.Size {
		return nil, fmt.Errorf("%w: writable region ends at %#x, past the %#x byte chip", ErrConfig, w.End(), n.Size)
	}
	return n, nil
}

// Init initializes default geometry from the SPI decoded window. It is for a
// NOR set up with a struct literal; [New] does more.
func (n *NOR) Init() error {
	if n.Bus == nil {
		return errors.New("spinor: nil SPI device")
	}
	if n.Size == 0 {
		if w, ok := n.Bus.(windowSizer); ok {
			n.Size = w.WindowSizeBytes()
		}
	}
	if n.PageSize == 0 {
		n.PageSize = defaultPageSize
	}
	if n.EraseSize == 0 {
		n.EraseSize = defaultEraseSize
	}
	if n.EraseSize != defaultEraseSize && n.EraseSize != BlockEraseSize {
		return fmt.Errorf("%w: erase size %d", ErrConfig, n.EraseSize)
	}
	return nil
}

// Probe reads the chip ID and the SFDP table, and checks the chip against the
// geometry the NOR was given: it must be a chip that exists, big enough, with
// addressing that reaches all of it and the erase size asked for. It sets
// Size if that was 0.
func (n *NOR) Probe() error {
	n.mu.Lock()
	defer n.mu.Unlock()
	id, err := n.readID()
	if err != nil {
		return err
	}
	if id == [3]byte{idZero, idZero, idZero} || id == [3]byte{idOnes, idOnes, idOnes} {
		return fmt.Errorf("%w: ID reads %02x", ErrNoDevice, id)
	}
	info, listed := Identify(id)
	sfdp, sfdpErr := n.readSFDP()
	switch {
	case listed:
	case sfdpErr == nil:
		info = Info{Name: "SFDP", ID: id, Size: sfdp.Size, FlagStatus: id[0] == manufacturerMicron}
	default:
		return fmt.Errorf("%w: ID %02x, SFDP: %w", ErrUnknownChip, id, sfdpErr)
	}
	if sfdpErr == nil {
		if sfdp.Size != info.Size {
			return fmt.Errorf("%w: ID %02x is %d bytes, SFDP says %d", ErrGeometry, id, info.Size, sfdp.Size)
		}
		if !sfdp.SupportsErase(int64(n.EraseSize)) {
			return fmt.Errorf("%w: no %d byte erase on %s", ErrGeometry, n.EraseSize, info.Name)
		}
		if info.Size > threeByteLimit && sfdp.Addr == Addr3Only {
			return fmt.Errorf("%w: %s takes 3-byte addresses only", ErrGeometry, info.Name)
		}
	}
	switch {
	case n.Size == 0:
		n.Size = info.Size
	case n.Size > info.Size:
		return fmt.Errorf("%w: configured %d bytes, %s has %d", ErrGeometry, n.Size, info.Name, info.Size)
	}
	n.info = info
	if info.FlagStatus {
		// Flags left by an earlier program must not fail the first one of ours.
		return n.Bus.Command([]byte{cmdClearFlag}, nil)
	}
	return nil
}

// Info returns what Probe found out about the chip.
func (n *NOR) Info() Info {
	return n.info
}

func (n *NOR) readID() ([3]byte, error) {
	var id [3]byte
	err := n.Bus.Command([]byte{cmdReadID}, id[:])
	return id, err
}

// readSFDP reads the chip's parameter table.
func (n *NOR) readSFDP() (SFDP, error) {
	return ParseSFDP(func(off uint32, p []byte) error {
		// 3-byte address, then one dummy byte before the data.
		tx := []byte{cmdReadSFDP, byte(off >> 16), byte(off >> 8), byte(off), 0}
		return n.Bus.Command(tx, p)
	})
}

// ReadID returns the 3-byte JEDEC RDID response (manufacturer, memory type,
// capacity code). A bus error reads as all zeros, the answer of no chip.
func (n *NOR) ReadID() [3]byte {
	n.mu.Lock()
	defer n.mu.Unlock()
	id, _ := n.readID()
	return id
}

// Status returns the status register: WIP in bit 0, WEL in bit 1 and the block
// protection bits.
func (n *NOR) Status() (byte, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.status()
}

// BlockProtected reports whether a status register value has block
// protection bits set, which make a chip ignore programs and erases in part
// of its array.
func BlockProtected(status byte) bool {
	return status&statusProtect != 0
}

// Geometry returns the NOR flash geometry.
func (n *NOR) Geometry() flash.Geometry {
	return flash.Geometry{TotalSize: n.Size, EraseBlockSize: n.EraseSize, PageSize: n.PageSize, EraseValue: 0xff}
}

// ReadAt reads from the chip.
func (n *NOR) ReadAt(dst []byte, addr int64) (int, error) {
	if err := n.check(addr, len(dst)); err != nil {
		return 0, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.Bus.ReadWindow(dst, addr); err != nil {
		return 0, err
	}
	return len(dst), nil
}

// WriteAt page-programs bytes into the flash. The whole range has to lie in
// the writable region, or nothing is written.
func (n *NOR) WriteAt(src []byte, addr int64) (int, error) {
	if err := n.check(addr, len(src)); err != nil {
		return 0, err
	}
	if err := n.mayWrite(addr, int64(len(src))); err != nil {
		return 0, err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	written := 0
	for written < len(src) {
		pageOff := int((addr + int64(written)) % int64(n.PageSize))
		chunk := min(n.PageSize-pageOff, len(src)-written)
		if err := n.programPage(addr+int64(written), src[written:written+chunk]); err != nil {
			return written, err
		}
		written += chunk
	}
	return written, nil
}

// EraseBlock erases the block containing addr.
func (n *NOR) EraseBlock(addr int64) error {
	if addr < 0 || addr >= n.Size || addr%int64(n.EraseSize) != 0 {
		return ErrOutOfRange
	}
	if err := n.mayWrite(addr, int64(n.EraseSize)); err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if err := n.writeEnable(); err != nil {
		return err
	}
	op := byte(cmdSectorErase)
	if n.EraseSize == BlockEraseSize {
		op = cmdBlockErase
	}
	if err := n.Bus.Command(appendAddr([]byte{op}, addr), nil); err != nil {
		return err
	}
	if err := n.waitReady(eraseTimeout); err != nil {
		return fmt.Errorf("%w at %#x: %w", ErrEraseFail, addr, err)
	}
	if err := n.checkFlags(flagEraseError); err != nil {
		return fmt.Errorf("%w at %#x: %w", ErrEraseFail, addr, err)
	}
	return nil
}

// mayWrite checks, before any command, that the n bytes at addr lie in the
// writable region.
func (n *NOR) mayWrite(addr, size int64) error {
	if n.Writable == nil || n.Writable.Contains(addr, size) {
		return nil
	}
	return fmt.Errorf("%w: %#x+%#x", ErrNotWritable, addr, size)
}

func (n *NOR) programPage(addr int64, src []byte) error {
	if err := n.writeEnable(); err != nil {
		return err
	}
	n.buf = appendAddr(append(n.buf[:0], cmdPageProgram), addr)
	n.buf = append(n.buf, src...)
	if err := n.Bus.Command(n.buf, nil); err != nil {
		return err
	}
	if err := n.waitReady(programTimeout); err != nil {
		return fmt.Errorf("%w at %#x: %w", ErrWriteFail, addr, err)
	}
	if err := n.checkFlags(flagProgError); err != nil {
		return fmt.Errorf("%w at %#x: %w", ErrWriteFail, addr, err)
	}
	return nil
}

// checkFlags reads the flag status register of a chip that has one and turns
// the error bit and the protection bit into errors. It clears the flags.
func (n *NOR) checkFlags(errBit byte) error {
	if !n.info.FlagStatus {
		return nil
	}
	var fs [1]byte
	if err := n.Bus.Command([]byte{cmdReadFlag}, fs[:]); err != nil {
		return err
	}
	if fs[0]&(errBit|flagProtected) == 0 {
		return nil
	}
	if err := n.Bus.Command([]byte{cmdClearFlag}, nil); err != nil {
		return err
	}
	if fs[0]&flagProtected != 0 {
		return ErrProtected
	}
	return fmt.Errorf("flag status %#02x", fs[0])
}

// writeEnable issues WREN and verifies the write-enable latch actually set.
func (n *NOR) writeEnable() error {
	if err := n.Bus.Command([]byte{cmdWriteEnable}, nil); err != nil {
		return err
	}
	st, err := n.status()
	if err != nil {
		return err
	}
	if st&statusWEL == 0 {
		return ErrWriteEnable
	}
	return nil
}

func (n *NOR) status() (byte, error) {
	var st [1]byte
	err := n.Bus.Command([]byte{cmdReadStatus}, st[:])
	return st[0], err
}

// waitReady polls the status register until WIP clears or timeout elapses. It
// yields the processor also if it never sleeps, as the chip was done within the
// first polls: nothing preempts a goroutine on bare metal, so one that writes in
// a loop would run alone.
func (n *NOR) waitReady(timeout time.Duration) error {
	now, sleep := n.Now, n.Sleep
	if now == nil {
		now = time.Now
	}
	if sleep == nil {
		sleep = time.Sleep
	}
	runtime.Gosched()
	deadline := now().Add(timeout)
	wait := minPoll
	for polls := 0; ; polls++ {
		st, err := n.status()
		if err != nil {
			return err
		}
		if st&statusWIP == 0 {
			return nil
		}
		if now().After(deadline) {
			return ErrTimeout
		}
		if polls >= spinPolls {
			sleep(wait)
			wait = min(wait*2, maxPoll)
		}
	}
}

func (n *NOR) check(addr int64, size int) error {
	if addr < 0 || size < 0 || addr+int64(size) > n.Size {
		return fmt.Errorf("%w: addr=%d size=%d", ErrOutOfRange, addr, size)
	}
	return nil
}

func appendAddr(cmd []byte, addr int64) []byte {
	return append(cmd, byte(addr>>24), byte(addr>>16), byte(addr>>8), byte(addr))
}
