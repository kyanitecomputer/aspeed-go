// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

package ftgmac100

import (
	"bytes"
	"errors"
	"math"
	"slices"
	"sync/atomic"
	"testing"
	"unsafe"
)

// newTestDevice returns a device with its rings laid out but no register
// access done, so descriptor handling can run on the host.
func newTestDevice(v Variant) *Device {
	d := &Device{Variant: v}
	d.stride = d.descStride()
	d.dma = make([]byte, d.DMASize())
	d.dmaAddr = 0x80100000
	return d
}

func TestLayout(t *testing.T) {
	for _, tt := range []struct {
		name       string
		variant    Variant
		wantStride int
	}{
		{"AST2500", VariantAST2500, 16},
		{"AST2700", VariantAST2700, 64},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newTestDevice(tt.variant)
			if d.stride != tt.wantStride {
				t.Fatalf("stride = %d, want %d", d.stride, tt.wantStride)
			}
			if d.DMASize() > DMABytes {
				t.Fatalf("DMASize %d exceeds DMABytes %d", d.DMASize(), DMABytes)
			}
			if got := d.rxBufOff(rxCount-1) + bufSize; got != d.DMASize() {
				t.Fatalf("rings end at %d, DMASize is %d", got, d.DMASize())
			}
			for i := range txCount {
				if d.txDescAddr(i)%dmaAlign != 0 {
					t.Errorf("tx descriptor %d at %#x is not 16-byte aligned", i, d.txDescAddr(i))
				}
			}
			for i := range rxCount {
				if d.rxDescAddr(i)%dmaAlign != 0 {
					t.Errorf("rx descriptor %d at %#x is not 16-byte aligned", i, d.rxDescAddr(i))
				}
			}
			if d.txDescOff(txCount) != d.rxDescOff(0) || d.rxDescOff(rxCount) != d.txBufOff(0) {
				t.Error("descriptor rings are not contiguous")
			}
		})
	}
}

func TestInitRejectsBadMemory(t *testing.T) {
	nop := func(uintptr, uintptr) {}
	tests := []struct {
		name    string
		variant Variant
		ops     DMAOps
		addr    uint64
		size    int
		want    error
	}{
		{"AST2500 too small", VariantAST2500, DMAOps{}, 0x80100000, 1000, ErrDMATooSmall},
		{"AST2700 too small", VariantAST2700, DMAOps{}, 0x80100000, (&Device{}).DMASize() - 1, ErrDMATooSmall},
		{"misaligned", VariantAST2500, DMAOps{}, 0x80100008, DMABytes, ErrDMAAlign},
		{"shares a cache line", VariantAST2700, DMAOps{Clean: nop, Invalidate: nop}, 0x80100020, DMABytes, ErrDMAAlign},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &Device{Variant: tt.variant, DMA: tt.ops}
			if err := d.Init(tt.addr, make([]byte, tt.size)); !errors.Is(err, tt.want) {
				t.Fatalf("Init = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestMACCR(t *testing.T) {
	tests := []struct {
		name      string
		link      Link
		want      uint32 // the link-dependent bits
		wantSpeed uint32
		wantErr   error
	}{
		{"default is gigabit full", Link{}, maccrGigabit | maccrFullDuplex, maccrGigabit, nil},
		{"1000 full", Link{1000, true}, maccrGigabit | maccrFullDuplex, maccrGigabit, nil},
		{"100 full", Link{100, true}, maccrFast | maccrFullDuplex, maccrFast, nil},
		{"100 half", Link{100, false}, maccrFast, maccrFast, nil},
		{"10 half", Link{10, false}, 0, 0, nil},
		{"10 full", Link{10, true}, maccrFullDuplex, 0, nil},
		{"2500", Link{2500, true}, 0, 0, ErrBadLink},
	}
	const linkBits = maccrGigabit | maccrFast | maccrFullDuplex
	const enable = maccrTXMAC | maccrRXMAC | maccrTXDMA | maccrRXDMA | maccrCRCAppend | maccrRMVLAN | maccrRXBroadcast
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := &Device{Link: tt.link}
			got, err := d.maccr()
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("maccr error = %v, want %v", err, tt.wantErr)
			}
			if err != nil {
				return
			}
			if got&linkBits != tt.want {
				t.Errorf("link bits = %#x, want %#x", got&linkBits, tt.want)
			}
			if got&maccrSpeed != tt.wantSpeed {
				t.Errorf("speed bits = %#x, want %#x", got&maccrSpeed, tt.wantSpeed)
			}
			if got&enable != enable {
				t.Errorf("maccr %#x does not enable the MAC and DMA", got)
			}
			if got&maccrSWRst != 0 {
				t.Error("maccr has the reset bit set")
			}
		})
	}
}

