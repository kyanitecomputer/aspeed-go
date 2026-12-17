// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package i2c_test

import (
	"fmt"
	"strings"
	"time"
)

// Register offsets and bits the model reacts to; they restate the datasheet
// on purpose so that a typo in the driver's constants fails the tests.
const (
	offFunc     = 0x00
	offTiming1  = 0x04
	offIntrCtrl = 0x0c
	offIntrSts  = 0x10
	offCmdSts   = 0x14
	offByteBuf  = 0x20

	cmdStart   = 1 << 0
	cmdTx      = 1 << 1
	cmdRx      = 1 << 3
	cmdRxLast  = 1 << 4
	cmdStop    = 1 << 5
	cmdRecover = 1 << 11

	stsTxAck      = 1 << 0
	stsTxNak      = 1 << 1
	stsRxDone     = 1 << 2
	stsArbLost    = 1 << 3
	stsNormalStop = 1 << 4
	stsRecovered  = 1 << 13

	lineSDA = 1 << 17
	lineSCL = 1 << 18
	busBusy = 1 << 16
)

// eeprom24 is a 16-bit addressed 24Cxx slave. It records writes after the
// address pointer so tests can assert that none happen.
type eeprom24 struct {
	data     []byte
	ptr      int
	addrByte int
	writes   int
}

func (e *eeprom24) start(write bool) {
	if write {
		e.addrByte = 0
	}
}

func (e *eeprom24) tx(b byte) {
	switch e.addrByte {
	case 0:
		e.ptr = int(b) << 8
		e.addrByte = 1
	case 1:
		e.ptr |= int(b)
		e.addrByte = 2
	default:
		e.writes++
	}
}

func (e *eeprom24) rx() byte {
	b := e.data[e.ptr%len(e.data)]
	e.ptr++
	return b
}

// hw models one AST2500 I2C controller in byte mode on a bus with 24Cxx
// slaves, together with a clock that advances on every register read so that
// timeouts need no real time.
type hw struct {
	base   uint32
	regs   map[uint32]uint32
	slaves map[uint8]*eeprom24
	active *eeprom24
	isRead bool
	log    []string
	now    time.Time

	hang         bool // never complete a command
	arbLost      bool // lose arbitration on the next command
	nakDataAfter int  // NAK the data byte with this index (0-based) when >= 0
	dataIndex    int
	sdaLow       int // SDA stays low until this many recover commands ran
	sclLow       bool
	busyReads    int // CMD_STS reads that report busy
	recovers     int
	resets       int
}

func newHW(base uint32) *hw {
	return &hw{
		base:         base,
		regs:         map[uint32]uint32{},
		slaves:       map[uint8]*eeprom24{},
		now:          time.Unix(0, 0),
		nakDataAfter: -1,
	}
}

func (h *hw) Now() time.Time { return h.now }

func (h *hw) tick() { h.now = h.now.Add(time.Microsecond) }

func (h *hw) trace(format string, args ...any) { h.log = append(h.log, fmt.Sprintf(format, args...)) }

func (h *hw) transcript() string { return strings.Join(h.log, " ") }

func (h *hw) Read(addr uint32) uint32 {
	h.tick()
	off := addr - h.base
	switch off {
	case offCmdSts:
		v := uint32(lineSDA | lineSCL)
		if h.sdaLow > 0 {
			v &^= lineSDA
		}
		if h.sclLow {
			v &^= lineSCL
		}
		if h.busyReads > 0 {
			h.busyReads--
			v |= busBusy
		}
		return v
	default:
		return h.regs[off]
	}
}

func (h *hw) raise(bits uint32) { h.regs[offIntrSts] |= bits }

func (h *hw) Write(addr, val uint32) {
	off := addr - h.base
	switch off {
	case offFunc:
		if val == 0 {
			h.resets++
		}
		h.regs[off] = val
	case offIntrSts:
		h.regs[off] &^= val
	case offCmdSts:
		h.command(val)
	default:
		h.regs[off] = val
	}
}

func (h *hw) command(v uint32) {
	if h.hang {
		return
	}
	if h.arbLost {
		h.arbLost = false
		h.raise(stsArbLost)
		return
	}
	if v&cmdRecover != 0 {
		h.recovers++
		if h.sdaLow > 0 {
			h.sdaLow--
		}
		h.raise(stsRecovered)
		return
	}
	buf := h.regs[offByteBuf]
	switch {
	case v&cmdStart != 0:
		a := uint8(buf&0xff) >> 1
		h.isRead = buf&1 != 0
		h.dataIndex = 0
		dir := "W"
		if h.isRead {
			dir = "R"
		}
		h.trace("S %02x %s", a, dir)
		if s, ok := h.slaves[a]; ok {
			h.active = s
			s.start(!h.isRead)
			h.raise(stsTxAck)
		} else {
			h.active = nil
			h.raise(stsTxNak)
		}
	case v&cmdTx != 0:
		h.trace("tx %02x", buf&0xff)
		if h.nakDataAfter >= 0 && h.dataIndex == h.nakDataAfter {
			h.raise(stsTxNak)
			return
		}
		h.dataIndex++
		h.active.tx(byte(buf))
		h.raise(stsTxAck)
	case v&cmdRx != 0:
		b := h.active.rx()
		if v&cmdRxLast != 0 {
			h.trace("rx%d!", h.dataIndex)
		} else {
			h.trace("rx%d", h.dataIndex)
		}
		h.dataIndex++
		h.regs[offByteBuf] = buf&^0xff00 | uint32(b)<<8
		h.raise(stsRxDone)
	case v&cmdStop != 0:
		h.trace("P")
		h.active = nil
		h.raise(stsNormalStop)
	}
}
