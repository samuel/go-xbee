package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"time"

	"samuelks.com/xbee"
)

var (
	flagBaud   = flag.Int("b", 115200, "Baud rate")
	flagDevice = flag.String("d", "", "Device path (e.g. /dev/ttyUSB0")
)

func main() {
	flag.Parse()

	port, err := xbee.OpenPort(*flagDevice, *flagBaud)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Failed to open serial port: %s\n", err)
		os.Exit(1)
	}

	xb, err := xbee.Open(port)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "Failed to open XBee device: %s\n", err)
		os.Exit(1)
	}
	defer func() {
		if err := xb.Close(); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "Failed to close XBee device: %s\n", err)
		}
	}()

	go func() {
		ch := xb.Events()
		for ev := range ch {
			fmt.Printf("%+v\n", ev)
			if rx, ok := ev.(*xbee.ReceivePacket); ok {
				if bytes.Equal(rx.Data, []byte("ping")) {
					if _, err := xb.Transmit(context.Background(), xbee.TransmitRequest{Destination: rx.SourceAddress, Data: []byte("pong")}); err != nil {
						slog.Warn("pong failed", "err", err)
					}
				}
			}
		}
	}()

	cmd := flag.Arg(0)
	switch cmd {
	case "server":
		// Do nothing for this
		time.Sleep(time.Hour)
	case "client":
		for {
			if _, err := xb.Transmit(context.Background(), xbee.TransmitRequest{Destination: xbee.AddressCoordinator, Data: []byte("ping")}); err != nil {
				slog.Warn("transmit failed", "err", err)
			}
			time.Sleep(time.Second * 5)
		}
	}
}
