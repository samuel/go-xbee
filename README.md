# go-xbee

Go library and command-line utility for communicating with Digi XBee Zigbee
devices over an API-mode serial connection.

## Requirements

- Go 1.26 or later
- An XBee device running compatible Zigbee firmware and configured for API
  mode
- A serial connection to the device

The device must already be in API mode before opening the connection. `AP=1`
uses unescaped API frames; `AP=2` uses escaped API frames. `APIEnabled` reports
whether escaped mode is enabled.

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
		for event := range radio.EventChan() {
			switch event := event.(type) {
			case *xbee.ReceivePacket:
				fmt.Printf("received %x from %016x\n", event.Data, event.SourceAddress)
			default:
				fmt.Printf("XBee event: %#v\n", event)
			}
		}
	}()

	status, err := radio.Transmit(
		context.Background(),
		xbee.AddressBroadcast,
		xbee.Address16Unknown,
		0,
		0,
		[]byte("hello"),
	)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Delivery status: %s\n", status.DeliveryStatus)
}
```

`Transmit` waits for delivery status and returns an error if delivery fails.
Its context cancels the wait but cannot retract a request already sent.
`Commander.AT` provides cancellation and deadline support for local and remote
AT commands. All device commands, accessors, and scans accept `context.Context`
as their first argument.

`EventChan` is receive-only and closes after the reader exits. Its buffer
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
- `recv` listens for events until interrupted.

Discovery requires the XBee to be in API mode at the selected baud rate. A
factory-default XBee runs at 9600 baud, so pass `-b 9600` for an unconfigured
module.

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
