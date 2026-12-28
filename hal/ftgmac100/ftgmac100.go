// Package ftgmac100 provides a poll-mode Faraday FTGMAC100 Ethernet driver for
// the ASPEED AST2400, AST2500, AST2600 and AST2700 MACs.
package ftgmac100

import (
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
	"unsafe"

	"src.kyanite.computer/aspeed-go/reg"
)

// FTGMAC100 base addresses.
const (
	AST2700MAC0 = 0x14050000
	AST2700MAC1 = 0x14060000
	AST2700MAC2 = 0x14070000

	// AST2500MAC1 and AST2500MAC2 are the AST2500 datasheet's "Base address
	// of Ethernet MAC #1/#2" (chapter 16).
	AST2500MAC1 = 0x1e660000
	AST2500MAC2 = 0x1e680000

	// The third MAC of the AST2600 is between the first two.
	AST2600MAC1 = 0x1e660000
	AST2600MAC2 = 0x1e680000
	AST2600MAC3 = 0x1e670000
	AST2600MAC4 = 0x1e690000

	offISR       = 0x000
	offIER       = 0x004
	offMACMADR   = 0x008
	offMACLADR   = 0x00c
	offNPTXPD    = 0x018
	offNPTXRBadR = 0x020
	offRXRBadR   = 0x024
	offAPTC      = 0x034
	offDBLAC     = 0x038
	offRBSR      = 0x04c
	offMACCR     = 0x050
	offTXRBadRHi = 0x17c
	offRXRBadRHi = 0x18c

	intAll = 0x7ff

	maccrTXDMA       = 1 << 0
	maccrRXDMA       = 1 << 1
	maccrTXMAC       = 1 << 2
	maccrRXMAC       = 1 << 3
	maccrRMVLAN      = 1 << 4
	maccrFullDuplex  = 1 << 8
	maccrGigabit     = 1 << 9
	maccrCRCAppend   = 1 << 10
	maccrRXBroadcast = 1 << 17
	maccrFast        = 1 << 19
	maccrRMII        = 1 << 20
	maccrSWRst       = 1 << 31

	// maccrSpeed holds the bits that a software reset keeps and that only
	// change with one (AST2500 datasheet, MAC50 bits 9 and 19).
	maccrSpeed = maccrGigabit | maccrFast

	// resetGap is the pause between the two software resets that the AST2500
	// datasheet asks for (MAC50 bit 31, "delay at least 10 us").
	resetGap = 20 * time.Microsecond

	ast2500DescStride = 16
	ast2700DescStride = 64
	bufSize           = 1600
	minFrame          = 60
	maxFrame          = 1514
	fcsLen            = 4
	dmaAlign          = 16
	cacheLine         = 64 // of the AST2700's Cortex-A35

	txCount = 4
	rxCount = 16

	txDescEDOTR = 1 << 30
	txDescFTS   = 1 << 29
	txDescLTS   = 1 << 28
	txDescOwn   = 1 << 31

	rxDescEDORR = 1 << 30
	rxDescFRS   = 1 << 29
	rxDescLRS   = 1 << 28
	rxDescReady = 1 << 31

	// Error bits of RXDES0 (AST2500 datasheet 16.4.2).
	rxDescRXErr    = 1 << 18
	rxDescCRCErr   = 1 << 19
	rxDescFTL      = 1 << 20
	rxDescRunt     = 1 << 21
	rxDescOddNB    = 1 << 22
	rxDescFIFOFull = 1 << 23
	rxDescErr      = rxDescRXErr | rxDescCRCErr | rxDescFTL | rxDescRunt | rxDescOddNB

	desc2AddrHighShift = 16

	// DMABytes is the DMA byte size that [Device.Init] accepts for every
	// [Variant]. [Device.DMASize] is the size one variant needs.
	DMABytes = txCount*ast2700DescStride + rxCount*ast2700DescStride + txCount*bufSize + rxCount*bufSize
)

// Errors returned by [Device].
var (
	ErrDMATooSmall = errors.New("ftgmac100: DMA buffer too small")
	ErrDMAAlign    = errors.New("ftgmac100: DMA address not aligned")
	ErrBadFrame    = errors.New("ftgmac100: bad ethernet frame size")
	ErrTXBusy      = errors.New("ftgmac100: transmit descriptor busy")
	ErrReset       = errors.New("ftgmac100: reset timeout")
	ErrBadLink     = errors.New("ftgmac100: unsupported link mode")
)

