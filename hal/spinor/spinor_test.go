// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package spinor_test

import (
	"bytes"
	"errors"
	"runtime"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"src.kyanite.computer/aspeed-go/hal/flash"
	"src.kyanite.computer/aspeed-go/hal/spinor"
	"src.kyanite.computer/aspeed-go/hal/spinor/spinortest"
)

const (
	chipSize = 64 << 20
	// storeBase is where a store sits at the top of the MJ11 chip.
	storeBase = chipSize - 2<<20
)

func newChip() *spinortest.Chip {
	return spinortest.Erased(spinortest.MicronMT25QL512(), chipSize)
}

func storeConfig(c *spinortest.Chip) spinor.Config {
	cfg := spinor.DefaultConfig()
	cfg.Bus = c
	cfg.Size = chipSize
	cfg.EraseSize = spinor.BlockEraseSize
	cfg.Writable = flash.Region{Base: storeBase, Size: 2 << 20}
	return cfg
}

func TestNewIdentifiesTheChip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n, err := spinor.New(storeConfig(newChip()))
		if err != nil {
			t.Fatal(err)
		}
		if got := n.Info(); got.Name != "MT25QL512ABB" || got.Size != chipSize || !got.FlagStatus {
			t.Errorf("Info = %+v", got)
		}
		if g := n.Geometry(); g.TotalSize != chipSize || g.EraseBlockSize != 64<<10 || g.PageSize != 256 {
			t.Errorf("Geometry = %+v", g)
		}
	})
}

func TestNewDetectsSize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := storeConfig(newChip())
		cfg.Size = 0
		n, err := spinor.New(cfg)
		if err != nil || n.Size != chipSize {
			t.Fatalf("New: size %d, %v", n.Size, err)
		}
	})
}

func TestNewRefuses(t *testing.T) {
	unlisted := spinortest.MicronMT25QL512()
	unlisted.ID = [3]byte{0x9d, 0x60, 0x19}

	tests := []struct {
		name  string
		chip  func() *spinortest.Chip
		tweak func(*spinor.Config)
		want  error
	}{
		{"board bigger than the chip", func() *spinortest.Chip {
			c := spinortest.MicronMT25QL512()
			c.ID = [3]byte{0x20, 0xba, 0x19}
			return spinortest.Erased(c, 32<<20)
		}, nil, spinor.ErrGeometry},
		{"nothing answers", func() *spinortest.Chip {
			c := spinortest.MicronMT25QL512()
			c.ID = [3]byte{0xff, 0xff, 0xff}
			return spinortest.Erased(c, chipSize)
		}, nil, spinor.ErrNoDevice},
		{"bus stuck low", func() *spinortest.Chip {
			c := spinortest.MicronMT25QL512()
			c.ID = [3]byte{}
			return spinortest.Erased(c, chipSize)
		}, nil, spinor.ErrNoDevice},
		{"unlisted chip without SFDP", func() *spinortest.Chip {
			c := spinortest.Erased(unlisted, chipSize)
			c.SetSFDP(nil)
			return c
		}, nil, spinor.ErrUnknownChip},
		{"ID and SFDP disagree", func() *spinortest.Chip {
			c := newChip()
			c.SetSFDP(spinortest.SFDPTable(32 << 20))
			return c
		}, nil, spinor.ErrGeometry},
		{"region past the chip", newChip, func(c *spinor.Config) {
			c.Writable = flash.Region{Base: chipSize - 64<<10, Size: 128 << 10}
		}, spinor.ErrConfig},
		{"region off the erase blocks", newChip, func(c *spinor.Config) {
			c.Writable.Base += 4096
		}, spinor.ErrConfig},
		{"odd erase size", newChip, func(c *spinor.Config) { c.EraseSize = 8192 }, spinor.ErrConfig},
		{"odd page size", newChip, func(c *spinor.Config) { c.PageSize = 100 }, spinor.ErrConfig},
		{"no bus", newChip, func(c *spinor.Config) { c.Bus = nil }, spinor.ErrConfig},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := storeConfig(tt.chip())
				if tt.tweak != nil {
					tt.tweak(&cfg)
				}
				if _, err := spinor.New(cfg); !errors.Is(err, tt.want) {
					t.Errorf("New error = %v, want %v", err, tt.want)
				}
			})
		})
	}
}

func TestNewUsesSFDPForAnUnlistedChip(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := spinortest.MicronMT25QL512()
		c.ID = [3]byte{0x20, 0xbb, 0x20}
		cfg := storeConfig(spinortest.Erased(c, chipSize))
		n, err := spinor.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if got := n.Info(); got.Name != "SFDP" || got.Size != chipSize || !got.FlagStatus {
			t.Errorf("Info = %+v", got)
		}
	})
}

