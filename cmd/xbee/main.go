package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"time"

	"samuelks.com/serial"
	"samuelks.com/xbee"
)

const usage = `Usage: xbee [-d DEVICE] [-b BAUD] COMMAND [ARGS]

Commands:
  ports
  info
  scan [DURATION]
  discover [DURATION]
  send SERIAL_HEX DATA
  flash IMAGE
  get NAME [NAME...]
  set [-w] NAME VALUE
  settings
  export [FILE]
  import [-w] FILE
  recv

Without -d DEVICE, each serial port is probed for an XBee at the baud rate set
by -b (default 115200) and the first one that answers is used.
`

// probeTimeout bounds each port open and AT response wait while probing for
// an XBee.
const probeTimeout = time.Second

func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out, errOut io.Writer) (runErr error) {
	flags := flag.NewFlagSet("xbee", flag.ContinueOnError)
	flags.SetOutput(errOut)
	var usageErr error
	flags.Usage = func() {
		_, usageErr = fmt.Fprint(errOut, usage)
	}
	device := flags.String("d", "", "Serial device path; discovered automatically when omitted")
	baud := flags.Int("b", 115200, "Serial baud rate")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return usageErr
		}
		return errors.Join(err, usageErr)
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
	case "flash":
		if len(args) != 2 {
			return fmt.Errorf("flash requires IMAGE\n\n%s", usage)
		}
	case "get":
		if len(args) < 2 {
			return fmt.Errorf("get requires at least one NAME\n\n%s", usage)
		}
	case "set":
		// Flags and arguments are validated by the set dispatch below.
	case "settings":
		if len(args) != 1 {
			return fmt.Errorf("%s does not accept arguments", command)
		}
	case "export":
		if len(args) > 2 {
			return fmt.Errorf("export accepts at most one FILE argument")
		}
	case "import":
		// Flags and arguments are validated by the import dispatch below.
	case "ports", "info", "recv":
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

	if command == "ports" {
		return printPorts(out)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if command == "flash" {
		return runFlash(ctx, *device, *baud, args[1], out, errOut)
	}

	switch command {
	case "get", "set", "settings", "export", "import":
		return runSettingsCommand(ctx, command, *device, *baud, args[1:], in, out, errOut)
	}

	radio, _, err := resolveRadio(ctx, *device, *baud, errOut)
	if err != nil {
		return err
	}
	defer func() {
		if err := radio.Close(); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("close XBee device: %w", err))
		}
	}()

	if command == "recv" {
		go printEvents(radio.Events(), out)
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
		status, err := radio.Transmit(ctx, xbee.TransmitRequest{Destination: address, Data: []byte(args[2])})
		if err != nil {
			return fmt.Errorf("transmit: %w", err)
		}
		if _, err := fmt.Fprintf(out, "Delivery status: %s\n", status.DeliveryStatus); err != nil {
			return err
		}
	}
	return nil
}

// openRadio opens the serial device and starts reading XBee frames from it,
// selecting escaped framing when the module answers in escaped mode. A
// module that answers in neither framing opens unescaped, preserving the
// behavior for modules that are busy or in the bootloader. The XBee
// instance owns the port and closes it when Close is called.
func openRadio(device string, baud int) (*xbee.XBee, error) {
	for _, mode := range []xbee.APIMode{xbee.APIUnescaped, xbee.APIEscaped} {
		radio, err := openRadioMode(device, baud, mode)
		if err != nil {
			return nil, err
		}
		if answersProbe(radio) {
			return radio, nil
		}
		if err := radio.Close(); err != nil {
			return nil, fmt.Errorf("close XBee after unanswered probe: %w", err)
		}
	}
	return openRadioMode(device, baud, xbee.APIUnescaped)
}

func openRadioMode(device string, baud int, mode xbee.APIMode) (*xbee.XBee, error) {
	port, err := xbee.OpenPort(device, baud)
	if err != nil {
		return nil, fmt.Errorf("open serial device: %w", err)
	}
	radio, err := xbee.OpenWithOptions(port, xbee.OpenOptions{APIMode: mode})
	if err != nil {
		if closeErr := port.Close(); closeErr != nil {
			return nil, errors.Join(fmt.Errorf("open XBee: %w", err), fmt.Errorf("close serial device after open failure: %w", closeErr))
		}
		return nil, fmt.Errorf("open XBee: %w", err)
	}
	return radio, nil
}

// probeCommand reads the serial number high register. Every Digi XBee's
// SH is 0x0013a200, which contains the 0x13 escape byte, so an escaped
// module's response only parses with escaped framing: the probe tells the
// framings apart, unlike a framing-neutral register such as HV whose
// response is identical in both modes.
var probeCommand = xbee.ATCommand{'S', 'H'}

// answersProbe reports whether the radio answers the probe command within
// the probe timeout.
func answersProbe(radio *xbee.XBee) bool {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	_, err := radio.AT(ctx, probeCommand, nil)
	return err == nil
}

