// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package mdio

import (
	"time"

	"src.kyanite.computer/aspeed-go/reg"
)

// MAC register offsets and fields (AST2500 datasheet, chapter 16).
const (
	macOffFEAR    = 0x40
	macOffPHYCR   = 0x60
	macOffPHYDATA = 0x64

	// FEAR bit 31 selects the new MDC/MDIO interface; the old one is the
	// reset default and what the vendor u-boot and Linux drivers use on the
	// AST2500. It is the only one this driver speaks: Clause 22 is all the
	// PHYs on these boards need.
	macFEARNewMDIO = 1 << 31

	// Old interface, MAC60: MIIWR[27], MIIRD[26], REGAD[25:21],
	// PHYAD[20:16], MDC CYCTHR[5:0]; MAC64: write data [15:0], read data
	// [31:16].
	macPHYCRWrite = 1 << 27
	macPHYCRRead  = 1 << 26

	// macMDCCycles is MDC CYCTHR. MDC's period is (CYCTHR + 1) * 8 MHCLK
	// periods, 3.2 us at the 133 MHz MHCLK of an RGMII MAC, well below the
	// 2.5 MHz limit of IEEE 802.3. The value is Linux's for the AST2500.
	macMDCCycles = 0x34

	macTimeout = 5 * time.Millisecond
)

// MACBus is the MDC/MDIO master inside an AST2500 FTGMAC100, which reaches
// the PHY wired to that MAC's MDIO pins (SCU90 bit 2 for MAC2).
type MACBus struct {
	// Base is the MAC's base address, for example ftgmac100.AST2500MAC2.
	Base uint32

	old bool
}

// Read reads a Clause 22 PHY register. devAddr must be 0.
func (b *MACBus) Read(phyAddr, devAddr uint8, regAddr uint16) (uint16, error) {
	if devAddr != 0 {
		return 0, ErrClause45
	}
	b.selectOld()
	reg.Write(b.Base+macOffPHYCR, macPHYCR(macPHYCRRead, phyAddr, uint8(regAddr)))
	if err := b.wait(macPHYCRRead); err != nil {
		return 0, err
	}
	return uint16(reg.Read(b.Base+macOffPHYDATA) >> 16), nil
}

// Write writes a Clause 22 PHY register. devAddr must be 0.
func (b *MACBus) Write(phyAddr, devAddr uint8, regAddr, value uint16) error {
	if devAddr != 0 {
		return ErrClause45
	}
	b.selectOld()
	reg.Write(b.Base+macOffPHYDATA, uint32(value))
	reg.Write(b.Base+macOffPHYCR, macPHYCR(macPHYCRWrite, phyAddr, uint8(regAddr)))
	return b.wait(macPHYCRWrite)
}

// selectOld clears FEAR bit 31 once, so the PHYCR layout below is the one
// the MAC decodes even if a loader selected the new interface.
func (b *MACBus) selectOld() {
	if b.old {
		return
	}
	reg.ClearBits32(uintptr(b.Base+macOffFEAR), macFEARNewMDIO)
	b.old = true
}

func (b *MACBus) wait(busy uint32) error {
	deadline := time.Now().Add(macTimeout)
	for {
		if reg.Read(b.Base+macOffPHYCR)&busy == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrTimeout
		}
	}
}

// macPHYCR returns the old-interface PHYCR value that starts op.
func macPHYCR(op uint32, phyAddr, regAddr uint8) uint32 {
	return op | uint32(regAddr&0x1f)<<21 | uint32(phyAddr&0x1f)<<16 | macMDCCycles
}
