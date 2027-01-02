# aspeed-go

Drivers in Go for the ASPEED chips found in most servers' management controllers. They run
on the main Arm cores without an operating system, under
[TamaGo](https://github.com/usbarmory/tamago). [Cairn](https://github.com/kyanitecomputer/cairn) is built on them. For the
small helper cores of the same chips see [aspeed-rs](https://github.com/kyanitecomputer/aspeed-rs).

> **Experimental.** Expect breaking changes.

## Drivers

| Package | Does | AST2500 | AST2600 | AST2700 |
|---|---|---|---|---|
| `hal/scu` | System control: resets, clocks, pin functions, behind one lock | yes | yes | |
| `hal/gpio` | Parallel GPIOs | yes | | |
| `hal/frontpanel` | Front panel buttons: passed on to the host by the SoC, or pressed by software | yes | | |
| `hal/adc` | Analog inputs | yes | | |
| `hal/pwmtach` | Measures the speed of fans and drives them | yes | | |
| `hal/i2c`, `hal/i2c/at24` | I2C master, and EEPROMs on it | yes | | |
| `hal/i2c/pca954x`, `hal/i2c/tmp75`, `hal/i2c/sbtsi` | I2C switches, and temperature sensors of boards and AMD processors. Work on any I2C bus | yes | yes | yes |
| `hal/uart`, `hal/uartroute` | UARTs 1 to 4 that receive by interrupt, and the way from the host's COM1 to UART4 | yes | | |
| `hal/hostbridge` | Closes the host's ways into the BMC (CVE-2019-6260) | yes | | |
| `hal/spi`, `hal/spinor` | Flash controller, and SPI NOR chips on it | yes | yes | yes |
| `hal/ftgmac100`, `hal/mdio` | Ethernet MAC and its management bus | yes | yes | yes |
| `hal/ast2500net`, `hal/ast2600net`, `hal/ast2700net` | Board bring-up for Ethernet | yes | yes | yes |
| `hal/aspeedgfx`, `hal/framebuffer`, `hal/edid` | Display output | | | yes |
| `hal/videoengine` | Captures and compresses the host's screen | | | yes |
| `hal/usb/ehci`, `hal/usb/vhub` | USB host and device, bring-up only | | | yes |
| `hal/otp` | One-time programmable memory | | | yes |

`hal/rtl8211e` and `hal/an8801r` are Ethernet PHYs, `hal/uart` has helpers for 16550 UARTs,
and `hal/timer` is a placeholder. The drivers for the AST2600 have only run in emulators.

Where a fitting interface exists, drivers implement
[embedded-go-hal](https://github.com/kyanitecomputer/embedded-go-hal), the only dependency.

## Use it

```sh
go get src.kyanite.computer/aspeed-go
```

For a register that has no driver there is `reg`:

```go
v := reg.Read32(0x1E6E2A00)
reg.SetBits32(0x1E780000, 1<<4) // read, modify, write
```

Generated register definitions are in
[aspeed-data](https://github.com/kyanitecomputer/aspeed-data/tree/main/aspeed-go-pac). The drivers here don't use them yet.

## Test it

```sh
go test ./...
```

The tests run on the host against models of the hardware. The [roadmap](ROADMAP.md) lists
what is planned.

## Contributing

The [contributing guide](https://github.com/kyanitecomputer/.github/blob/main/CONTRIBUTING.md) applies to all Kyanite repositories.
Working with an LLM? [AGENTS.md](AGENTS.md) is written for it, and
[Using LLMs](https://github.com/kyanitecomputer/.github/blob/main/CONTRIBUTING.md#using-llms) has the
rules. Please report vulnerabilities [in private](https://github.com/kyanitecomputer/.github/blob/main/SECURITY.md).

## License

[Apache-2.0](LICENSE-APACHE) or [MIT](LICENSE-MIT), at your option.
