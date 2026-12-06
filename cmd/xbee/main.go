package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"samuelks.com/xbee"
)

const usage = `Usage: xbee -d DEVICE [-b BAUD] COMMAND [ARGS]

Commands:
  info
  scan [DURATION]
  discover [DURATION]
  send SERIAL_HEX DATA
  recv
`

func main() {
	if err := run(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		slog.Error("XBee command failed", "err", err)
		os.Exit(1)
	}
}

func run(args []string, out, errOut io.Writer) (runErr error) {
	flags := flag.NewFlagSet("xbee", flag.ContinueOnError)
	flags.SetOutput(errOut)
	var usageErr error
	flags.Usage = func() {
		_, usageErr = fmt.Fprint(errOut, usage)
	}
	device := flags.String("d", "", "Serial device path")
	baud := flags.Int("b", 115200, "Serial baud rate")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return usageErr
		}
		return errors.Join(err, usageErr)
	}
	if *device == "" {
		return fmt.Errorf("a device is required (-d)\n\n%s", usage)
	}
	if *baud <= 0 {
		return fmt.Errorf("baud rate must be positive")
	}

	args = flags.Args()
	if len(args) == 0 {
		return fmt.Errorf("a command is required\n\n%s", usage)
	}
	command := args[0]
	var wait time.Duration
	var address uint64
	switch command {
	case "scan", "discover":
		if len(args) > 2 {
			return fmt.Errorf("%s accepts at most one duration argument", command)
		}
		wait = 6 * time.Second
		if len(args) == 2 {
			parsed, err := time.ParseDuration(args[1])
			if err != nil || parsed <= 0 {
				return fmt.Errorf("invalid %s duration %q: must be a positive Go duration", command, args[1])
			}
			wait = parsed
		}
	case "info", "recv":
		if len(args) != 1 {
			return fmt.Errorf("%s does not accept arguments", command)
		}
	case "send":
		if len(args) != 3 {
			return fmt.Errorf("send requires SERIAL_HEX and DATA\n\n%s", usage)
		}
		serial := strings.TrimPrefix(strings.TrimPrefix(args[1], "0x"), "0X")
		parsed, err := strconv.ParseUint(serial, 16, 64)
		if err != nil {
			return fmt.Errorf("invalid serial address %q: %w", args[1], err)
		}
		address = parsed
	default:
		return fmt.Errorf("unknown command %q\n\n%s", command, usage)
	}

	port, err := xbee.OpenPort(*device, *baud)
	if err != nil {
		return fmt.Errorf("open serial device: %w", err)
	}
	radio, err := xbee.Open(port)
	if err != nil {
		if closeErr := port.Close(); closeErr != nil {
			return errors.Join(fmt.Errorf("open XBee: %w", err), fmt.Errorf("close serial device after open failure: %w", closeErr))
		}
		return fmt.Errorf("open XBee: %w", err)
	}
	defer func() {
		if err := radio.Close(); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("close XBee device: %w", err))
		}
	}()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if command == "recv" {
		go printEvents(radio.EventChan(), out)
		<-ctx.Done()
		return nil
	}

	switch command {
	case "scan":
		devices, err := radio.ActiveScan(ctx, wait)
		if err != nil {
			return fmt.Errorf("active scan: %w", err)
		}
		if _, err := fmt.Fprintln(out, "Devices:"); err != nil {
			return err
		}
		for _, device := range devices {
			if _, err := fmt.Fprintf(out, "\t%+v\n", device); err != nil {
				return err
			}
		}
	case "discover":
		nodes, err := radio.NodeDiscover(ctx, wait)
		if err != nil {
			return fmt.Errorf("node discovery: %w", err)
		}
		if _, err := fmt.Fprintln(out, "Nodes:"); err != nil {
			return err
		}
		for _, node := range nodes {
			if _, err := fmt.Fprintf(out, "\t%v\n", node); err != nil {
				return err
			}
		}
	case "info":
		if err := printInfo(ctx, radio, out); err != nil {
			return err
		}
	case "send":
		status, err := radio.Transmit(ctx, address, xbee.Address16Unknown, 0, 0, []byte(args[2]))
		if err != nil {
			return fmt.Errorf("transmit: %w", err)
		}
		if _, err := fmt.Fprintf(out, "Delivery status: %s\n", status.DeliveryStatus); err != nil {
			return err
		}
	}
	return nil
}

