// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package uart

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"src.kyanite.computer/aspeed-go/hal/scu"
	"src.kyanite.computer/aspeed-go/reg"
)

// Registers of the system control unit (AST2500 datasheet v1.8, "System Control
// Unit").
const (
	scuStop  = 0x0c // SCU0C clock stop control
	scuMisc  = 0x2c // SCU2C miscellaneous control
	scuMisc2 = 0x4c // SCU4C miscellaneous 2 control

	miscDiv13 = 1 << 12 // all UARTs run with 24 MHz / 13 and not 24 MHz
	// clockFast is the bit of UART1 that selects 192 MHz. Those of the others
	// follow.
	clockFast = 24
)

// UART registers of a [Port] (AST2500 datasheet v1.8, "UART").
const (
	ierReceive = 1 << 0

	fcrTrigger4 = 1 << 6 // interrupt from 4 bytes on, or after 4 quiet characters

	lsrDR = 1 << 0 // data ready
	lsrOE = 1 << 1 // overrun
	lsrBI = 1 << 4 // break

	fifoSize = 16
)

const (
	// fifoTime is how long it takes to send a full FIFO at 115200 baud.
	fifoTime    = fifoSize * 10 * time.Second / 115200
	sendTimeout = 100 * time.Millisecond
	// maxDrain bounds what one interrupt reads, if the status is stuck.
	maxDrain = 256
)

// ports are the UARTs 1 to 4 of the AST2500 with their bits in SCU0C.
var ports = [4]struct{ base, stop uint32 }{
	{0x1e783000, 1 << 15}, {0x1e78d000, 1 << 16}, {0x1e78e000, 1 << 25}, {0x1e78f000, 1 << 26},
}

var (
	// ErrConfig reports an unusable [PortConfig].
	ErrConfig = errors.New("uart: invalid config")
	// ErrTimeout reports a transmitter that does not get empty.
	ErrTimeout = errors.New("uart: the transmitter is stuck")
)

// PortConfig configures a [Port].
type PortConfig struct {
	// Number is the UART, 1 to 4 as in the datasheet.
	Number int
	// Received is called with what arrived, from [Port.Interrupt]. lost says
	// that characters are missing somewhere in it. data is only valid during
	// the call.
	Received func(data []byte, lost bool)
	// SCU is the system control unit.
	SCU scu.Unit
	// Registers overrides access to the UART, for tests and models.
	Registers reg.Registers
}

// Port is a UART of the AST2500 at 115200 8N1 that receives by interrupt. The
// pins are left alone. It is safe for concurrent use.
type Port struct {
	regs     reg.Registers
	base     uint32
	received func([]byte, bool)

	sending sync.Mutex

	// mu is for the line status, which forgets an overrun when it is read.
	mu   sync.Mutex
	lost bool
}

// Open starts the UART. The caller has to route its interrupt to
// [Port.Interrupt], which is a level. Without that the port still sends.
func Open(cfg PortConfig) (*Port, error) {
	if cfg.Number < 1 || cfg.Number > len(ports) || cfg.Received == nil {
		return nil, fmt.Errorf("%w: UART%d", ErrConfig, cfg.Number)
	}
	if cfg.Registers == nil {
		cfg.Registers = reg.Memory{}
	}
	at := ports[cfg.Number-1]
	p := &Port{regs: cfg.Registers, base: at.base, received: cfg.Received}

	if cfg.SCU.Read(scuStop)&at.stop != 0 {
		cfg.SCU.Update(scuStop, at.stop, 0)
	}
	if fast := uint32(1) << (clockFast + cfg.Number - 1); cfg.SCU.Read(scuMisc2)&fast != 0 {
		cfg.SCU.Update(scuMisc2, fast, 0)
	}
	divisor := uint32(13)
	if cfg.SCU.Read(scuMisc)&miscDiv13 != 0 {
		divisor = 1
	}
	p.write(lcr, 0)
	p.write(ier, 0)
	p.write(lcr, lcrDLAB)
	p.write(rbrThr, divisor)
	p.write(ier, 0) // the upper half of the divisor
	p.write(lcr, lcrWordLen8)
	p.write(iirFcr, fcrEnable|fcrRxReset|fcrTxReset|fcrTrigger4)
	_ = p.read(lsr) // forgets an old overrun
	p.write(ier, ierReceive)
	return p, nil
}

func (p *Port) read(off uint32) uint32 { return p.regs.Read(p.base + off) }

func (p *Port) write(off, val uint32) { p.regs.Write(p.base+off, val) }

// status returns the line status.
func (p *Port) status() uint32 {
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.read(lsr)
	p.lost = p.lost || s&lsrOE != 0
	return s
}

// takeLost returns whether characters were lost since the last call.
func (p *Port) takeLost() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	lost := p.lost
	p.lost = false
	return lost
}

// Interrupt empties the receive FIFO. It must not run twice at a time.
func (p *Port) Interrupt() {
	var buf [maxDrain]byte
	n := 0
	for range maxDrain {
		s := p.status()
		if s&lsrDR == 0 {
			break
		}
		// A break comes with a character that nobody sent.
		if b := byte(p.read(rbrThr)); s&lsrBI == 0 {
			buf[n] = b
			n++
		}
	}
	if lost := p.takeLost(); n > 0 || lost {
		p.received(buf[:n], lost)
	}
}

// Write sends b. It returns when the last of it is in the FIFO, and sleeps while
// that is full.
func (p *Port) Write(b []byte) (int, error) {
	p.sending.Lock()
	defer p.sending.Unlock()
	for n := 0; n < len(b); {
		deadline := time.Now().Add(sendTimeout)
		for p.status()&lsrTHRE == 0 {
			if time.Now().After(deadline) {
				return n, ErrTimeout
			}
			time.Sleep(fifoTime)
		}
		for end := min(n+fifoSize, len(b)); n < end; n++ {
			p.write(rbrThr, uint32(b[n]))
		}
	}
	return len(b), nil
}