// Variant selects the register and descriptor layout of the SoC's FTGMAC100.
type Variant uint8

const (
	// VariantAST2700 is the zero value, the layout this package began with:
	// 64-bit ring base addresses in the *Hi registers and 64-byte descriptors.
	VariantAST2700 Variant = iota

	// VariantAST2500 has 32-bit ring base addresses and the 16-byte
	// descriptors of the datasheet. A speed change needs a software reset.
	// The MACs of the AST2400 and AST2600 are the same for this driver.
	VariantAST2500
)

// Link describes the Ethernet MAC link mode.
type Link struct {
	SpeedMbps  int
	FullDuplex bool
}

// Stats counts what the driver moved since [Device.Init].
type Stats struct {
	TxFrames  uint64
	TxBytes   uint64
	TxBusy    uint64 // frames refused because the ring was full
	RxFrames  uint64
	RxBytes   uint64
	RxErrors  uint64 // frames the MAC flagged as bad, dropped
	RxSplit   uint64 // frames that spanned several descriptors, dropped
	RxTrimmed uint64 // frames longer than the caller's buffer

	// The reasons the MAC gave for bad frames, which may overlap: a frame
	// counts once in RxErrors and once for each of its flags. RxFIFOFull
	// counts frames that arrived while the receive FIFO was full, which the
	// driver does not drop.
	RxRXErr     uint64 // receive error signalled by the PHY (RX_ERR)
	RxCRC       uint64 // CRC error
	RxTooLong   uint64 // longer than 1518 bytes (FTL)
	RxRunt      uint64 // shorter than 64 bytes
	RxOddNibble uint64 // odd number of nibbles (RX_ODD_NB)
	RxFIFOFull  uint64
}

// Sub returns the counts that s has on top of earlier, for a window of
// time between two readings.
func (s Stats) Sub(earlier Stats) Stats {
	return Stats{
		TxFrames:    s.TxFrames - earlier.TxFrames,
		TxBytes:     s.TxBytes - earlier.TxBytes,
		TxBusy:      s.TxBusy - earlier.TxBusy,
		RxFrames:    s.RxFrames - earlier.RxFrames,
		RxBytes:     s.RxBytes - earlier.RxBytes,
		RxErrors:    s.RxErrors - earlier.RxErrors,
		RxSplit:     s.RxSplit - earlier.RxSplit,
		RxTrimmed:   s.RxTrimmed - earlier.RxTrimmed,
		RxRXErr:     s.RxRXErr - earlier.RxRXErr,
		RxCRC:       s.RxCRC - earlier.RxCRC,
		RxTooLong:   s.RxTooLong - earlier.RxTooLong,
		RxRunt:      s.RxRunt - earlier.RxRunt,
		RxOddNibble: s.RxOddNibble - earlier.RxOddNibble,
		RxFIFOFull:  s.RxFIFOFull - earlier.RxFIFOFull,
	}
}

// countRxFlags adds the error flags of a descriptor to the counters.
func (s *Stats) countRxFlags(d0 uint32) {
	for _, c := range [...]struct {
		bit uint32
		n   *uint64
	}{
		{rxDescRXErr, &s.RxRXErr}, {rxDescCRCErr, &s.RxCRC}, {rxDescFTL, &s.RxTooLong},
		{rxDescRunt, &s.RxRunt}, {rxDescOddNB, &s.RxOddNibble}, {rxDescFIFOFull, &s.RxFIFOFull},
	} {
		if d0&c.bit != 0 {
			*c.n++
		}
	}
}

// DMAOps provides optional cache maintenance for DMA buffers.
// On hardware with CPU caches, callers must set these to ensure
// DMA coherency. On QEMU or strongly ordered memory they may be left nil.
type DMAOps struct {
	// Clean writes dirty cache lines back to memory (DC CVAC) and waits until
	// they are there (DSB): the driver relies on it to order its writes.
	// Called before the MAC reads a TX descriptor or buffer.
	Clean func(start, size uintptr)
	// Invalidate cleans and invalidates cache lines (DC CIVAC).
	// Called before the CPU reads an RX descriptor or buffer
	// written by the MAC's DMA engine.
	Invalidate func(start, size uintptr)
}

