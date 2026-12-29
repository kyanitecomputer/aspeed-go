// SPDX-License-Identifier: Apache-2.0 OR MIT
// Copyright (c) The Kyanite Authors

// Package frontpanel drives the buttons between the front panel of a server and
// its host with the AST2500.
//
// A button of the panel goes to an even pin of the GPIO ports D and E, and the
// host is on the odd pin after it. The SoC can connect the two without any
// firmware, which is the safe state: the buttons work whatever the software
// does. While they are passed on, software can only press a button by cutting
// its pair for that time. After [Panel.TakeOver] the pairs are cut, and what a
// button of the panel does is up to the software.
//
// All levels are low for pressed. The connection stays over a watchdog reset of
// the SoC, and so does a cut. A loader therefore has to connect the buttons
// again before a panel is taken over: a BMC that no longer starts would leave
// them dead otherwise.
package frontpanel

import (
	"errors"
	"fmt"
	"sync"

	"src.kyanite.computer/aspeed-go/hal/gpio"
	"src.kyanite.computer/aspeed-go/hal/scu"
)

const (
	firstPin gpio.Pin = 24 // D0
	lastPin  gpio.Pin = 38 // E6
	portE    gpio.Pin = 32

	// The bits of the pairs in SCU8C, from D0 (AST2500 datasheet v1.8, "GPIO
	// Pass Through").
	firstPair = 8
	// The strap bits connect all four pairs of a port.
	strapD = 1 << 21
	strapE = 1 << 22
)

// Errors returned by the package.
var (
	// ErrConfig reports an unusable [Config].
	ErrConfig = errors.New("frontpanel: invalid config")
	// ErrButton reports a pin that is not a button of the panel.
	ErrButton = errors.New("frontpanel: no such button")
	// ErrHeld refuses to cut a button that somebody holds down.
	ErrHeld = errors.New("frontpanel: a button is held down")
	// ErrIgnored reports a system control unit that did not take a change.
	ErrIgnored = errors.New("frontpanel: the system control unit ignored the change")
)

// Config configures a [Panel].
type Config struct {
	// GPIO is the controller of the pins, which have to be GPIOs in the
	// system control unit. There must be only one for the whole program.
	GPIO *gpio.Controller
	// SCU connects the pairs.
	SCU scu.Unit
	// Buttons are the pins on the side of the panel, such as D0 for the pair
	// of D0 and D1.
	Buttons []gpio.Pin
}

// Panel is the buttons of a front panel. It is safe for concurrent use.
type Panel struct {
	unit scu.Unit
	all  uint32 // the bits of all pairs, for Abandon

	mu      sync.Mutex
	buttons []*button
	taken   bool
}

type button struct {
	panel, host *gpio.Line
	pair        uint32
	pressed     bool // by Press
}