func printEvents(events <-chan xbee.Event, out io.Writer) {
	for event := range events {
		if _, err := fmt.Fprintf(out, "%+v\n", event); err != nil {
			return
		}
		if packet, ok := event.(*xbee.ReceivePacket); ok {
			if _, err := fmt.Fprintf(out, "RX: %x\n", packet.Data); err != nil {
				return
			}
		}
	}
}

func writeInfo(out io.Writer, format string, value any) error {
	_, err := fmt.Fprintf(out, format, value)
	return err
}

func printInfo(ctx context.Context, radio *xbee.XBee, out io.Writer) error {
	escaped, err := radio.APIEnabled(ctx)
	if err != nil {
		return fmt.Errorf("read API mode: %w", err)
	}
	if err := writeInfo(out, "Escaped: %t\n", escaped); err != nil {
		return err
	}

	serial, err := radio.SerialNumber(ctx)
	if err != nil {
		return fmt.Errorf("read serial number: %w", err)
	}
	if err := writeInfo(out, "Serial number: %016x\n", serial); err != nil {
		return err
	}

	nodeID, err := radio.NodeIdentifier(ctx)
	if err != nil {
		return fmt.Errorf("read node identifier: %w", err)
	}
	if err := writeInfo(out, "Node identifier: %s\n", nodeID); err != nil {
		return err
	}

	deviceType, err := radio.DeviceTypeIdentifier(ctx)
	if err != nil {
		return fmt.Errorf("read device type: %w", err)
	}
	if err := writeInfo(out, "Device Type: %04x\n", deviceType); err != nil {
		return err
	}

	firmware, err := radio.FirmwareVersion(ctx)
	if err != nil {
		return fmt.Errorf("read firmware version: %w", err)
	}
	if err := writeInfo(out, "Firmware version: %04x\n", firmware); err != nil {
		return err
	}

	hardware, err := radio.HardwareVersion(ctx)
	if err != nil {
		return fmt.Errorf("read hardware version: %w", err)
	}
	if err := writeInfo(out, "Hardware version: %04x\n", hardware); err != nil {
		return err
	}

	association, err := radio.AssociationIndication(ctx)
	if err != nil {
		return fmt.Errorf("read association indication: %w", err)
	}
	if err := writeInfo(out, "Association indication: %d\n", association); err != nil {
		return err
	}

	extendedPAN, err := radio.ExtendedPANID(ctx)
	if err != nil {
		return fmt.Errorf("read extended PAN ID: %w", err)
	}
	if err := writeInfo(out, "Extended PAN ID: %016x\n", extendedPAN); err != nil {
		return err
	}

	operatingPAN, err := radio.OperatingExtendedPANID(ctx)
	if err != nil {
		return fmt.Errorf("read operating extended PAN ID: %w", err)
	}
	if err := writeInfo(out, "Operating extended PAN ID: %016x\n", operatingPAN); err != nil {
		return err
	}

	encryption, err := radio.EncryptionEnabled(ctx)
	if err != nil {
		return fmt.Errorf("read encryption setting: %w", err)
	}
	if err := writeInfo(out, "Encryption enabled: %t\n", encryption); err != nil {
		return err
	}

	options, err := radio.EncryptionOptions(ctx)
	if err != nil {
		return fmt.Errorf("read encryption options: %w", err)
	}
	if err := writeInfo(out, "Encryption options: %s\n", options); err != nil {
		return err
	}

	maxPayload, err := radio.MaximumRFPayloadBytes(ctx)
	if err != nil {
		return fmt.Errorf("read maximum RF payload: %w", err)
	}
	if err := writeInfo(out, "Maximum RF payload bytes: %d\n", maxPayload); err != nil {
		return err
	}

	discoveryTimeout, err := radio.NodeDiscoveryTimeout(ctx)
	if err != nil {
		return fmt.Errorf("read node discovery timeout: %w", err)
	}
	if err := writeInfo(out, "Node discovery timeout: %s\n", discoveryTimeout); err != nil {
		return err
	}

	discoveryOptions, err := radio.NodeDiscoveryOptions(ctx)
	if err != nil {
		return fmt.Errorf("read node discovery options: %w", err)
	}
	if err := writeInfo(out, "Node discovery options: %s\n", discoveryOptions); err != nil {
		return err
	}
	return nil
}
