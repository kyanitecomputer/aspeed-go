// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package spi

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"src.kyanite.computer/aspeed-go/reg"
)

// The AST2500 firmware SPI controller (FMC, datasheet chapter 13).
const (
	// AST2500FMCBase is the register base of the FMC. The host SPI
	// controllers SPI1 and SPI2 are other blocks, which this driver refuses.
	AST2500FMCBase uint32 = 0x1e620000

	// AST2500FMCWindow is the AHB address of the flash windows of the FMC.
	AST2500FMCWindow uint32 = 0x2000_0000

	// NumFMCCS is the number of chip selects of the FMC.
	NumFMCCS = 3
)

// FMC register offsets.
const (
	fmcCEType   = 0x00 // FMC00: bits 16+n enable writes to CEn
	fmcStatus   = 0x08 // FMC08: interrupt control and status
	fmcCE0Ctl   = 0x10 // FMC10..FMC18: CE control
	fmcSegment0 = 0x30 // FMC30..FMC38: CE address decoding range
	fmcDMACtl   = 0x80
	fmcDMAFlash = 0x84
	fmcDMADRAM  = 0x88
	fmcDMALen   = 0x8c
	fmcDMASum   = 0x90
	fmcCmdFlt   = 0xa0 // FMCA0: write command filter control
	fmcAddrFlt  = 0xa4 // FMCA4: write address filter control
)

// FMC register fields.
const (
	ceWriteShift = 16 // FMC00: CE0 default write type, one bit per CE

	statusAbort     = 1 << 10 // FMC08: command abort status, write 1 to clear
	statusProtected = 1 << 9  // FMC08: write address protected status
	statusDMADone   = 1 << 11

	ctlCEInactive = 0xf << 24 // FMC10: CE# inactive pulse width
	ctlClockShift = 8         // FMC10: SPI clock selection
	ctlClockMask  = 0xf << ctlClockShift
	ctlStop       = 1 << 2 // end the command by raising CE#
	ctlUserMode   = 0x3

	dmaEnable   = 1 << 0
	dmaSumOnly  = 1 << 2
	filterOn    = 1 << 0 // FMCA0: write command filter enabled
	filterModes = 5      // FMCA4 holds the mode of five address filters
	dramScratch = 0x8000_0000

	cmdRead4 = 0x13 // READ with a 4-byte address
)

// Errors returned by [FMC].
var (
	// ErrUserModeDisabled reports that a write filter is on, which turns the
	// controller's user mode off (datasheet, FMCA0 and FMCA4).
	ErrUserModeDisabled = errors.New("spi: write filter on, user mode disabled")
	// ErrWriteLocked reports that FMC00 would not take the write enable.
	ErrWriteLocked = errors.New("spi: CE write enable is locked")
	// ErrAborted reports a command the controller aborted or found write
	// protected (FMC08 bits 10 and 9).
	ErrAborted = errors.New("spi: command aborted by the controller")
	// ErrDMATimeout reports a DMA checksum that did not finish.
	ErrDMATimeout = errors.New("spi: DMA timeout")
	// ErrConfig reports an unusable [FMCConfig].
	ErrConfig = errors.New("spi: invalid config")
)

// Registers is 32-bit register access. The default reads and writes physical
// memory; tests and models substitute their own.
type Registers interface {
	// Read returns the register at addr.
	Read(addr uint32) uint32
	// Write stores val in the register at addr.
	Write(addr, val uint32)
}

// Memory is byte access to the flash windows, which is how user mode clocks
// bytes in and out.
type Memory interface {
	// Read8 returns the byte at the AHB address addr.
	Read8(addr uint32) uint8
	// Write8 stores b at the AHB address addr.
	Write8(addr uint32, b uint8)
}

type mmio struct{}

func (mmio) Read(addr uint32) uint32 { return reg.Read(addr) }

func (mmio) Write(addr, val uint32) { reg.Write(addr, val) }

func (mmio) Read8(addr uint32) uint8 { return reg.Read8(uintptr(addr)) }

func (mmio) Write8(addr uint32, b uint8) { reg.Write8(uintptr(addr), b) }

// Defaults of [FMCConfig].
const (
	defaultDMATimeout = 5 * time.Second
	defaultPoll       = 50 * time.Microsecond
	readChunk         = 4096
	maxDMA            = 32 << 20 // FMC8C counts 4 bytes to 32 MiB
)

