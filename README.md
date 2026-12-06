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
			case *xbee.TransmitStatus:
				fmt.Printf("transmit status: %s\n", event.DeliveryStatus)
			default:
				fmt.Printf("XBee event: %#v\n", event)
			}
		}
	}()

	if err := radio.Transmit(
		xbee.AddressBroadcast,
		xbee.Address16Unknown,
		0,
		0,
		[]byte("hello"),
	); err != nil {
		log.Fatal(err)
	}
}
```

`Transmit` returns after the request frame is written. Check the event channel
for the asynchronous `TransmitStatus` to learn whether the packet was delivered.
`EventChan` is receive-only and closes after the reader exits. Read events
promptly: the event channel has a bounded buffer, and events can be dropped if
it fills.

## Command-line utility

The utility accepts `-d` for the serial device and `-b` for the baud rate
(default `115200`):

```sh
go run ./cmd/xbee -d /dev/ttyUSB0 info
go run ./cmd/xbee -d /dev/ttyUSB0 scan
go run ./cmd/xbee -d /dev/ttyUSB0 discover 8s
go run ./cmd/xbee -d /dev/ttyUSB0 send 0013a20040abcdef hello
go run ./cmd/xbee -d /dev/ttyUSB0 recv
```

- `info` prints common device and network settings.
- `scan` performs an active scan (six seconds by default; optionally pass a
  Go duration).
- `discover` performs node discovery (six seconds by default; optionally pass
  a Go duration).
- `send` transmits the supplied text to the 64-bit address parsed as
  hexadecimal.
- `recv` listens for events until interrupted.

## Timeouts

Synchronous local and remote AT command calls have no built-in timeout; they
wait for a response or for the device to close. `NodeDiscover` and `ActiveScan`
take a duration that controls how long they collect responses.