// Device is an FTGMAC100 Ethernet MAC using caller-provided DMA memory.
type Device struct {
	Base    uint32
	Variant Variant
	MAC     [6]byte
	Link    Link
	DMA     DMAOps

	dmaAddr uint64
	dma     []byte
	stride  int
	txIdx   int
	rxIdx   int
	stats   Stats
}

// DMASize returns the minimum DMA byte size required by [Device.Init] for
// any variant.
func DMASize() int {
	return DMABytes
}

// DMASize returns the DMA byte size that [Device.Init] needs for d's variant.
func (d *Device) DMASize() int {
	stride := d.descStride()
	return txCount*stride + rxCount*stride + txCount*bufSize + rxCount*bufSize
}

// Init initializes the MAC and descriptor rings. dmaAddr, the bus address of
// dma, must be 16-byte aligned, and 64-byte aligned with cache maintenance:
// that works on whole lines, which nothing else may share.
func (d *Device) Init(dmaAddr uint64, dma []byte) error {
	d.stride = d.descStride()
	if len(dma) < d.DMASize() {
		return ErrDMATooSmall
	}
	align := uint64(dmaAlign)
	if d.DMA.Clean != nil || d.DMA.Invalidate != nil {
		align = cacheLine
	}
	if dmaAddr%align != 0 {
		return ErrDMAAlign
	}
	d.dmaAddr = dmaAddr
	d.dma = dma[:d.DMASize()]
	d.stats = Stats{}
	return d.start()
}

// SetLink updates the MAC speed and duplex mode. On the AST2500 the speed
// bits only take effect with a software reset, which also restarts the rings:
// frames in flight are lost. Before [Device.Init] it only stores the link.
func (d *Device) SetLink(link Link) error {
	d.Link = link
	maccr, err := d.maccr()
	if err != nil {
		return err
	}
	if d.dma == nil {
		return nil // enabling the MAC would start DMA without rings
	}
	if d.Variant == VariantAST2500 {
		return d.start()
	}
	reg.Write(d.Base+offMACCR, maccr)
	return nil
}

// Stats returns the frame counters.
func (d *Device) Stats() Stats {
	return d.stats
}

// HardwareAddr6 returns the configured MAC address.
func (d *Device) HardwareAddr6() ([6]byte, error) {
	return d.MAC, nil
}

// SendOffsetEthFrame transmits a complete Ethernet frame.
func (d *Device) SendOffsetEthFrame(frame []byte) error {
	if len(frame) > maxFrame || len(frame) == 0 {
		return ErrBadFrame
	}
	d.dmaInvalidate(d.txDescOff(d.txIdx), d.stride)
	desc := d.txDesc(d.txIdx)
	if d.desc0(desc)&txDescOwn != 0 {
		d.stats.TxBusy++
		return ErrTXBusy
	}
	n := max(len(frame), minFrame)
	txbuf := d.txBuf(d.txIdx)
	clear(txbuf[:n])
	copy(txbuf, frame)
	// The MAC may take the descriptor as soon as it owns it, without waiting
	// for the doorbell, so the buffer has to be in memory first.
	d.dmaClean(d.txBufOff(d.txIdx), bufSize)

	addr := d.txBufAddr(d.txIdx)
	edotr := d.desc0(desc) & txDescEDOTR
	d.putDesc2(desc, uint32((addr>>32)&0x7)<<desc2AddrHighShift)
	d.putDesc3(desc, uint32(addr))
	d.putDesc0(desc, edotr|txDescFTS|txDescLTS|txDescOwn|uint32(n))
	d.dmaClean(d.txDescOff(d.txIdx), d.stride)
	reg.Write(d.Base+offNPTXPD, 1)
	d.txIdx = (d.txIdx + 1) % txCount
	d.stats.TxFrames++
	d.stats.TxBytes += uint64(len(frame))
	return nil
}

// SetEthRecvHandler is unsupported; use [Device.EthPoll].
func (d *Device) SetEthRecvHandler(handler func([]byte)) {}

