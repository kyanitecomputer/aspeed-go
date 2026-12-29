// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package scu_test

import (
	"runtime"
	"slices"
	"sync"
	"testing"

	"src.kyanite.computer/aspeed-go/hal/scu"
)

const base = 0x2000

type write struct{ off, val uint32 }

// fake is a unit that ignores writes while it is locked. It yields on every
// access, so that goroutines without a common lock interleave.
type fake struct {
	mu     sync.Mutex
	regs   map[uint32]uint32
	open   bool
	writes []write
	lost   int
	posted bool // the last write was not read back yet
	unread bool // a write followed one that was not
}

func newFake(open bool, regs map[uint32]uint32) *fake {
	if regs == nil {
		regs = map[uint32]uint32{}
	}
	return &fake{regs: regs, open: open}
}

func (f *fake) Read(addr uint32) uint32 {
	defer runtime.Gosched()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posted = f.posted && f.writes[len(f.writes)-1].off != addr-base
	if addr == base {
		if f.open {
			return 1
		}
		return 0
	}
	return f.regs[addr-base]
}

func (f *fake) Write(addr, val uint32) {
	defer runtime.Gosched()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unread = f.unread || f.posted
	f.posted = true
	f.writes = append(f.writes, write{addr - base, val})
	switch {
	case addr == base:
		f.open = val == 0x1688a8a8
	case f.open:
		f.regs[addr-base] = val
	default:
		f.lost++
	}
}

func (f *fake) unit() scu.Unit { return scu.Unit{Base: base, Registers: f} }

func TestUpdateOrder(t *testing.T) {
	tests := []struct {
		name string
		open bool
		want []write
	}{
		{"locked", false, []write{{0, 0x1688a8a8}, {0x90, 0xf5}, {0, 1}}},
		{"left open by a loader", true, []write{{0x90, 0xf5}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake(tt.open, map[uint32]uint32{0x90: 0xff})
			f.unit().Update(0x90, 0x0f, 0x05)
			if !slices.Equal(f.writes, tt.want) {
				t.Errorf("writes %x, want %x", f.writes, tt.want)
			}
			if f.unread || f.posted {
				t.Error("a write was not read back")
			}
			if f.open != tt.open {
				t.Errorf("open = %v afterwards, want %v", f.open, tt.open)
			}
		})
	}
}

func TestLock(t *testing.T) {
	f := newFake(true, nil)
	if !f.unit().Lock() || f.open {
		t.Errorf("a unit left open by a loader: open = %v", f.open)
	}
	if f.unit().Lock() || len(f.writes) != 1 {
		t.Errorf("a locked unit: writes %x", f.writes)
	}
	f.unit().Update(0x90, 0, 1)
	if f.regs[0x90] != 1 || f.open {
		t.Errorf("SCU90 = %#x, open = %v after an update", f.regs[0x90], f.open)
	}
}

func TestReleaseReset(t *testing.T) {
	f := newFake(false, map[uint32]uint32{0x04: 0xf7cffedc})
	f.unit().ReleaseReset(1 << 2)
	if got := f.regs[0x04]; got != 0xf7cffed8 {
		t.Errorf("SCU04 = %#x, want 0xf7cffed8", got)
	}
	n := len(f.writes)
	f.unit().ReleaseReset(1 << 2)
	if len(f.writes) != n {
		t.Errorf("wrote %x to a released reset", f.writes[n:])
	}
}

// TestConcurrentUpdates loses writes if an update can lock the unit, or write
// an old value, while another one is under way.
func TestConcurrentUpdates(t *testing.T) {
	f := newFake(false, nil)
	var wg sync.WaitGroup
	for bit := range 32 {
		wg.Go(func() { f.unit().Update(0x90, 0, 1<<bit) })
	}
	wg.Wait()
	if f.lost != 0 || f.regs[0x90] != 0xffffffff || f.open {
		t.Errorf("%d writes lost, SCU90 = %#x, open = %v", f.lost, f.regs[0x90], f.open)
	}
}

// TestUpdateInCrash has a goroutine that died with the lock.
func TestUpdateInCrash(t *testing.T) {
	f := newFake(false, map[uint32]uint32{0x8c: 0x0f})
	f.unit().Unlocked(func(scu.Writer) {
		f.unit().UpdateInCrash(0x8c, 0x01, 0x700)
	})
	if f.regs[0x8c] != 0x70e || f.open {
		t.Errorf("SCU8C = %#x, open = %v", f.regs[0x8c], f.open)
	}
}

func TestPanicLocksAgain(t *testing.T) {
	f := newFake(false, nil)
	func() {
		defer func() { _ = recover() }()
		f.unit().Unlocked(func(scu.Writer) { panic("driver") })
	}()
	if f.open {
		t.Error("the unit stays open")
	}
	f.unit().Update(0x90, 0, 1)
	if f.regs[0x90] != 1 {
		t.Error("no write after the panic")
	}
}