// New returns the panel with its buttons passed on, also if an earlier program
// had taken them over. The host sees nothing of it.
//
// Pairs of the same port that are not in the config lose the connection that a
// hardware strap gave them, as the strap has only one bit for a port.
func New(cfg Config) (*Panel, error) {
	if cfg.GPIO == nil || len(cfg.Buttons) == 0 {
		return nil, fmt.Errorf("%w: it needs a GPIO controller and buttons", ErrConfig)
	}
	p := &Panel{unit: cfg.SCU}
	var straps uint32
	for _, pin := range cfg.Buttons {
		b, err := newButton(cfg.GPIO, pin)
		if err != nil {
			return nil, err
		}
		if p.all&b.pair != 0 {
			return nil, fmt.Errorf("%w: %s twice", ErrConfig, pin)
		}
		p.all |= b.pair
		p.buttons = append(p.buttons, b)
		if pin < portE {
			straps |= strapD
		} else {
			straps |= strapE
		}
	}
	// The host must not see a pin that is not driven, so the pins come before
	// the pairs, and the pairs before the strap goes.
	for _, b := range p.buttons {
		if err := errors.Join(b.panel.Release(), b.host.Drive(true)); err != nil {
			return nil, err
		}
	}
	if err := p.connect(p.all, true); err != nil {
		return nil, err
	}
	if p.unit.Read(scu.Strap)&straps != 0 {
		p.unit.Unlocked(func(w scu.Writer) { w.Write(scu.StrapClear, straps) })
		if p.unit.Read(scu.Strap)&straps != 0 {
			return nil, fmt.Errorf("%w: SCU70", ErrIgnored)
		}
	}
	for _, b := range p.buttons {
		if err := b.host.KeepOverReset(false); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func newButton(c *gpio.Controller, pin gpio.Pin) (*button, error) {
	if pin < firstPin || pin > lastPin || pin%2 != 0 {
		return nil, fmt.Errorf("%w: %s has no pair", ErrConfig, pin)
	}
	panel, err := c.Line(pin)
	if err != nil {
		return nil, err
	}
	host, err := c.Line(pin + 1)
	if err != nil {
		return nil, err
	}
	return &button{panel: panel, host: host, pair: 1 << (firstPair + (pin-firstPin)/2)}, nil
}

// connect connects or cuts pairs.
func (p *Panel) connect(pairs uint32, on bool) error {
	var want uint32
	if on {
		want = pairs
	}
	if p.unit.Read(scu.PinControl4)&pairs == want {
		return nil
	}
	p.unit.Update(scu.PinControl4, pairs, want)
	if p.unit.Read(scu.PinControl4)&pairs != want {
		return fmt.Errorf("%w: SCU8C", ErrIgnored)
	}
	return nil
}

func (p *Panel) button(pin gpio.Pin) (*button, error) {
	for _, b := range p.buttons {
		if b.panel.Pin() == pin {
			return b, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrButton, pin)
}

// held is whether somebody holds the button of the panel down.
func (b *button) held() (bool, error) {
	high, err := b.panel.IsHigh()
	return !high, err
}

// Held reports whether somebody holds a button of the panel down. It works in
// both states, and does not see what [Panel.Press] does.
func (p *Panel) Held(pin gpio.Pin) (bool, error) {
	b, err := p.button(pin)
	if err != nil {
		return false, err
	}
	return b.held()
}

// Press holds a button for the host until [Panel.Release]. The button of the
// panel has no effect meanwhile. While the buttons are passed on, a button that
// is held down is refused with [ErrHeld], as cutting it would let go of it.
//
// If a watchdog resets the SoC during a press, the pin becomes an input, and
// the host sees what the board pulls it to.
func (p *Panel) Press(pin gpio.Pin) error {
	b, err := p.button(pin)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if b.pressed {
		return nil
	}
	if !p.taken {
		if held, err := b.held(); err != nil || held {
			return errors.Join(err, fmt.Errorf("%w: %s", ErrHeld, pin))
		}
	}
	b.pressed = true
	for _, step := range []func() error{
		func() error { return b.host.SetHigh() }, // An earlier release may have failed.
		func() error { return b.host.KeepOverReset(false) },
		func() error { return p.connect(b.pair, false) },
		b.host.SetLow,
	} {
		if err := step(); err != nil {
			return errors.Join(err, p.letGo(b))
		}
	}
	return nil
}

// Release lets go of a button. It can be repeated after an error, and does
// nothing to a button that is not pressed.
func (p *Panel) Release(pin gpio.Pin) error {
	b, err := p.button(pin)
	if err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.letGo(b)
}

// letGo releases a button and gives its pair the state of the panel. If the pin
// does not go high, connecting the pair lets go of the button as well.
func (p *Panel) letGo(b *button) error {
	err := b.host.SetHigh()
	if p.taken && err == nil {
		// Without this a reset leaves the pin open while its pair is cut.
		if err = b.host.KeepOverReset(true); err == nil {
			if err = p.connect(b.pair, false); err == nil {
				b.pressed = false
				return nil
			}
		}
	}
	connected := p.connect(b.pair, true)
	if err == nil || connected == nil {
		b.pressed = false
	}
	// A pin that is still cut has to stay high over a reset.
	return errors.Join(err, connected, b.host.KeepOverReset(connected != nil && err == nil))
}

// TakeOver cuts all buttons, so that only [Panel.Press] reaches the host. It is
// refused with [ErrHeld] while a button is held down. After any error the
// buttons are passed on.
func (p *Panel) TakeOver() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.taken {
		return nil
	}
	for _, b := range p.buttons {
		held, err := b.held()
		if err != nil {
			return err
		}
		if held || b.pressed {
			return fmt.Errorf("%w: %s", ErrHeld, b.panel.Pin())
		}
	}
	p.taken = true
	for _, b := range p.buttons {
		if err := p.letGo(b); err != nil {
			return errors.Join(err, p.passOn())
		}
	}
	return nil
}

// PassOn connects the buttons of the panel with the host. One that [Panel.Press]
// holds follows with its release.
func (p *Panel) PassOn() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.passOn()
}

func (p *Panel) passOn() error {
	p.taken = false
	var errs []error
	for _, b := range p.buttons {
		if !b.pressed {
			errs = append(errs, p.letGo(b))
		}
	}
	return errors.Join(errs...)
}

// TakenOver reports whether the buttons are cut.
func (p *Panel) TakenOver() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.taken
}

// Abandon connects all buttons at once, also those that are pressed, without a
// lock and without an allocation. It is for a crash, after which the panel is
// not used again.
func (p *Panel) Abandon() { p.unit.UpdateInCrash(scu.PinControl4, 0, p.all) }