// EthPoll receives one Ethernet frame into buf if available.
func (d *Device) EthPoll(buf []byte) (ethFrameOff, ethernetBytes int, err error) {
	d.dmaInvalidate(d.rxDescOff(d.rxIdx), d.stride)
	desc := d.rxDesc(d.rxIdx)
	d0 := d.desc0(desc)
	if d0&rxDescReady == 0 {
		return 0, 0, nil
	}
	defer func() {
		d.putDesc0(desc, d0&rxDescEDORR)
		d.dmaClean(d.rxDescOff(d.rxIdx), d.stride)
		d.rxIdx = (d.rxIdx + 1) % rxCount
	}()
	d.stats.countRxFlags(d0)
	if d0&rxDescErr != 0 {
		d.stats.RxErrors++
		return 0, 0, nil
	}
	if d0&(rxDescFRS|rxDescLRS) != rxDescFRS|rxDescLRS {
		d.stats.RxSplit++
		return 0, 0, nil
	}
	n := int(d0 & 0x3fff)
	if n > bufSize {
		return 0, 0, fmt.Errorf("ftgmac100: RX frame too large: %d", n)
	}
	if n >= fcsLen {
		n -= fcsLen
	}
	d.dmaInvalidate(d.rxBufOff(d.rxIdx), bufSize)
	if n > len(buf) {
		n = len(buf)
		d.stats.RxTrimmed++
	}
	copy(buf, d.rxBuf(d.rxIdx)[:n])
	d.stats.RxFrames++
	d.stats.RxBytes += uint64(n)
	return 0, n, nil
}

// MaxFrameSizeAndOffset returns Ethernet frame capacity and TX frame offset.
func (d *Device) MaxFrameSizeAndOffset() (maxFrameSize int, frameOff int) {
	return maxFrame, 0
}

// start resets the MAC and brings up the rings with the current link mode.
func (d *Device) start() error {
	maccr, err := d.maccr()
	if err != nil {
		return err
	}
	if err := d.reset(maccr & maccrSpeed); err != nil {
		return err
	}
	clear(d.dma)
	d.txIdx, d.rxIdx = 0, 0
	d.writeMAC()

	reg.Write(d.Base+offIER, 0)
	reg.Write(d.Base+offISR, intAll)
	// Leave TM (0x58, "Control Mode Register") at its reset value: the datasheet
	// marks it internal-test-only and the vendor u-boot and Linux drivers never
	// write it.

	d.putDesc0(d.txDesc(txCount-1), txDescEDOTR)
	for i := range rxCount {
		addr := d.rxBufAddr(i)
		d.putDesc2(d.rxDesc(i), uint32((addr>>32)&0x7)<<desc2AddrHighShift)
		d.putDesc3(d.rxDesc(i), uint32(addr))
		if i == rxCount-1 {
			d.putDesc0(d.rxDesc(i), rxDescEDORR)
		}
	}

	reg.Write(d.Base+offNPTXRBadR, uint32(d.txDescAddr(0)))
	reg.Write(d.Base+offRXRBadR, uint32(d.rxDescAddr(0)))
	if d.Variant == VariantAST2700 {
		reg.Write(d.Base+offTXRBadRHi, uint32(d.txDescAddr(0)>>32))
		reg.Write(d.Base+offRXRBadRHi, uint32(d.rxDescAddr(0)>>32))
	}

	// Match the vendor u-boot ftgmac100 driver: program only the TX/RX
	// descriptor-size fields [19:12] and leave the DMA burst-size fields at
	// their reset value.
	descUnits := uint32(d.stride / 8)
	dblac := reg.Read(d.Base+offDBLAC) &^ (uint32(0xff) << 12)
	dblac |= descUnits << 12 // RXDES_SIZE
	dblac |= descUnits << 16 // TXDES_SIZE
	reg.Write(d.Base+offDBLAC, dblac)
	reg.Write(d.Base+offAPTC, 1)
	reg.Write(d.Base+offRBSR, bufSize)

	d.dmaClean(0, len(d.dma))

	reg.Write(d.Base+offMACCR, maccr)
	return nil
}

// reset runs the software reset with the speed bits already in place. The
// AST2500 datasheet (16.5.1, steps 2 and 3) wants it twice, 10 us apart.
func (d *Device) reset(speed uint32) error {
	if d.Variant != VariantAST2500 {
		reg.SetBits32(uintptr(d.Base+offMACCR), maccrSWRst)
		return d.waitReset()
	}
	for i := range 2 {
		if i > 0 {
			time.Sleep(resetGap)
		}
		reg.Write(d.Base+offMACCR, speed|maccrSWRst)
		if err := d.waitReset(); err != nil {
			return err
		}
	}
	return nil
}