// resolveRadio opens the radio on the given device, or the discovered one
// when device is empty. It returns the radio and the serial port path
// behind it.
func resolveRadio(ctx context.Context, device string, baud int, errOut io.Writer) (*xbee.XBee, string, error) {
	if device == "" {
		discovered, port, err := discoverRadio(ctx, baud)
		if err != nil {
			return nil, "", err
		}
		if _, err := fmt.Fprintf(errOut, "Discovered XBee on %s\n", portLabel(port)); err != nil {
			return nil, "", err
		}
		return discovered, port.Path, nil
	}
	radio, err := openRadio(device, baud)
	if err != nil {
		return nil, "", err
	}
	return radio, device, nil
}

// withRadio resolves the device, runs fn with it, and closes it, joining
// close errors into the result.
func withRadio(ctx context.Context, device string, baud int, errOut io.Writer, fn func(*xbee.XBee) error) (runErr error) {
	radio, _, err := resolveRadio(ctx, device, baud, errOut)
	if err != nil {
		return err
	}
	defer func() {
		if err := radio.Close(); err != nil {
			runErr = errors.Join(runErr, fmt.Errorf("close XBee device: %w", err))
		}
	}()
	return fn(radio)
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

func printPorts(out io.Writer) error {
	ports, err := serial.Ports()
	if err != nil {
		return fmt.Errorf("list serial ports: %w", err)
	}
	if len(ports) == 0 {
		_, err := fmt.Fprintln(out, "No serial ports found.")
		return err
	}
	for _, port := range ports {
		if _, err := fmt.Fprintln(out, portLabel(port)); err != nil {
			return err
		}
	}
	return nil
}

// discoverRadio probes each serial port at the given baud rate and returns
// the first one that answers a local AT command.
func discoverRadio(ctx context.Context, baud int) (*xbee.XBee, serial.PortInfo, error) {
	ports, err := serial.Ports()
	if err != nil {
		return nil, serial.PortInfo{}, fmt.Errorf("list serial ports: %w", err)
	}
	if len(ports) == 0 {
		return nil, serial.PortInfo{}, errors.New("no serial ports found; connect an XBee or pass -d DEVICE")
	}
	for _, port := range ports {
		if err := ctx.Err(); err != nil {
			return nil, serial.PortInfo{}, err
		}
		radio, err := probePort(ctx, port.Path, baud)
		if err != nil {
			continue
		}
		return radio, port, nil
	}
	labels := make([]string, len(ports))
	for i, port := range ports {
		labels[i] = portLabel(port)
	}
	return nil, serial.PortInfo{}, fmt.Errorf(
		"no XBee found at %d baud on:\n\t%s\nThe XBee must be in API mode (unescaped AP=1 or escaped AP=2) at this baud rate; pass -b BAUD or -d DEVICE",
		baud, strings.Join(labels, "\n\t"))
}

// probePort opens path at baud and returns its radio when the device answers
// a local AT command, trying unescaped framing first and then escaped.
func probePort(ctx context.Context, path string, baud int) (*xbee.XBee, error) {
	for _, mode := range []xbee.APIMode{xbee.APIUnescaped, xbee.APIEscaped} {
		radio, err := probePortMode(ctx, path, baud, mode)
		if err == nil {
			return radio, nil
		}
	}
	return nil, errors.New("no answer in either API framing")
}

func probePortMode(ctx context.Context, path string, baud int, mode xbee.APIMode) (*xbee.XBee, error) {
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	var opts serial.Options
	port, err := opts.Open(ctx, path, serial.Mode{BaudRate: baud, DataBits: 8})
	if err != nil {
		return nil, err
	}
	radio, err := xbee.OpenWithOptions(port, xbee.OpenOptions{APIMode: mode})
	if err != nil {
		// Open rejects only invalid parameters, but do not leak the port.
		_ = port.Close()
		return nil, err
	}
	if _, err := radio.AT(ctx, probeCommand, nil); err != nil {
		// Not an XBee in this framing; free the port for the next probe.
		_ = radio.Close()
		return nil, err
	}
	return radio, nil
}

func portLabel(port serial.PortInfo) string {
	if port.Description != "" {
		return fmt.Sprintf("%s (%s)", port.Path, port.Description)
	}
	return port.Path
}

func writeInfo(out io.Writer, format string, value any) error {
	_, err := fmt.Fprintf(out, format, value)
	return err
}

func printInfo(ctx context.Context, radio *xbee.XBee, out io.Writer) error {
	mode, err := radio.APIMode(ctx)
	if err != nil {
		return fmt.Errorf("read API mode: %w", err)
	}
	if err := writeInfo(out, "API mode: %s\n", mode); err != nil {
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
	if err := writeInfo(out, "Association indication: %s\n", association); err != nil {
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