// rxFrame fills receive descriptor i as the MAC would.
func rxFrame(d *Device, i int, flags uint32, length int, payload []byte) {
	desc := d.rxDesc(i)
	d.putDesc0(desc, d.desc0(desc)&rxDescEDORR|flags|uint32(length))
	copy(d.rxBuf(i), payload)
}

func TestEthPoll(t *testing.T) {
	const single = rxDescReady | rxDescFRS | rxDescLRS
	frame := bytes.Repeat([]byte{0xab}, 60)
	withFCS := append(bytes.Clone(frame), 1, 2, 3, 4)

	tests := []struct {
		name      string
		flags     uint32
		length    int
		buf       int
		wantN     int
		wantStats Stats
	}{
		{"nothing ready", 0, 0, 2048, 0, Stats{}},
		{"one frame, FCS stripped", single, len(withFCS), 2048, 60, Stats{RxFrames: 1, RxBytes: 60}},
		{"CRC error", single | rxDescCRCErr, len(withFCS), 2048, 0, Stats{RxErrors: 1, RxCRC: 1}},
		{"receive error", single | rxDescRXErr, len(withFCS), 2048, 0, Stats{RxErrors: 1, RxRXErr: 1}},
		{"frame too long", single | rxDescFTL, len(withFCS), 2048, 0, Stats{RxErrors: 1, RxTooLong: 1}},
		{"runt", single | rxDescRunt, len(withFCS), 2048, 0, Stats{RxErrors: 1, RxRunt: 1}},
		{"odd nibbles", single | rxDescOddNB, len(withFCS), 2048, 0, Stats{RxErrors: 1, RxOddNibble: 1}},
		{"several reasons count once as an error", single | rxDescCRCErr | rxDescRXErr | rxDescOddNB, len(withFCS), 2048, 0,
			Stats{RxErrors: 1, RxCRC: 1, RxRXErr: 1, RxOddNibble: 1}},
		{"FIFO full alone is not dropped", single | rxDescFIFOFull, len(withFCS), 2048, 60, Stats{RxFrames: 1, RxBytes: 60, RxFIFOFull: 1}},
		{"spans descriptors", rxDescReady | rxDescFRS, len(withFCS), 2048, 0, Stats{RxSplit: 1}},
		{"continuation", rxDescReady | rxDescLRS, len(withFCS), 2048, 0, Stats{RxSplit: 1}},
		{"short caller buffer", single, len(withFCS), 20, 20, Stats{RxFrames: 1, RxBytes: 20, RxTrimmed: 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := newTestDevice(VariantAST2500)
			rxFrame(d, 0, tt.flags, tt.length, withFCS)
			buf := make([]byte, tt.buf)
			_, n, err := d.EthPoll(buf)
			if err != nil {
				t.Fatal(err)
			}
			if n != tt.wantN {
				t.Fatalf("EthPoll n = %d, want %d", n, tt.wantN)
			}
			if n > 0 && !bytes.Equal(buf[:n], frame[:n]) {
				t.Error("payload differs")
			}
			if d.Stats() != tt.wantStats {
				t.Errorf("stats = %+v, want %+v", d.Stats(), tt.wantStats)
			}
			wantIdx := 0
			if tt.flags&rxDescReady != 0 {
				wantIdx = 1
			}
			if d.rxIdx != wantIdx {
				t.Errorf("rxIdx = %d, want %d", d.rxIdx, wantIdx)
			}
			if tt.flags&rxDescReady != 0 && d.desc0(d.rxDesc(0))&rxDescReady != 0 {
				t.Error("descriptor was not handed back to the MAC")
			}
		})
	}
}