func (d *Device) waitReset() error {
	for range 1000000 {
		if reg.Read(d.Base+offMACCR)&maccrSWRst == 0 {
			return nil
		}
	}
	return ErrReset
}

func (d *Device) writeMAC() {
	maddr := uint32(d.MAC[0])<<8 | uint32(d.MAC[1])
	laddr := uint32(d.MAC[2])<<24 | uint32(d.MAC[3])<<16 | uint32(d.MAC[4])<<8 | uint32(d.MAC[5])
	reg.Write(d.Base+offMACMADR, maddr)
	reg.Write(d.Base+offMACLADR, laddr)
}

func (d *Device) maccr() (uint32, error) {
	link := d.Link
	if link.SpeedMbps == 0 {
		link = Link{SpeedMbps: 1000, FullDuplex: true}
	}
	maccr := uint32(maccrTXMAC | maccrRXMAC | maccrTXDMA | maccrRXDMA | maccrCRCAppend | maccrRMVLAN | maccrRXBroadcast)
	if link.FullDuplex {
		maccr |= maccrFullDuplex
	}
	switch link.SpeedMbps {
	case 1000:
		maccr |= maccrGigabit
	case 100:
		maccr |= maccrFast
	case 10:
	default:
		return 0, ErrBadLink
	}
	return maccr, nil
}

func (d *Device) descStride() int {
	if d.Variant == VariantAST2500 {
		return ast2500DescStride
	}
	return ast2700DescStride
}

func (d *Device) txDesc(i int) []byte { return d.dma[i*d.stride:][:d.stride] }
func (d *Device) rxDesc(i int) []byte {
	return d.dma[txCount*d.stride+i*d.stride:][:d.stride]
}

func (d *Device) txBuf(i int) []byte {
	return d.dma[d.txBufOff(i):][:bufSize]
}

func (d *Device) rxBuf(i int) []byte {
	return d.dma[d.rxBufOff(i):][:bufSize]
}

func (d *Device) txDescAddr(i int) uint64 { return d.dmaAddr + uint64(d.txDescOff(i)) }
func (d *Device) rxDescAddr(i int) uint64 { return d.dmaAddr + uint64(d.rxDescOff(i)) }
func (d *Device) txBufAddr(i int) uint64  { return d.dmaAddr + uint64(d.txBufOff(i)) }
func (d *Device) rxBufAddr(i int) uint64  { return d.dmaAddr + uint64(d.rxBufOff(i)) }

// desc0 reads the first descriptor word with one aligned load. The MAC writes
// the word in one bus cycle, and the four byte loads of a byte-slice decoder
// can straddle that write: a ready bit with the old, zero length drops the
// frame. The CPU and the MAC are little-endian on every supported target.
func (d *Device) desc0(desc []byte) uint32 {
	return atomic.LoadUint32((*uint32)(unsafe.Pointer(&desc[0])))
}

// putDesc0 writes the first descriptor word with one aligned store, for the
// same reason: it hands the descriptor to the MAC.
func (d *Device) putDesc0(desc []byte, v uint32) {
	atomic.StoreUint32((*uint32)(unsafe.Pointer(&desc[0])), v)
}

func (d *Device) putDesc2(desc []byte, v uint32) { binary.LittleEndian.PutUint32(desc[8:12], v) }
func (d *Device) putDesc3(desc []byte, v uint32) { binary.LittleEndian.PutUint32(desc[12:16], v) }

func (d *Device) txDescOff(i int) int { return i * d.stride }
func (d *Device) rxDescOff(i int) int { return txCount*d.stride + i*d.stride }
func (d *Device) txBufOff(i int) int  { return txCount*d.stride + rxCount*d.stride + i*bufSize }
func (d *Device) rxBufOff(i int) int {
	return txCount*d.stride + rxCount*d.stride + txCount*bufSize + i*bufSize
}

func (d *Device) dmaClean(off, size int) {
	if d.DMA.Clean != nil {
		d.DMA.Clean(uintptr(unsafe.Pointer(&d.dma[off])), uintptr(size))
	}
}

func (d *Device) dmaInvalidate(off, size int) {
	if d.DMA.Invalidate != nil {
		d.DMA.Invalidate(uintptr(unsafe.Pointer(&d.dma[off])), uintptr(size))
	}
}
