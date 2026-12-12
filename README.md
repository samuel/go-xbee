# go-xbee

Go library and command-line utility for communicating with Digi XBee Zigbee
devices over an API-mode serial connection.

## Requirements

- Go 1.26 or later
- An XBee device running compatible Zigbee firmware and configured for API
  mode
- A serial connection to the device

The device must already be in API mode: unescaped (`AP=1`) or escaped
(`AP=2`, selected with `APIMode` in `OpenOptions`). `APIMode` reports the
configured mode, and the command-line utility detects which framing a module
uses automatically.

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

`Transmit` waits for delivery status and returns an error if delivery fails.
Its context cancels the wait but cannot retract a request already sent.
`Device.AT` provides cancellation and deadline support for local and remote
AT commands; `RemoteDevice` returns a `Device` for a remote module, so the
same typed accessors work over the mesh. All device commands, accessors, and
scans accept `context.Context` as their first argument.

`Events` is receive-only and closes after the reader exits. Its buffer
defaults to eight events and can be changed with `OpenWithOptions`. When full,
new unsolicited events are dropped and logged; read events promptly.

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

Discovery requires the XBee to be in API mode (unescaped `AP=1` or escaped
`AP=2`) at the selected baud rate. A factory-default XBee runs at 9600 baud,
so pass `-b 9600` for an unconfigured module.

Firmware images ship in the zips on Digi's support site: `IMAGE` is a `.gbl`
file for XBee 3 and newer, or an `.ebl` file for S2/S2B/S2C. A failed or
cancelled transfer leaves the running firmware in place, so it is safe to
retry. Discovery only finds modules whose application responds; for a module
that is already in the bootloader, pass `-d DEVICE`.

## Timeouts

Local AT, remote AT, and transmit status waits default to a 10-second timeout.
Set `OpenOptions.RequestTimeout` with `OpenWithOptions` to change it, or pass
your own deadline/cancellation context to `AT` or `Transmit`.
`NodeDiscover` and `ActiveScan` take a duration that controls how long they
collect responses.
