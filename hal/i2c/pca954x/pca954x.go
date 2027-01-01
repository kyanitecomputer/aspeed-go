// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package pca954x drives the I2C switches with one enable bit per channel: the
// PCA9543, PCA9545, PCA9546 and PCA9548 and their TCA relatives. The PCA9540,
// PCA9542, PCA9544 and PCA9547 number their channels and do not fit.
//
// A board names the channels that may be used. The driver connects no other
// one, so parts behind them cannot be reached by mistake.
package pca954x

import (
	"errors"
	"fmt"
	"slices"
	"sync"

	hali2c "src.kyanite.computer/embedded-go-hal/i2c"
)

const channels = 8

var (
	// ErrConfig reports an unusable [Config].
	ErrConfig = errors.New("pca954x: invalid config")
	// ErrChannel reports a channel that the board does not allow.
	ErrChannel = errors.New("pca954x: channel not allowed")
	// ErrAddress reports a transaction with the switch itself on a channel.
	ErrAddress = errors.New("pca954x: address of the switch")
	// ErrConnected reports a channel that could not be disconnected.
	ErrConnected = errors.New("pca954x: channel still connected")
)

// Config configures a [Switch].
type Config struct {
	// Bus is the I2C bus the switch sits on. It has no default.
	Bus hali2c.Bus
	// Addr is the 7-bit address of the switch, 0x70 to 0x77.
	Addr uint16
	// Channels are the ones that may be connected.
	Channels []uint8
}

// Normalize reports whether the configuration is usable.
func (c *Config) Normalize() error {
	switch {
	case c.Bus == nil:
		return fmt.Errorf("%w: no bus", ErrConfig)
	case c.Addr < 0x70 || c.Addr > 0x77:
		return fmt.Errorf("%w: address %#x", ErrConfig, c.Addr)
	case len(c.Channels) == 0:
		return fmt.Errorf("%w: no channels", ErrConfig)
	}
	for _, n := range c.Channels {
		if n >= channels {
			return fmt.Errorf("%w: channel %d", ErrConfig, n)
		}
	}
	return nil
}

// Switch is an I2C switch. Its channels are safe for concurrent use.
type Switch struct {
	cfg Config
	mu  sync.Mutex
}

// New returns a driver for the switch described by cfg. It does not touch the
// bus yet.
func New(cfg Config) (*Switch, error) {
	if err := cfg.Normalize(); err != nil {
		return nil, err
	}
	cfg.Channels = slices.Clone(cfg.Channels)
	return &Switch{cfg: cfg}, nil
}

// Channel returns the bus behind channel n.
func (s *Switch) Channel(n uint8) (*Channel, error) {
	if !slices.Contains(s.cfg.Channels, n) {
		return nil, fmt.Errorf("%w: %d", ErrChannel, n)
	}
	return &Channel{s: s, n: n}, nil
}

// Channel is the bus behind one channel of a [Switch]. It is connected only
// during a transaction.
type Channel struct {
	s *Switch
	n uint8
}

var _ hali2c.Bus = (*Channel)(nil)

// Transaction implements [hali2c.Bus].
//
// It fails with [ErrConnected] if the channel could not be disconnected
// afterwards, even if the operations themselves went well.
func (c *Channel) Transaction(addr uint16, ops []hali2c.Operation) error {
	if addr == c.s.cfg.Addr {
		return ErrAddress // It would reach the switch, and could connect any channel.
	}
	c.s.mu.Lock()
	defer c.s.mu.Unlock()
	// The switch changes over at the stop condition, so this cannot be one
	// transaction with the operations.
	if err := c.s.connect(1 << c.n); err != nil {
		// The switch may have taken it all the same.
		return errors.Join(fmt.Errorf("pca954x: connect channel %d: %w", c.n, err), c.disconnect())
	}
	return errors.Join(c.s.cfg.Bus.Transaction(addr, ops), c.disconnect())
}

func (c *Channel) disconnect() error {
	err := c.s.connect(0)
	if err != nil {
		err = c.s.connect(0)
	}
	if err != nil {
		return fmt.Errorf("%w: %d: %w", ErrConnected, c.n, err)
	}
	return nil
}

func (s *Switch) connect(mask uint8) error {
	return hali2c.Write(s.cfg.Bus, s.cfg.Addr, []byte{mask})
}
