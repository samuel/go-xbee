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
		slog.Error("failed to open serial port", "err", err)
		os.Exit(1)
	}

	xb, err := xbee.Open(port)
	if err != nil {
		slog.Error("failed to open XBee device", "err", err)
		os.Exit(1)
	}
	defer func() {
		if err := xb.Close(); err != nil {
			slog.Warn("failed to close XBee device", "err", err)
		}
	}()

	go func() {
		ch := xb.EventChan()
		for ev := range ch {
			fmt.Printf("%+v\n", ev)
			if rx, ok := ev.(*xbee.ReceivePacket); ok {
				if bytes.Equal(rx.Data, []byte("ping")) {
					// TODO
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
			if _, err := xb.Transmit(context.Background(), xbee.AddressCoordinator, xbee.Address16Unknown, 0, 0, []byte("ping")); err != nil {
				slog.Warn("transmit failed", "err", err)
			}
			time.Sleep(time.Second * 5)
		}
	}
}
