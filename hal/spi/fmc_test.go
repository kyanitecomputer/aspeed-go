// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package spi_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"testing/synctest"

	"src.kyanite.computer/aspeed-go/hal/flash"
	"src.kyanite.computer/aspeed-go/hal/spi"
	"src.kyanite.computer/aspeed-go/hal/spinor"
	"src.kyanite.computer/aspeed-go/hal/spinor/spinortest"
)

const chipSize = 64 << 20

func setup(t *testing.T) (*fmcModel, *spinortest.Chip, *spi.FMCDevice) {
	t.Helper()
	chip := spinortest.Erased(spinortest.MicronMT25QL512(), chipSize)
	m := newModel(chip)
	cfg := spi.DefaultFMCConfig()
	cfg.Registers, cfg.Memory = m, m
	f, err := spi.NewFMC(cfg)
	if err != nil {
		t.Fatal(err)
	}
	d, err := f.Device(0)
	if err != nil {
		t.Fatal(err)
	}
	return m, chip, d
}

func TestNewFMCReadsTheSegments(t *testing.T) {
	m, _, _ := setup(t)
	cfg := spi.DefaultFMCConfig()
	cfg.Registers, cfg.Memory = m, m
	f, err := spi.NewFMC(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for cs, want := range []struct {
		base uint32
		size int64
	}{{window, 128 << 20}, {window + 128<<20, 32 << 20}, {window + 160<<20, 32 << 20}} {
		d, err := f.Device(cs)
		if err != nil {
			t.Fatal(err)
		}
		if d.WindowBase != want.base || d.WindowSize != want.size {
			t.Errorf("CE%d window = %#x+%#x, want %#x+%#x", cs, d.WindowBase, d.WindowSize, want.base, want.size)
		}
	}
	if _, err := f.Device(3); !errors.Is(err, spi.ErrInvalidCS) {
		t.Errorf("Device(3) error = %v", err)
	}
	if p := f.Protection(); p.CommandFilter || p.AddressFilter || p.CEWrite[0] {
		t.Errorf("Protection = %+v", p)
	}
}

func TestNewFMCClearsStaleAborts(t *testing.T) {
	m := newModel(spinortest.Erased(spinortest.MicronMT25QL512(), chipSize))
	m.regs[offStatus] = 1<<10 | 1<<9
	cfg := spi.DefaultFMCConfig()
	cfg.Registers, cfg.Memory = m, m
	if _, err := spi.NewFMC(cfg); err != nil {
		t.Fatal(err)
	}
	if m.regs[offStatus] != 0 {
		t.Errorf("FMC08 = %#x", m.regs[offStatus])
	}
}

func TestNewFMCSeesTheFilters(t *testing.T) {
	tests := []struct {
		name      string
		cmd, addr uint32
		wantCmd   bool
		wantAddr  bool
	}{
		{"none", 0, 0, false, false},
		{"command filter", 1, 0, true, false},
		{"address filter 3 enabling writes", 0, 0b10 << 4, false, true},
		{"address filter 5 disabling writes", 0, 0b11 << 8, false, true},
		{"mode NOP", 0, 0b01 << 2, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newModel(spinortest.Erased(spinortest.MicronMT25QL512(), chipSize))
			m.regs[offCmdFlt], m.regs[offAddrFlt] = tt.cmd, tt.addr
			cfg := spi.DefaultFMCConfig()
			cfg.Registers, cfg.Memory = m, m
			f, err := spi.NewFMC(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if p := f.Protection(); p.CommandFilter != tt.wantCmd || p.AddressFilter != tt.wantAddr {
				t.Errorf("Protection = %+v", p)
			}
		})
	}
}

func TestFMCConfigRefusesAnotherController(t *testing.T) {
	for _, base := range []uint32{0x1e630000, 0x1e631000, 0x1e620100} {
		cfg := spi.DefaultFMCConfig()
		cfg.Base = base
		if _, err := spi.NewFMC(cfg); !errors.Is(err, spi.ErrConfig) {
			t.Errorf("base %#x: error = %v, want ErrConfig", base, err)
		}
	}
	cfg := spi.DefaultFMCConfig()
	cfg.UserClock = 16
	if _, err := spi.NewFMC(cfg); !errors.Is(err, spi.ErrConfig) {
		t.Errorf("clock 16: error = %v", err)
	}
}

func TestCommandReadsTheIDAndRestoresTheRegisters(t *testing.T) {
	m, _, d := setup(t)
	before := maps(m)
	var id [3]byte
	if err := d.Command([]byte{0x9f}, id[:]); err != nil {
		t.Fatal(err)
	}
	if id != [3]byte{0x20, 0xba, 0x20} {
		t.Errorf("ID = %x", id)
	}
	if got := maps(m); !slices.Equal(got, before) {
		t.Errorf("registers differ after the command:\n got %x\nwant %x", got, before)
	}
	if m.regs[offCE0Ctl] != fstartCE0 {
		t.Errorf("FMC10 = %#x, want the loader's read mode %#x", m.regs[offCE0Ctl], uint32(fstartCE0))
	}
}

// maps returns the registers that must not change over a command.
func maps(m *fmcModel) []uint32 {
	return []uint32{m.regs[offCEType], m.regs[offCE0Ctl], m.regs[offStatus]}
}

func TestWriteEnableIsOnOnlyDuringACommand(t *testing.T) {
	m, _, d := setup(t)
	if err := d.Command([]byte{0x06}, nil); err != nil {
		t.Fatal(err)
	}
	if len(m.ceTypeWrites) != 2 || m.ceTypeWrites[0]&(1<<16) == 0 || m.ceTypeWrites[1]&(1<<16) != 0 {
		t.Errorf("FMC00 writes = %#x, want enable then restore", m.ceTypeWrites)
	}
	if m.regs[offCEType]&(1<<16) != 0 {
		t.Error("CE0 left write enabled")
	}
	if m.strayWrites != 0 {
		t.Errorf("%d window writes outside user mode", m.strayWrites)
	}
}

func TestCommandWithoutTheWriteEnableReadsNothing(t *testing.T) {
	m, _, d := setup(t)
	m.ceTypeLocked = true
	var id [3]byte
	err := d.Command([]byte{0x9f}, id[:])
	if !errors.Is(err, spi.ErrWriteLocked) {
		t.Errorf("error = %v, want ErrWriteLocked", err)
	}
	if m.windowAccesses != 0 {
		t.Errorf("%d window accesses without the write enable", m.windowAccesses)
	}
	if m.regs[offCE0Ctl] != fstartCE0 {
		t.Errorf("FMC10 = %#x", m.regs[offCE0Ctl])
	}
}

func TestFiltersTurnUserModeOff(t *testing.T) {
	m := newModel(spinortest.Erased(spinortest.MicronMT25QL512(), chipSize))
	m.regs[offAddrFlt] = 0b10
	cfg := spi.DefaultFMCConfig()
	cfg.Registers, cfg.Memory = m, m
	f, err := spi.NewFMC(cfg)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := f.Device(0)
	if err := d.Command([]byte{0x9f}, make([]byte, 3)); !errors.Is(err, spi.ErrUserModeDisabled) {
		t.Errorf("error = %v, want ErrUserModeDisabled", err)
	}
	if m.windowAccesses != 0 || len(m.ceTypeWrites) != 0 {
		t.Error("the driver touched the controller")
	}
}

func TestWithoutFiltersTheirRegistersDoNotCount(t *testing.T) {
	m := newModel(spinortest.Erased(spinortest.MicronMT25QL512(), chipSize))
	m.regs[offCmdFlt], m.regs[offAddrFlt] = 0xffffffff, 0xffffffff
	cfg := spi.DefaultFMCConfig()
	cfg.Registers, cfg.Memory, cfg.NoFilters = m, m, true
	m.noFilters, m.regs[offStatus] = true, 0x600 // other flags on the AST2400
	f, err := spi.NewFMC(cfg)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := f.Device(0)
	var id [3]byte
	if err := d.Command([]byte{0x9f}, id[:]); err != nil || id != [3]byte{0x20, 0xba, 0x20} {
		t.Errorf("Command = %v, ID %x", err, id)
	}
}

func TestAbortedCommandIsReportedAndCleared(t *testing.T) {
	m, _, d := setup(t)
	m.regs[offStatus] = 1 << 10
	if err := d.Command([]byte{0x9f}, make([]byte, 3)); !errors.Is(err, spi.ErrAborted) {
		t.Errorf("error = %v, want ErrAborted", err)
	}
	if m.regs[offStatus] != 0 {
		t.Errorf("FMC08 = %#x", m.regs[offStatus])
	}
	if err := d.Command([]byte{0x9f}, make([]byte, 3)); err != nil {
		t.Errorf("next command: %v", err)
	}
}

func TestDisabledSegmentIsNotUsed(t *testing.T) {
	m := newModel(spinortest.Erased(spinortest.MicronMT25QL512(), chipSize))
	m.regs[offSeg0+8] = 0x60600000
	cfg := spi.DefaultFMCConfig()
	cfg.Registers, cfg.Memory = m, m
	f, err := spi.NewFMC(cfg)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := f.Device(2)
	if d.WindowSize != 0 {
		t.Fatalf("window size %d", d.WindowSize)
	}
	if err := d.Command([]byte{0x9f}, make([]byte, 3)); !errors.Is(err, spi.ErrBadSegment) {
		t.Errorf("error = %v", err)
	}
}

func TestReadWindowReachesAboveSixteenMiB(t *testing.T) {
	m, chip, d := setup(t)
	want := []byte("above the 3-byte address range")
	copy(chip.Data()[40<<20+5:], want)
	got := make([]byte, len(want))
	if err := d.ReadWindow(got, 40<<20+5); err != nil || !bytes.Equal(got, want) {
		t.Fatalf("ReadWindow = %q, %v", got, err)
	}
	if v := chip.Violations(); len(v) != 0 {
		t.Errorf("chip violations: %v", v)
	}
	if got := m.commands[len(m.commands)-1]; got[0] != 0x13 || len(got) != 5 {
		t.Errorf("read command = %x, want the 4-byte READ", got)
	}
}

func TestReadWindowChunksAndChecksBounds(t *testing.T) {
	_, chip, d := setup(t)
	data := chip.Data()
	for i := range 10000 {
		data[chipSize-10000+i] = byte(i * 7)
	}
	got := make([]byte, 10000)
	if err := d.ReadWindow(got, chipSize-10000); err != nil || !bytes.Equal(got, data[chipSize-10000:]) {
		t.Fatalf("ReadWindow: %v", err)
	}
	if err := d.ReadWindow(got, 128<<20-100); err == nil {
		t.Error("a read past the window was allowed")
	}
	if err := d.ReadWindow(got[:1], -1); err == nil {
		t.Error("a negative offset was allowed")
	}
}

func TestChecksum(t *testing.T) {
	m, chip, d := setup(t)
	data := chip.Data()
	var want uint32
	for i := range 4096 {
		data[0x1000+i] = byte(i*13 + 1)
	}
	for i := 0; i < 4096; i += 4 {
		want += binary.LittleEndian.Uint32(data[0x1000+i:])
	}
	got, err := d.Checksum(0x1000, 4096)
	if err != nil || got != want {
		t.Errorf("Checksum = %#x, %v; want %#x", got, err, want)
	}
	if m.regs[offDMACtl] != 0 {
		t.Errorf("DMA left running: %#x", m.regs[offDMACtl])
	}
	if m.regs[offDMAFlsh] != window+0x1000 || m.regs[offDMALen] != 4092 {
		t.Errorf("DMA programmed with %#x, %d", m.regs[offDMAFlsh], m.regs[offDMALen])
	}
	if m.windowAccesses != 0 {
		t.Error("the checksum used the window")
	}
}

func TestChecksumRefuses(t *testing.T) {
	_, _, d := setup(t)
	for _, tt := range []struct {
		off int64
		n   int
	}{{1, 4}, {0, 3}, {0, 0}, {-4, 4}, {0, 33 << 20}, {128<<20 - 4, 8}} {
		if _, err := d.Checksum(tt.off, tt.n); err == nil {
			t.Errorf("Checksum(%d, %d) was allowed", tt.off, tt.n)
		}
	}
}

func TestChecksumTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, _, d := setup(t)
		m.dmaStuck = true
		if _, err := d.Checksum(0, 4096); !errors.Is(err, spi.ErrDMATimeout) {
			t.Errorf("error = %v, want ErrDMATimeout", err)
		}
		if m.regs[offDMACtl] != 0 {
			t.Error("a stuck DMA was left enabled")
		}
	})
}