func TestWriteAndEraseInsideTheRegion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chip := newChip()
		n, err := spinor.New(storeConfig(chip))
		if err != nil {
			t.Fatal(err)
		}
		// Crosses two page boundaries, and starts in the middle of a page.
		want := bytes.Repeat([]byte{0xa5, 0x5a, 0x0f}, 200)
		addr := int64(storeBase + 64<<10 + 100)
		if w, err := n.WriteAt(want, addr); err != nil || w != len(want) {
			t.Fatalf("WriteAt = %d, %v", w, err)
		}
		got := make([]byte, len(want))
		if _, err := n.ReadAt(got, addr); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("ReadAt = %v, data equal %v", err, bytes.Equal(got, want))
		}
		if err := n.EraseBlock(storeBase + 64<<10); err != nil {
			t.Fatal(err)
		}
		if _, err := n.ReadAt(got, addr); err != nil || !bytes.Equal(got, bytes.Repeat([]byte{0xff}, len(got))) {
			t.Fatalf("after erase: %v, % x", err, got[:8])
		}
		if v := chip.Violations(); len(v) != 0 {
			t.Errorf("the driver broke the chip's rules: %v", v)
		}
		for _, op := range chip.Ops() {
			if op.Addr < storeBase {
				t.Errorf("op below the region: %+v", op)
			}
		}
	})
}

func TestNothingGoesOutsideTheRegion(t *testing.T) {
	end := int64(chipSize)
	tests := []struct {
		name  string
		write func(*spinor.NOR) error
	}{
		{"program below", func(n *spinor.NOR) error { _, err := n.WriteAt([]byte{0}, storeBase-1); return err }},
		{"program across the start", func(n *spinor.NOR) error { _, err := n.WriteAt(make([]byte, 16), storeBase-8); return err }},
		{"program across the end", func(n *spinor.NOR) error { _, err := n.WriteAt(make([]byte, 16), end-8); return err }},
		{"program in the boot area", func(n *spinor.NOR) error { _, err := n.WriteAt([]byte{0}, 0); return err }},
		{"erase the boot block", func(n *spinor.NOR) error { return n.EraseBlock(0) }},
		{"erase below", func(n *spinor.NOR) error { return n.EraseBlock(storeBase - 64<<10) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				chip := newChip()
				n, err := spinor.New(storeConfig(chip))
				if err != nil {
					t.Fatal(err)
				}
				before := chip.Ops()
				err = tt.write(n)
				if !errors.Is(err, spinor.ErrNotWritable) && !errors.Is(err, spinor.ErrOutOfRange) {
					t.Errorf("error = %v, want ErrNotWritable", err)
				}
				if got := chip.Ops(); len(got) != len(before) {
					t.Errorf("the chip saw %d programs or erases", len(got)-len(before))
				}
			})
		})
	}
}

func TestReadOnlyWithoutARegion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chip := newChip()
		cfg := storeConfig(chip)
		cfg.Writable = flash.Region{}
		n, err := spinor.New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := n.WriteAt([]byte{1}, storeBase); !errors.Is(err, spinor.ErrNotWritable) {
			t.Errorf("WriteAt error = %v", err)
		}
		if err := n.EraseBlock(storeBase); !errors.Is(err, spinor.ErrNotWritable) {
			t.Errorf("EraseBlock error = %v", err)
		}
		if _, err := n.ReadAt(make([]byte, 8), 0); err != nil {
			t.Errorf("ReadAt: %v", err)
		}
	})
}

func TestLiteralNORWritesAnywhere(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chip := newChip()
		n := &spinor.NOR{Bus: chip, Size: chipSize}
		if err := n.Init(); err != nil {
			t.Fatal(err)
		}
		if _, err := n.WriteAt([]byte{0x12}, 0x1000); err != nil {
			t.Errorf("WriteAt: %v", err)
		}
		if err := n.EraseBlock(0x2000); err != nil {
			t.Errorf("EraseBlock: %v", err)
		}
	})
}

func TestBusyChipIsWaitedFor(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chip := newChip()
		n, err := spinor.New(storeConfig(chip))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		if err := n.EraseBlock(storeBase); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took < 150*time.Millisecond {
			t.Errorf("erase returned after %v, the chip needs 150 ms", took)
		}
		if v := chip.Violations(); len(v) != 0 {
			t.Errorf("the driver spoke to a busy chip: %v", v)
		}
	})
}

