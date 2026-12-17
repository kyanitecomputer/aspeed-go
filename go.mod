module src.kyanite.computer/aspeed-go

go 1.26

// The only dependency is the interface module embedded-go-hal, which has
// none of its own; HAL drivers otherwise use only the reg package.

require src.kyanite.computer/embedded-go-hal v0.0.0-20261217200635-1a06b9d8f0f1
