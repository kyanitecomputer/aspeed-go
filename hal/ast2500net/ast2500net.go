// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package ast2500net reads and changes the RGMII clock delays of the AST2500
// Ethernet MACs, which a loader sets and a board bring-up may have to tune.
package ast2500net

import (
	"errors"

	"src.kyanite.computer/aspeed-go/reg"
)

// SCU registers (AST2500 datasheet, chapter on the System Control Unit).
const (
	// SCUBase is the base address of the SCU.
	SCUBase = 0x1e6e2000

	offProtect  = 0x00
	offReset    = 0x04 // SCU04 System Reset Control: bit 11 MAC1, bit 12 MAC2
	offMACDelay = 0x48 // SCU48 MAC Interface Clock Delay Setting

	protectKey = 0x1688a8a8

	resetMAC1 = 1 << 11
	resetMAC2 = 1 << 12

	// SCU48 fields, MAC1 then MAC2: RGMII TXCLK output delay [5:0] and
	// [11:6], RXCLK input delay [17:12] and [23:18]. In each six bit
	// field bit 5 inverts the clock and bits 4:0 pick one of the 32 stages
	// of a delay line, 0.12 ns typically each (Figure 47).
	mac1TXShift = 0
	mac2TXShift = 6
	mac1RXShift = 12
	mac2RXShift = 18
	fieldMask   = 0x3f

	// MaxDelay is the largest value of a delay field.
	MaxDelay = fieldMask
)

// Errors returned by the package.
var (
	ErrBadMAC   = errors.New("ast2500net: no such MAC")
	ErrBadDelay = errors.New("ast2500net: delay does not fit six bits")
)

// Delay is the clock delay of one MAC's RGMII interface. A field is six
// bits: bit 5 inverts the clock and bits 4:0 are the delay line stage.
type Delay struct {
	TX uint8
	RX uint8
}

// shifts returns the bit positions of the TX and RX fields of a MAC.
func shifts(mac int) (tx, rx uint, err error) {
	switch mac {
	case 1:
		return mac1TXShift, mac1RXShift, nil
	case 2:
		return mac2TXShift, mac2RXShift, nil
	}
	return 0, 0, ErrBadMAC
}

// Unpack returns the delays of MAC 1 or 2 in a SCU48 value.
func Unpack(scu48 uint32, mac int) (Delay, error) {
	tx, rx, err := shifts(mac)
	if err != nil {
		return Delay{}, err
	}
	return Delay{TX: uint8(scu48 >> tx & fieldMask), RX: uint8(scu48 >> rx & fieldMask)}, nil
}

// Pack returns scu48 with the delays of MAC 1 or 2 replaced by d, and every
// other bit as it was.
func Pack(scu48 uint32, mac int, d Delay) (uint32, error) {
	tx, rx, err := shifts(mac)
	if err != nil {
		return 0, err
	}
	if d.TX > fieldMask || d.RX > fieldMask {
		return 0, ErrBadDelay
	}
	scu48 &^= fieldMask<<tx | fieldMask<<rx
	return scu48 | uint32(d.TX)<<tx | uint32(d.RX)<<rx, nil
}

// Delays reads the delays of MAC 1 or 2.
func Delays(mac int) (Delay, error) {
	return Unpack(reg.Read(SCUBase+offMACDelay), mac)
}

// SetDelays changes the delays of MAC 1 or 2. SCU48 "can only be modified
// when the MAC controller is at reset state" (SCU04), so the MAC is put in
// reset around the write and released again if it ran. A MAC in reset loses
// its registers: the driver has to initialise it again afterwards.
func SetDelays(mac int, d Delay) error {
	scu48, err := Pack(reg.Read(SCUBase+offMACDelay), mac, d)
	if err != nil {
		return err
	}
	bit := uint32(resetMAC1)
	if mac == 2 {
		bit = resetMAC2
	}

	reg.Write(SCUBase+offProtect, protectKey)
	defer reg.Write(SCUBase+offProtect, 1)

	rst := reg.Read(SCUBase + offReset)
	reg.Write(SCUBase+offReset, rst|bit)
	_ = reg.Read(SCUBase + offReset)
	reg.Write(SCUBase+offMACDelay, scu48)
	_ = reg.Read(SCUBase + offMACDelay)
	reg.Write(SCUBase+offReset, rst)
	return nil
}