// FMCConfig configures an [FMC].
type FMCConfig struct {
	// Base is the register base, [AST2500FMCBase]. With the default
	// register access it must be that, so that the host SPI controllers
	// cannot be reached by a wrong address.
	Base uint32
	// Window is the AHB address of the flash windows, [AST2500FMCWindow].
	Window uint32
	// UserClock is the FMC10 clock selection user mode commands run at, 0 to
	// 15 as in the datasheet; 0 is HCLK/16. The read setting of the loader
	// is calibrated for fast dual reads, which the commands do not need.
	UserClock uint8
	// NoFilters says that the controller has no write filters and does not report
	// their aborts, as the one of the AST2400, which is otherwise used like that
	// of the AST2500.
	NoFilters bool
	// Registers overrides register access, for tests and models.
	Registers Registers
	// Memory overrides access to the flash windows, for tests and models.
	Memory Memory
	// Now overrides the clock the DMA timeout runs on.
	Now func() time.Time
	// Sleep overrides the wait between polls of a DMA.
	Sleep func(time.Duration)
	// DMATimeout bounds a DMA checksum of one mebibyte; longer ones get
	// proportionally more.
	DMATimeout time.Duration
}

// DefaultFMCConfig returns the configuration of the AST2500 FMC with user
// commands at HCLK/16.
func DefaultFMCConfig() FMCConfig {
	return FMCConfig{
		Base:       AST2500FMCBase,
		Window:     AST2500FMCWindow,
		DMATimeout: defaultDMATimeout,
	}
}

