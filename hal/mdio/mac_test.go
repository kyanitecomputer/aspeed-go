// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package mdio

import (
	"errors"
	"testing"
)

func TestMACPHYCR(t *testing.T) {
	tests := []struct {
		name    string
		op      uint32
		phy     uint8
		regAddr uint8
		want    uint32
	}{
		{"read ID1 of PHY 0", macPHYCRRead, 0, 2, 1<<26 | 2<<21 | macMDCCycles},
		{"write BMCR of PHY 1", macPHYCRWrite, 1, 0, 1<<27 | 1<<16 | macMDCCycles},
		{"highest address and register", macPHYCRRead, 31, 31, 1<<26 | 31<<21 | 31<<16 | macMDCCycles},
		{"out of range values are masked", macPHYCRRead, 32 + 3, 32 + 4, 1<<26 | 4<<21 | 3<<16 | macMDCCycles},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := macPHYCR(tt.op, tt.phy, tt.regAddr); got != tt.want {
				t.Fatalf("macPHYCR = %#x, want %#x", got, tt.want)
			}
		})
	}
}

func TestMACBusRejectsClause45(t *testing.T) {
	b := &MACBus{}
	if _, err := b.Read(0, 3, 0); !errors.Is(err, ErrClause45) {
		t.Errorf("Read = %v, want ErrClause45", err)
	}
	if err := b.Write(0, 3, 0, 0); !errors.Is(err, ErrClause45) {
		t.Errorf("Write = %v, want ErrClause45", err)
	}
}