func TestEthPollWrapsAndKeepsEndOfRing(t *testing.T) {
	d := newTestDevice(VariantAST2500)
	d.putDesc0(d.rxDesc(rxCount-1), rxDescEDORR)
	d.rxIdx = rxCount - 1
	rxFrame(d, rxCount-1, rxDescReady|rxDescFRS|rxDescLRS, 64, make([]byte, 64))
	if _, n, err := d.EthPoll(make([]byte, 2048)); err != nil || n != 60 {
		t.Fatalf("EthPoll = %d, %v", n, err)
	}
	if d.rxIdx != 0 {
		t.Errorf("rxIdx = %d, want 0 after the last descriptor", d.rxIdx)
	}
	if got := d.desc0(d.rxDesc(rxCount - 1)); got != rxDescEDORR {
		t.Errorf("last descriptor = %#x, want only the end-of-ring bit", got)
	}
}

// TestDescriptorWordIsNotTorn stands in for the MAC writing a descriptor while
// the driver polls it, which only the race detector sees on the host.
func TestDescriptorWordIsNotTorn(t *testing.T) {
	const ready = rxDescReady | rxDescFRS | rxDescLRS | 64
	d := newTestDevice(VariantAST2500)
	desc := d.rxDesc(0)
	word := (*uint32)(unsafe.Pointer(&desc[0]))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			atomic.StoreUint32(word, ready)
			atomic.StoreUint32(word, 0)
		}
	}()
	for {
		select {
		case <-done:
			return
		default:
		}
		if v := d.desc0(desc); v != 0 && v != ready {
			t.Fatalf("descriptor word = %#x, want 0 or %#x", v, uint32(ready))
		}
	}
}

// testRegs stands in for the registers. A global variable has an address that
// fits [Device.Base] in a binary that is not position independent.
var testRegs [0x100]uint32

func TestTransmitHandsOverAFinishedBuffer(t *testing.T) {
	base := uintptr(unsafe.Pointer(&testRegs))
	if uint64(base) > math.MaxUint32 {
		t.Skip("the registers are out of reach of a 32-bit address")
	}
	d := newTestDevice(VariantAST2700)
	d.Base = uint32(base)
	var got []string
	d.DMA.Clean = func(start, _ uintptr) {
		what := "descriptor"
		if start == uintptr(unsafe.Pointer(&d.dma[d.txBufOff(0)])) {
			what = "buffer"
		}
		if d.desc0(d.txDesc(0))&txDescOwn != 0 {
			what += ", MAC owns it"
		}
		got = append(got, what)
	}
	if err := d.SendOffsetEthFrame(make([]byte, 100)); err != nil {
		t.Fatal(err)
	}
	if want := []string{"buffer", "descriptor, MAC owns it"}; !slices.Equal(got, want) {
		t.Errorf("cleaned %q, want %q", got, want)
	}
}

func TestSetLinkBeforeInitLeavesTheMACOff(t *testing.T) {
	for _, v := range []Variant{VariantAST2500, VariantAST2700} {
		d := &Device{Variant: v} // a register access would fault
		if err := d.SetLink(Link{100, true}); err != nil || d.Link != (Link{100, true}) {
			t.Errorf("variant %d: SetLink = %v, link %+v", v, err, d.Link)
		}
		if err := d.SetLink(Link{2500, true}); !errors.Is(err, ErrBadLink) {
			t.Errorf("variant %d: SetLink of an unsupported mode = %v, want ErrBadLink", v, err)
		}
	}
}

func TestStatsSub(t *testing.T) {
	earlier := Stats{TxFrames: 1, RxFrames: 10, RxErrors: 2, RxCRC: 1, RxRunt: 1, RxFIFOFull: 3}
	now := Stats{TxFrames: 4, RxFrames: 25, RxErrors: 9, RxCRC: 6, RxRunt: 1, RxRXErr: 3, RxFIFOFull: 3}
	want := Stats{TxFrames: 3, RxFrames: 15, RxErrors: 7, RxCRC: 5, RxRXErr: 3}
	if got := now.Sub(earlier); got != want {
		t.Fatalf("Sub = %+v, want %+v", got, want)
	}
}