// TestStoreOverTheController runs the NOR driver over the controller model:
// what the board does, down to the register writes.
func TestStoreOverTheController(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, chip, d := setup(t)
		cfg := spinor.DefaultConfig()
		cfg.Bus = d
		cfg.Size = chipSize
		cfg.EraseSize = spinor.BlockEraseSize
		cfg.Writable = flash.Region{Base: chipSize - 2<<20, Size: 2 << 20}
		n, err := spinor.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		boot := bytes.Clone(chip.Data()[:16<<20])
		want := bytes.Repeat([]byte("scree"), 1000)
		addr := int64(chipSize - 2<<20 + 64<<10 + 3)
		if _, err := n.WriteAt(want, addr); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, len(want))
		if _, err := n.ReadAt(got, addr); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("read back: %v", err)
		}
		if err := n.EraseBlock(chipSize - 2<<20 + 64<<10); err != nil {
			t.Fatal(err)
		}
		if m.strayWrites != 0 {
			t.Errorf("%d stray window writes", m.strayWrites)
		}
		if m.regs[offCEType]&(7<<16) != 0 || m.regs[offCE0Ctl] != fstartCE0 {
			t.Errorf("registers not restored: FMC00 %#x FMC10 %#x", m.regs[offCEType], m.regs[offCE0Ctl])
		}
		if !bytes.Equal(boot, chip.Data()[:16<<20]) {
			t.Error("the boot area changed")
		}
		if v := chip.Violations(); len(v) != 0 {
			t.Errorf("chip violations: %v", v)
		}
	})
}