// Normalize fills defaults and reports whether the configuration is usable.
func (c *FMCConfig) Normalize() error {
	if c.Base == 0 {
		c.Base = AST2500FMCBase
	}
	if c.Window == 0 {
		c.Window = AST2500FMCWindow
	}
	if c.DMATimeout <= 0 {
		c.DMATimeout = defaultDMATimeout
	}
	if c.UserClock > 15 {
		return fmt.Errorf("%w: clock selection %d", ErrConfig, c.UserClock)
	}
	if c.Registers == nil && c.Base != AST2500FMCBase {
		return fmt.Errorf("%w: base %#x is not the FMC", ErrConfig, c.Base)
	}
	if c.Registers == nil {
		c.Registers = mmio{}
	}
	if c.Memory == nil {
		c.Memory = mmio{}
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Sleep == nil {
		c.Sleep = time.Sleep
	}
	return nil
}

// Protection is what the loader left of the write protection of the FMC.
type Protection struct {
	// CEWrite tells for each CE whether writes are enabled by default
	// (FMC00 bits 18:16). A loader clears them.
	CEWrite [NumFMCCS]bool
	// CommandFilter and AddressFilter tell whether the write command filter
	// and any write address filter is on. Either turns user mode off.
	CommandFilter bool
	AddressFilter bool
}

// FMC is the AST2500 firmware SPI controller. At rest every CE keeps the read
// mode the loader set, in which the CPU executes in place from CE0; a command
// switches one CE to user mode for its length and restores it. The write
// enable of the CE is on for the same time only, so that a stray AHB write to
// a flash window between commands is not a page program.
//
// The AST2500 turns user mode off while a write filter is on, in which case
// every command fails with [ErrUserModeDisabled].
type FMC struct {
	cfg FMCConfig
	// mu serializes commands: the CE control, FMC00 and the status are
	// shared by all CEs.
	mu      sync.Mutex
	devices [NumFMCCS]FMCDevice
	prot    Protection
}

// FMCDevice is one chip select of an [FMC].
type FMCDevice struct {
	ctl *FMC
	// CS is the chip select, 0 to 2.
	CS int
	// WindowBase is the AHB address of the CE's decode window.
	WindowBase uint32
	// WindowSize is the size of the decode window, 0 if the CE is disabled.
	WindowSize int64
}

// NewFMC reads the segments and the protection state of the controller and
// clears stale abort flags. It leaves every register as it found it.
func NewFMC(cfg FMCConfig) (*FMC, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	f := &FMC{cfg: cfg}
	for cs := range NumFMCCS {
		start, size, _ := SegmentDecode(AST2500, f.read(fmcSegment0+uint32(cs)*4))
		f.devices[cs] = FMCDevice{ctl: f, CS: cs, WindowBase: cfg.Window + uint32(start), WindowSize: size}
	}
	ceType := f.read(fmcCEType)
	for cs := range NumFMCCS {
		f.prot.CEWrite[cs] = ceType>>(ceWriteShift+cs)&1 != 0
	}
	if !cfg.NoFilters {
		f.readFilters()
		f.write(fmcStatus, statusAbort|statusProtected)
	}
	return f, nil
}

func (f *FMC) readFilters() {
	f.prot.CommandFilter = f.read(fmcCmdFlt)&filterOn != 0
	addr := f.read(fmcAddrFlt)
	for i := range filterModes {
		if addr>>(2*i+1)&1 != 0 {
			f.prot.AddressFilter = true
		}
	}
}

func (f *FMC) read(off uint32) uint32 { return f.cfg.Registers.Read(f.cfg.Base + off) }

func (f *FMC) write(off, val uint32) { f.cfg.Registers.Write(f.cfg.Base+off, val) }

// Protection returns the write protection state found when the controller was
// opened.
func (f *FMC) Protection() Protection {
	return f.prot
}

// Device returns chip select cs, whose window may be empty.
func (f *FMC) Device(cs int) (*FMCDevice, error) {
	if cs < 0 || cs >= NumFMCCS {
		return nil, ErrInvalidCS
	}
	return &f.devices[cs], nil
}

// WindowSizeBytes returns the size of the CE's decode window.
func (d *FMCDevice) WindowSizeBytes() int64 {
	return d.WindowSize
}

// Command issues one user-mode SPI transaction: it clocks out every byte of
// tx (opcode, address, and any write data) and then clocks in len(rx) reply
// bytes. The CE returns to the read mode it was in, and the write enable to
// its state.
func (d *FMCDevice) Command(tx, rx []byte) error {
	f := d.ctl
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prot.CommandFilter || f.prot.AddressFilter {
		return ErrUserModeDisabled
	}
	return d.transact(tx, rx)
}

// transact runs a command with f.mu held.
func (d *FMCDevice) transact(tx, rx []byte) error {
	f := d.ctl
	if d.WindowSize == 0 {
		return ErrBadSegment
	}
	ctl := fmcCE0Ctl + uint32(d.CS)*4
	ceType := f.read(fmcCEType)
	saved := f.read(ctl)

	enabled := ceType | 1<<(ceWriteShift+d.CS)
	f.write(fmcCEType, enabled)
	if f.read(fmcCEType)&(1<<(ceWriteShift+d.CS)) == 0 {
		f.write(fmcCEType, ceType)
		return ErrWriteLocked
	}

	// Single bit I/O, no read command: the bytes go out as they are written.
	user := saved&ctlCEInactive | uint32(f.cfg.UserClock)<<ctlClockShift | ctlUserMode
	f.write(ctl, user|ctlStop)
	f.write(ctl, user&^ctlStop)
	_ = f.read(ctl)
	for _, b := range tx {
		f.cfg.Memory.Write8(d.WindowBase, b)
	}
	for i := range rx {
		rx[i] = f.cfg.Memory.Read8(d.WindowBase)
	}
	f.write(ctl, user|ctlStop)
	f.write(ctl, saved)
	f.write(fmcCEType, ceType)

	if !f.cfg.NoFilters && f.read(fmcStatus)&(statusAbort|statusProtected) != 0 {
		f.write(fmcStatus, statusAbort|statusProtected)
		return ErrAborted
	}
	return nil
}

// ReadWindow reads len(dst) bytes at the device offset off with user-mode
// reads that carry a 4-byte address. The memory-mapped window cannot reach
// above 16 MiB while the loader keeps the 3-byte address mode, and the 4-byte
// opcode works in either mode of the chip, which is never switched.
func (d *FMCDevice) ReadWindow(dst []byte, off int64) error {
	if off < 0 || off+int64(len(dst)) > d.WindowSize {
		return fmt.Errorf("spi: read %#x+%d outside the %#x byte window of CE%d", off, len(dst), d.WindowSize, d.CS)
	}
	for len(dst) > 0 {
		n := min(len(dst), readChunk)
		a := uint32(off)
		tx := [5]byte{cmdRead4, byte(a >> 24), byte(a >> 16), byte(a >> 8), byte(a)}
		if err := d.Command(tx[:], dst[:n]); err != nil {
			return err
		}
		dst = dst[n:]
		off += int64(n)
	}
	return nil
}

// Checksum returns the sum of the 32-bit words of the n bytes at the device
// offset off, which the DMA engine adds up in the read mode the CE is in,
// without moving data. Both must be multiples of 4, and the range must lie in
// the window. It does not use user mode, so it works with a write filter on.
func (d *FMCDevice) Checksum(off int64, n int) (uint32, error) {
	if off < 0 || n <= 0 || n > maxDMA || off%4 != 0 || n%4 != 0 || off+int64(n) > d.WindowSize {
		return 0, fmt.Errorf("spi: checksum of %#x+%d is not word aligned inside the window of CE%d", off, n, d.CS)
	}
	f := d.ctl
	f.mu.Lock()
	defer f.mu.Unlock()
	f.write(fmcDMAFlash, d.WindowBase+uint32(off))
	f.write(fmcDMADRAM, dramScratch)
	f.write(fmcDMALen, uint32(n-4))
	f.write(fmcDMACtl, dmaEnable|dmaSumOnly)
	limit := f.cfg.DMATimeout * time.Duration(1+n>>20)
	deadline := f.cfg.Now().Add(limit)
	var err error
	for f.read(fmcStatus)&statusDMADone == 0 {
		if f.cfg.Now().After(deadline) {
			err = ErrDMATimeout
			break
		}
		f.cfg.Sleep(defaultPoll)
	}
	sum := f.read(fmcDMASum)
	f.write(fmcDMACtl, 0)
	return sum, err
}