// TestWriterYields: a writer lets others run also if the chip is done before it
// is asked, as an emulated one is.
func TestWriterYields(t *testing.T) {
	defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))
	cfg := spinortest.MicronMT25QL512()
	cfg.ProgramTime, cfg.EraseTime64K = 0, 0
	n, err := spinor.New(storeConfig(spinortest.Erased(cfg, chipSize)))
	if err != nil {
		t.Fatal(err)
	}
	for name, op := range map[string]func() error{
		"program": func() error { _, err := n.WriteAt([]byte{0}, storeBase); return err },
		"erase":   func() error { return n.EraseBlock(storeBase) },
	} {
		// One yield is no promise: every 61st time the scheduler looks at the
		// global queue first, and finds the writer there.
		var ran atomic.Bool
		go ran.Store(true)
		for range 10 {
			if err := op(); err != nil {
				t.Fatal(err)
			}
			if ran.Load() {
				break
			}
		}
		if !ran.Load() {
			t.Errorf("%s: no other goroutine ran", name)
		}
	}
}

func TestStuckChipTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := spinortest.MicronMT25QL512()
		cfg.EraseTime64K = time.Hour
		cfg.ProgramTime = time.Hour
		n, err := spinor.New(storeConfig(spinortest.Erased(cfg, chipSize)))
		if err != nil {
			t.Fatal(err)
		}
		if err := n.EraseBlock(storeBase); !errors.Is(err, spinor.ErrEraseFail) || !errors.Is(err, spinor.ErrTimeout) {
			t.Errorf("EraseBlock error = %v", err)
		}
		// The chip is still busy, and does not latch a write enable.
		if _, err := n.WriteAt([]byte{0}, storeBase+1<<20); !errors.Is(err, spinor.ErrWriteEnable) {
			t.Errorf("WriteAt on a busy chip error = %v", err)
		}
		n, err = spinor.New(storeConfig(spinortest.Erased(cfg, chipSize)))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := n.WriteAt([]byte{0}, storeBase+1<<20); !errors.Is(err, spinor.ErrWriteFail) || !errors.Is(err, spinor.ErrTimeout) {
			t.Errorf("WriteAt error = %v", err)
		}
	})
}

func TestBlockProtectionIsReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chip := newChip()
		chip.Protect(chipSize-4<<20, chipSize)
		n, err := spinor.New(storeConfig(chip))
		if err != nil {
			t.Fatal(err)
		}
		st, err := n.Status()
		if err != nil || !spinor.BlockProtected(st) {
			t.Errorf("Status = %#02x, %v; want block protection bits", st, err)
		}
		if err := n.EraseBlock(storeBase); !errors.Is(err, spinor.ErrProtected) || !errors.Is(err, spinor.ErrEraseFail) {
			t.Errorf("EraseBlock error = %v", err)
		}
		if _, err := n.WriteAt([]byte{0}, storeBase); !errors.Is(err, spinor.ErrProtected) {
			t.Errorf("WriteAt error = %v", err)
		}
		// The flag is cleared, so the next error is its own.
		if err := n.EraseBlock(storeBase); !errors.Is(err, spinor.ErrProtected) {
			t.Errorf("second EraseBlock error = %v", err)
		}
	})
}

func TestStaleFlagsDoNotFailTheFirstWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		chip := newChip()
		// An earlier program left the protection flag set.
		chip.Protect(chipSize-4<<20, chipSize)
		_ = chip.Command([]byte{0x06}, nil)
		_ = chip.Command([]byte{0xdc, 0x03, 0xe0, 0, 0}, nil)
		chip.Protect(0, 0)
		n, err := spinor.New(storeConfig(chip))
		if err != nil {
			t.Fatal(err)
		}
		if err := n.EraseBlock(storeBase); err != nil {
			t.Errorf("EraseBlock: %v", err)
		}
	})
}

func TestIdentify(t *testing.T) {
	if i, ok := spinor.Identify([3]byte{0x20, 0xba, 0x20}); !ok || i.Size != 64<<20 || !i.FlagStatus {
		t.Errorf("MT25QL512 = %+v, %v", i, ok)
	}
	if i, ok := spinor.Identify([3]byte{0xc2, 0x20, 0x1a}); !ok || i.Size != 64<<20 || i.FlagStatus {
		t.Errorf("MX25L512 = %+v, %v", i, ok)
	}
	if _, ok := spinor.Identify([3]byte{1, 2, 3}); ok {
		t.Error("an unknown ID was identified")
	}
}
