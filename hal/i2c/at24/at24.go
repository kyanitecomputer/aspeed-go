// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package at24 reads 24Cxx I2C EEPROMs that take a 16-bit byte address
// (24C32 to 24C512) over any embedded-go-hal I2C bus.
//
// The reader is read-only on purpose: board identity data is factory
// programmed, and a stray write cycle to it cannot be undone.
package at24

import (
	"errors"
	"fmt"
	"io"

	hali2c "src.kyanite.computer/embedded-go-hal/i2c"
)

// MaxSize is the largest EEPROM a 16-bit address reaches.
const MaxSize = 1 << 16

// Defaults.
const (
	defaultAddr    = 0x50
	defaultChunk   = 64
	defaultRetries = 2
)

// ErrConfig reports an unusable [Config].
var ErrConfig = errors.New("at24: invalid config")

// Config configures a [Reader].
type Config struct {
	// Bus is the I2C bus the EEPROM sits on. It has no default.
	Bus hali2c.Bus
	// Addr is the 7-bit device address.
	Addr uint16
	// Size is the capacity in bytes, up to [MaxSize]. It has no default.
	Size int
	// ChunkSize is the most bytes one bus transaction reads. A read never
	// has a page limit, but controllers and muxes may have a length limit.
	ChunkSize int
	// Retries is how many times a failed transaction is repeated.
	Retries int
}

// DefaultConfig returns the usual 24Cxx settings: address 0x50, 64 bytes per
// transaction and two retries. Bus and Size still have to be set.
func DefaultConfig() Config {
	return Config{
		Addr:      defaultAddr,
		ChunkSize: defaultChunk,
		Retries:   defaultRetries,
	}
}

// Normalize fills defaults and reports whether the configuration is usable.
func (c *Config) Normalize() error {
	if c.Addr == 0 {
		c.Addr = defaultAddr
	}
	if c.ChunkSize <= 0 {
		c.ChunkSize = defaultChunk
	}
	if c.Retries < 0 {
		c.Retries = 0
	}
	switch {
	case c.Bus == nil:
		return fmt.Errorf("%w: no bus", ErrConfig)
	case c.Addr > 0x7f:
		return fmt.Errorf("%w: address %#x", ErrConfig, c.Addr)
	case c.Size <= 0 || c.Size > MaxSize:
		return fmt.Errorf("%w: size %d", ErrConfig, c.Size)
	}
	return nil
}

// Reader reads an EEPROM. It implements [io.ReaderAt].
type Reader struct {
	cfg Config
}

var _ io.ReaderAt = (*Reader)(nil)

// New returns a reader for the EEPROM described by cfg.
func New(cfg Config) (*Reader, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	return &Reader{cfg: cfg}, nil
}

// Size returns the EEPROM capacity in bytes.
func (r *Reader) Size() int64 { return int64(r.cfg.Size) }

// ReadAt reads len(p) bytes starting at byte offset off. Past the end of the
// EEPROM it returns the bytes that exist and io.EOF, because the chip would
// wrap around to offset 0 instead.
func (r *Reader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("at24: negative offset %d", off)
	}
	n := 0
	for n < len(p) {
		pos := off + int64(n)
		if pos >= int64(r.cfg.Size) {
			return n, io.EOF
		}
		chunk := min(len(p)-n, r.cfg.ChunkSize, r.cfg.Size-int(pos))
		if err := r.readChunk(p[n:n+chunk], uint16(pos)); err != nil {
			return n, err
		}
		n += chunk
	}
	return n, nil
}

// readChunk does a random read: the two address bytes, then a repeated start
// and the data, which the chip streams from that address on.
func (r *Reader) readChunk(buf []byte, addr uint16) error {
	ptr := []byte{byte(addr >> 8), byte(addr)}
	var err error
	for range 1 + r.cfg.Retries {
		ops := []hali2c.Operation{{Write: ptr}, {Read: buf}}
		if err = r.cfg.Bus.Transaction(r.cfg.Addr, ops); err == nil {
			return nil
		}
	}
	return fmt.Errorf("at24: read %d bytes at %#04x: %w", len(buf), addr, err)
}
