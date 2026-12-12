# go-xbee

[![Go Reference](https://pkg.go.dev/badge/samuelks.com/xbee.svg)](https://pkg.go.dev/samuelks.com/xbee)

Go library and command-line utility for communicating with Digi XBee Zigbee
devices over an API-mode serial connection.

## Requirements

- Go 1.26 or later
- An XBee device running compatible Zigbee firmware and configured for API
  mode (unescaped `AP=1` or escaped `AP=2`)
- A serial connection to the device

## Install

```sh
go get samuelks.com/xbee
```

## Use the library

`OpenPort` opens a serial device. Pass it to `Open`, which takes ownership of
the port. `Close` closes the port and stops the reader.

```go
package main

import (
	"context"
	"fmt"
	"log"

	"samuelks.com/xbee"
)

func main() {
	port, err := xbee.OpenPort("/dev/ttyUSB0", 115200)
	if err != nil {
		log.Fatal(err)
	}

	radio, err := xbee.Open(port)
	if err != nil {
		log.Fatal(err)
	}
	defer func() {
		if err := radio.Close(); err != nil {
			log.Printf("close XBee: %v", err)
		}
	}()

	go func() {
		for event := range radio.Events() {
			switch event := event.(type) {
			case *xbee.ReceivePacket:
				fmt.Printf("received %x from %016x\n", event.Data, event.SourceAddress)
			default:
				fmt.Printf("XBee event: %#v\n", event)
			}
		}
	}()

	status, err := radio.Transmit(context.Background(), xbee.TransmitRequest{
		Destination: xbee.AddressBroadcast,
		Data:        []byte("hello"),
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Delivery status: %s\n", status.DeliveryStatus)
}
```

### Local and remote devices

`XBee` owns the connection: opening and closing, unsolicited events, data
transmission, node discovery, and active scans. It embeds `Device`, the
typed register API, so accessors like `radio.SerialNumber(ctx)` and
`radio.SetEncryptionEnabled(ctx, true)` work directly.

`RemoteDevice` returns a `Device` for a module elsewhere in the mesh, with
the same typed accessors running over remote AT commands:

```go
remote := radio.RemoteDevice(0x0013a20040abcdef, xbee.Address16Unknown, 0)
nodeID, err := remote.NodeIdentifier(ctx)
err = remote.SetNodeIdentifier(ctx, "sensor-3")
```

All device commands, accessors, and scans accept `context.Context` as
their first argument. `AT` sends any raw AT command on either device;
`WriteConfig` (WR), `ApplyChanges` (AC), `RestoreDefaults` (RE), and
`SoftwareReset` (FR) round out the register API. `SoftwareReset` answers OK
and then resets about two seconds later, announced as a `ModemStatus`
hardware-reset event on the open connection.

`Transmit` waits for delivery status and returns an error if delivery fails.
Its context cancels the wait but cannot retract a request already sent.
AT failures return `*ATError`, carrying the command and its status;
`errors.Is` maps it onto `ErrResponse`, `ErrInvalidCommand`,
`ErrInvalidParameter`, and `ErrTXFailure`.

### Framing and events

The device must already be in API mode: unescaped (`AP=1`) or escaped
(`AP=2`), selected with `APIMode` in `OpenOptions`. Escaped frames are
escaped and unescaped after the frame delimiter, with lengths and
checksums counting unescaped bytes. `APIMode` reports the configured mode,
and the command-line utility detects which framing a module uses
automatically.

`Events` is receive-only and closes after the reader exits. Its buffer
defaults to eight events and can be changed with `OpenWithOptions`. When
full, new unsolicited events are dropped and logged; read events promptly.
The event set is closed: `ModemStatus`, `*ATCommandResponse`,
`*RemoteATCommandResponse`, `*TransmitStatus`, `*ReceivePacket`,
`*RouteRecordIndicator`, and `UnknownFrame`.

## Command-line utility

The utility accepts `-d` for the serial device and `-b` for the baud rate
(default `115200`). Without `-d`, every serial port is probed at that baud
rate and the first one that answers a local AT command is used, so a single
attached XBee needs no flags at all:

```sh
go run ./cmd/xbee info
go run ./cmd/xbee -d /dev/ttyUSB0 info
go run ./cmd/xbee -d /dev/ttyUSB0 scan
go run ./cmd/xbee -d /dev/ttyUSB0 discover 8s
go run ./cmd/xbee -d /dev/ttyUSB0 send 0013a20040abcdef hello
go run ./cmd/xbee -d /dev/ttyUSB0 flash firmware.gbl
go run ./cmd/xbee get NI ID NT
go run ./cmd/xbee set NI garage-door
go run ./cmd/xbee settings
go run ./cmd/xbee export node.json
go run ./cmd/xbee import node.json
go run ./cmd/xbee -d /dev/ttyUSB0 recv
```

- `ports` lists the serial ports on the system.
- `info` prints common device and network settings.
- `scan` performs an active scan (six seconds by default; optionally pass a
  Go duration).
- `discover` performs node discovery (six seconds by default; optionally pass
  a Go duration).
- `send` transmits the supplied text to the 64-bit address parsed as
  hexadecimal.
- `flash IMAGE` writes a firmware image through the module's serial
  bootloader over XMODEM, without XCTU. The bootloader is entered with the
  `%P` command, or by holding a serial break, which also resets the module.
- `get NAME [NAME...]` prints setting values; one name prints only the
  value and several print `NAME: value` lines.
- `set [-w] NAME VALUE` writes one setting and applies it; `-w` also
  persists it with `WR`, which spends an NVM write cycle. A VALUE of `-`
  reads from stdin so encryption keys stay out of shell history. Settings
  that change the serial link (`AP`, `BD`) or the network (`ID`, `SC`,
  `EE`, `EO`, `NK`, `KY`, `DH`, `DL`) print warnings, and setting `AP`
  away from `1` requires `--force` because it drops the current connection
  at `AC` — a module already in `AP=2` is detected automatically.
- `settings` lists every known setting with its current value and a short
  description; write-only and unreadable entries are marked.
- `export [FILE]` writes every readable and writable setting as JSON, with
  the module identity in a `meta` block. It prints to stdout when FILE is
  omitted and overwrites FILE otherwise.
- `import [-w] FILE` validates the whole file before touching the module,
  writes each setting, and applies them with a single `AC`; `-w` persists.
  Settings absent from the file are left alone.
- `recv` listens for events until interrupted.

Setting names are the AT mnemonics (`NI`, `ID`, `NT`, ...), accepted
case-insensitively. Values use one text format per kind: strings as-is,
byte registers as hex (`0x`-prefixed), `uint` registers as decimal raw
values (`NT` counts 100 ms units), booleans as `true`/`false`, bitfields
as `Name|Name` or `None`, `BD` as a baud rate or an index, and `AP` as a
number. Keys never appear in an exported file because `KY`/`NK` are
write-only: hand-add them to a file, or use `set KY -`, to distribute keyed
configurations.

The settings commands run through the CLI's own registry — a table of AT
commands with text formats, bounds, and effect warnings — rather than the
library's typed accessors, which emit the same wire bytes for the same
registers. The split is deliberate: the library is a typed Go API, and the
CLI is a text and JSON codec.

Discovery requires the XBee to be in API mode (unescaped `AP=1` or escaped
`AP=2`) at the selected baud rate. A factory-default XBee runs at 9600 baud,
so pass `-b 9600` for an unconfigured module.

Firmware images ship in the zips on Digi's support site: `IMAGE` is a `.gbl`
file for XBee 3 and newer, or an `.ebl` file for S2/S2B/S2C. A failed or
cancelled transfer leaves the running firmware in place, so it is safe to
retry. Discovery only finds modules whose application responds; for a module
that is already in the bootloader, pass `-d DEVICE`.

## Timeouts

`OpenOptions.RequestTimeout` (10 seconds by default) bounds local AT,
remote AT, and transmit status waits as a ceiling on top of the caller's
context deadline. A `TransmitRequest` with `TOExtendedTxTimeout` scales the
transmit wait sevenfold to cover the module's extended retry window for
sleepy end devices. `NodeDiscover` and `ActiveScan` take a duration that
controls how long they collect responses.
