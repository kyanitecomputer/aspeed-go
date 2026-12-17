# Agent guide — aspeed-go

Context for LLM agents working in this repository. Keep it accurate and generic;
put transient decisions and scratch notes in local (git-ignored) files, not here.

## What this is

The Go HAL for the main application cores of ASPEED SoCs (AST2600, AST2700), written for bare-metal TamaGo firmware. `hal/` holds one package per peripheral and `reg/` the register access primitives. See `README.md`.

## Checks

CI runs the org's reusable Go workflow with `GOWORK=off`. Run the same before
pushing:

```sh
gofmt -l . && go fix -diff ./... && go vet ./...
commentcheck ./...
golangci-lint run --config <kyanitecomputer/.github>/golangci.yml ./...
go test -race -shuffle=on ./...
```

`commentcheck` is built from `tools/` of the
[.github repository](https://github.com/kyanitecomputer/.github) (`go install
./cmd/...` there) and `golangci.yml` is in its root. golangci-lint is v2.16.0;
install it with the Go version this module uses.

## Comments

Follow the [Comments section of the org contributing guide](https://github.com/kyanitecomputer/.github/blob/main/CONTRIBUTING.md#comments).
In short: say why, not what; doc comments in godoc form starting with the
name; at most three lines inside a function; no commented-out code, narration
or change history; `TODO(#123)` only with an issue. When a change makes a
nearby comment untrue, fix or delete the comment in the same commit.
