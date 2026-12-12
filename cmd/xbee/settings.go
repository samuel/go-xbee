package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"samuelks.com/xbee"
)

// valueKind selects the parse and format rules for a setting.
type valueKind int

const (
	kindString valueKind = iota
	kindHex
	kindUint
	kindBool
	kindBitfield
	kindEnum
	kindBaud
)

// effect classifies what changing a setting can do beyond the module itself.
type effect int

const (
	//nolint:unused // zero value of the effect enum
	effectNone effect = iota
	// effectConnection: serial link parameters change at AC.
	effectConnection
	// effectNetwork: joined devices may disassociate or rejoin.
	effectNetwork
)

// setting is one registry entry: an AT parameter the CLI can read, write,
// and describe in one canonical text format. The registry is the single
// source of truth for get, set, settings, export, and import.
type setting struct {
	name     string
	cmd      xbee.ATCommand
	kind     valueKind
	readable bool
	writable bool
	effect   effect
	desc     string

	// min and max bound uint and enum values; a zero max means unbounded.
	min, max uint64
	// isKey marks write-only 16-byte key settings that also accept the
	// empty (zero) key.
	isKey bool
	// names maps bit values to display names for bitfield settings.
	names map[uint64]string
}

var (
	atWrite        = xbee.ATCommand{'W', 'R'}
	atApplyChanges = xbee.ATCommand{'A', 'C'}
)

var standardBaudRates = []uint64{1200, 2400, 4800, 9600, 19200, 38400, 57600, 115200}

var securityOptionNames = map[uint64]string{
	1: "SendUnsecureKeyOTA",
	2: "UseTrustCenter",
}

var nodeDiscoveryOptionNames = map[uint64]string{
	1: "IncludeDeviceType",
	2: "IncludeLocalDevice",
}

var settings = []*setting{
	{name: "NI", cmd: xbee.ATCommand{'N', 'I'}, kind: kindString, readable: true, writable: true,
		desc: "node identifier"},
	{name: "ID", cmd: xbee.ATCommand{'I', 'D'}, kind: kindHex, readable: true, writable: true, effect: effectNetwork,
		desc: "extended PAN ID"},
	{name: "ZS", cmd: xbee.ATCommand{'Z', 'S'}, kind: kindUint, readable: true, writable: true, effect: effectNetwork, max: 2,
		desc: "Zigbee stack profile; 0 = Digi, 1 = Zigbee 2006, 2 = Zigbee PRO"},
	{name: "SC", cmd: xbee.ATCommand{'S', 'C'}, kind: kindHex, readable: true, writable: true, effect: effectNetwork,
		desc: "scan channels bitfield"},
	{name: "SD", cmd: xbee.ATCommand{'S', 'D'}, kind: kindUint, readable: true, writable: true, max: 7,
		desc: "scan duration exponent"},
	{name: "NT", cmd: xbee.ATCommand{'N', 'T'}, kind: kindUint, readable: true, writable: true, min: 32, max: 255,
		desc: "node discovery timeout in 100 ms units"},
	{name: "NO", cmd: xbee.ATCommand{'N', 'O'}, kind: kindBitfield, readable: true, writable: true, names: nodeDiscoveryOptionNames,
		desc: "node discovery options"},
	{name: "AR", cmd: xbee.ATCommand{'A', 'R'}, kind: kindUint, readable: true, writable: true, max: 255,
		desc: "aggregate routing notification; 0 = one broadcast, 255 = disabled, else x10 s"},
	{name: "EE", cmd: xbee.ATCommand{'E', 'E'}, kind: kindBool, readable: true, writable: true, effect: effectNetwork,
		desc: "encryption enabled"},
	{name: "EO", cmd: xbee.ATCommand{'E', 'O'}, kind: kindBitfield, readable: true, writable: true, effect: effectNetwork, names: securityOptionNames,
		desc: "encryption options"},
	{name: "KY", cmd: xbee.ATCommand{'K', 'Y'}, kind: kindHex, writable: true, effect: effectNetwork, isKey: true,
		desc: "16-byte link key; 0 sends the key in the clear"},
	{name: "NK", cmd: xbee.ATCommand{'N', 'K'}, kind: kindHex, writable: true, effect: effectNetwork, isKey: true,
		desc: "16-byte network key; 0 selects a random key (coordinator only)"},
	{name: "DD", cmd: xbee.ATCommand{'D', 'D'}, kind: kindHex, readable: true, writable: true,
		desc: "device type identifier"},
	{name: "CR", cmd: xbee.ATCommand{'C', 'R'}, kind: kindUint, readable: true, writable: true, min: 1, max: 63,
		desc: "PAN conflict report threshold"},
	{name: "BD", cmd: xbee.ATCommand{'B', 'D'}, kind: kindBaud, readable: true, writable: true, effect: effectConnection,
		desc: "serial baud rate"},
	{name: "AP", cmd: xbee.ATCommand{'A', 'P'}, kind: kindEnum, readable: true, writable: true, effect: effectConnection, max: 255,
		desc: "API mode; 1 = unescaped, 2 = escaped"},
	{name: "DH", cmd: xbee.ATCommand{'D', 'H'}, kind: kindHex, readable: true, writable: true, effect: effectNetwork,
		desc: "destination address high"},
	{name: "DL", cmd: xbee.ATCommand{'D', 'L'}, kind: kindHex, readable: true, writable: true, effect: effectNetwork,
		desc: "destination address low"},
	{name: "SH", cmd: xbee.ATCommand{'S', 'H'}, kind: kindHex, readable: true,
		desc: "serial number high"},
	{name: "SL", cmd: xbee.ATCommand{'S', 'L'}, kind: kindHex, readable: true,
		desc: "serial number low"},
	{name: "OP", cmd: xbee.ATCommand{'O', 'P'}, kind: kindHex, readable: true,
		desc: "operating extended PAN ID"},
	{name: "MY", cmd: xbee.ATCommand{'M', 'Y'}, kind: kindHex, readable: true,
		desc: "16-bit network address"},
	{name: "MP", cmd: xbee.ATCommand{'M', 'P'}, kind: kindHex, readable: true,
		desc: "16-bit parent network address"},
	{name: "NC", cmd: xbee.ATCommand{'N', 'C'}, kind: kindUint, readable: true,
		desc: "remaining children"},
	{name: "NP", cmd: xbee.ATCommand{'N', 'P'}, kind: kindUint, readable: true,
		desc: "maximum RF payload bytes"},
	{name: "VR", cmd: xbee.ATCommand{'V', 'R'}, kind: kindHex, readable: true,
		desc: "firmware version"},
	{name: "HV", cmd: xbee.ATCommand{'H', 'V'}, kind: kindHex, readable: true,
		desc: "hardware version"},
	{name: "AI", cmd: xbee.ATCommand{'A', 'I'}, kind: kindUint, readable: true,
		desc: "association indication"},
}

// atDevice is the device seam the settings commands run against.
// *xbee.XBee satisfies it.
type atDevice interface {
	AT(ctx context.Context, cmd xbee.ATCommand, val []byte) ([]byte, error)
}

// runSettingsCommand dispatches the settings commands: get, set, settings,
// export, and import. Their arguments are validated here, before any device
// is opened.
func runSettingsCommand(ctx context.Context, command, device string, baud int, args []string, in io.Reader, out, errOut io.Writer) error {
	switch command {
	case "get":
		want, err := validateGetNames(args)
		if err != nil {
			return err
		}
		return withRadio(ctx, device, baud, errOut, func(radio *xbee.XBee) error {
			return runGet(ctx, radio, want, out)
		})
	case "set":
		flags := flag.NewFlagSet("set", flag.ContinueOnError)
		flags.SetOutput(errOut)
		writeFlag := flags.Bool("w", false, "persist the change with WR")
		forceFlag := flags.Bool("force", false, "allow values that leave the CLI's API mode")
		if err := flags.Parse(args); err != nil {
			return parseFlagErr(err)
		}
		rest := flags.Args()
		if len(rest) != 2 {
			return fmt.Errorf("set requires NAME and VALUE\n\n%s", usage)
		}
		value := rest[1]
		if value == "-" {
			line, err := readStdinValue(in)
			if err != nil {
				return err
			}
			value = line
		}
		s, val, raw, err := validateSetInput(rest[0], value, *forceFlag)
		if err != nil {
			return err
		}
		return withRadio(ctx, device, baud, errOut, func(radio *xbee.XBee) error {
			return applySet(ctx, radio, s, val, raw, *writeFlag, out, errOut)
		})
	case "settings":
		return withRadio(ctx, device, baud, errOut, func(radio *xbee.XBee) error {
			return runSettings(ctx, radio, out)
		})
	case "export":
		var file string
		if len(args) > 0 {
			file = args[0]
		}
		return withRadio(ctx, device, baud, errOut, func(radio *xbee.XBee) error {
			return runExport(ctx, radio, file, out, errOut)
		})
	case "import":
		flags := flag.NewFlagSet("import", flag.ContinueOnError)
		flags.SetOutput(errOut)
		writeFlag := flags.Bool("w", false, "persist the applied settings with WR")
		forceFlag := flags.Bool("force", false, "allow values that leave the CLI's API mode")
		if err := flags.Parse(args); err != nil {
			return parseFlagErr(err)
		}
		rest := flags.Args()
		if len(rest) != 1 {
			return fmt.Errorf("import requires FILE\n\n%s", usage)
		}
		applies, meta, err := parseSettingsFile(rest[0], in, *forceFlag)
		if err != nil {
			return err
		}
		return withRadio(ctx, device, baud, errOut, func(radio *xbee.XBee) error {
			return applySettings(ctx, radio, applies, meta, *writeFlag, out, errOut)
		})
	}
	return fmt.Errorf("unknown settings command %q", command)
}

// parseFlagErr reports a subcommand flag parse error, treating -h as help.
func parseFlagErr(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}

// readStdinValue reads one line of trimmed text from in.
func readStdinValue(in io.Reader) (string, error) {
	scanner := bufio.NewScanner(in)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return "", fmt.Errorf("read value from stdin: %w", err)
		}
		return "", errors.New("expected a value on stdin")
	}
	return strings.TrimSpace(scanner.Text()), nil
}

// validateGetNames resolves read requests before any device is opened.
func validateGetNames(names []string) ([]*setting, error) {
	var unknown, unreadable []string
	want := make([]*setting, 0, len(names))
	for _, name := range names {
		s, ok := findSetting(name)
		if !ok {
			unknown = append(unknown, name)
			continue
		}
		if !s.readable {
			unreadable = append(unreadable, s.name)
			continue
		}
		want = append(want, s)
	}
	if len(unknown) > 0 {
		return nil, fmt.Errorf("unknown settings %s; valid names: %s", strings.Join(unknown, ", "), settingNames())
	}
	if len(unreadable) > 0 {
		return nil, fmt.Errorf("%s cannot be read: write-only", strings.Join(unreadable, ", "))
	}
	return want, nil
}

// validateSetInput resolves, parses, and guards one write before any device
// is opened. It returns the setting, its parsed value, and the encoded
// parameter bytes.
func validateSetInput(name, text string, force bool) (*setting, any, []byte, error) {
	s, ok := findSetting(name)
	if !ok {
		return nil, nil, nil, fmt.Errorf("unknown setting %q; valid names: %s", name, settingNames())
	}
	if !s.writable {
		return nil, nil, nil, fmt.Errorf("%s is read-only", s.name)
	}
	val, err := s.parseValue(text)
	if err != nil {
		return nil, nil, nil, err
	}
	if err := checkEnumForce(s, val, force, "set"); err != nil {
		return nil, nil, nil, err
	}
	return s, val, s.encodeValue(val), nil
}

// checkEnumForce rejects AP values that drop the current connection unless
// force is set.
func checkEnumForce(s *setting, val any, force bool, verb string) error {
	if s.kind != kindEnum || force {
		return nil
	}
	switch v := val.(uint64); v {
	case 1:
		return nil
	case uint64(xbee.APIEscaped):
		return fmt.Errorf("%s 2 switches the module to escaped framing at AC and drops this connection; pass --force to %s it (the CLI detects escaped framing on the next run)", s.name, verb)
	default:
		return fmt.Errorf("%s %d switches the module out of API mode at AC and drops this connection; pass --force to %s it", s.name, v, verb)
	}
}

func findSetting(name string) (*setting, bool) {
	for _, s := range settings {
		if strings.EqualFold(s.name, name) {
			return s, true
		}
	}
	return nil, false
}

func settingNames() string {
	names := make([]string, len(settings))
	for i, s := range settings {
		names[i] = s.name
	}
	return strings.Join(names, " ")
}

// runGet reads the named settings and prints their values: a single name
// prints only the value, several print NAME: value lines.
func runGet(ctx context.Context, dev atDevice, want []*setting, out io.Writer) error {
	for _, s := range want {
		readCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		b, err := dev.AT(readCtx, s.cmd, nil)
		cancel()
		if err == nil {
			var v any
			v, err = s.decodeValue(b)
			if err == nil {
				if len(want) == 1 {
					_, err = fmt.Fprintln(out, s.formatValue(v))
				} else {
					_, err = fmt.Fprintf(out, "%s: %s\n", s.name, s.formatValue(v))
				}
				if err != nil {
					return err
				}
				continue
			}
		}
		return fmt.Errorf("read %s: %w", s.name, err)
	}
	return nil
}

// runSettings prints every registry entry with its current value.
func runSettings(ctx context.Context, dev atDevice, out io.Writer) error {
	for _, s := range settings {
		value := "-"
		if s.readable {
			readCtx, cancel := context.WithTimeout(ctx, probeTimeout)
			b, err := dev.AT(readCtx, s.cmd, nil)
			cancel()
			if err != nil {
				value = fmt.Sprintf("(error: %v)", err)
			} else if v, derr := s.decodeValue(b); derr != nil {
				value = fmt.Sprintf("(error: %v)", derr)
			} else {
				value = s.formatValue(v)
			}
		}
		if _, err := fmt.Fprintf(out, "%-4s %-24s %s\n", s.name, value, s.desc); err != nil {
			return err
		}
	}
	return nil
}

// applySet writes one setting, persists it with -w, applies it, and prints
// the resulting value.
func applySet(ctx context.Context, dev atDevice, s *setting, val any, raw []byte, write bool, out, errOut io.Writer) error {
	if err := warnEffect(s, raw, errOut); err != nil {
		return err
	}
	if _, err := dev.AT(ctx, s.cmd, raw); err != nil {
		return fmt.Errorf("set %s: %w", s.name, err)
	}
	var persistErr error
	if write {
		if _, err := dev.AT(ctx, atWrite, nil); err != nil {
			persistErr = err
			if _, werr := fmt.Fprintf(errOut, "Warning: could not persist %s with WR: %v\n", s.name, err); werr != nil {
				return werr
			}
		}
	}
	if _, err := dev.AT(ctx, atApplyChanges, nil); err != nil {
		return fmt.Errorf("apply changes: %w; %s is staged on the module and takes effect at the next AC or reset, so set it back and apply to clear it", err, s.name)
	}
	if err := printSetResult(ctx, dev, s, val, out, errOut); err != nil {
		return err
	}
	if persistErr != nil {
		return fmt.Errorf("%s applied but not persisted: WR failed: %w", s.name, persistErr)
	}
	return nil
}

// printSetResult reports a completed set: the read-back value, the written
// value for write-only settings, or a reconnect hint for settings that
// change the serial link.
func printSetResult(ctx context.Context, dev atDevice, s *setting, val any, out, errOut io.Writer) error {
	switch {
	case !s.readable:
		_, err := fmt.Fprintf(out, "%s: %s (write-only, not read back)\n", s.name, s.formatValue(val))
		return err
	case s.effect == effectConnection:
		if s.kind == kindBaud {
			rate := s.formatValue(val)
			_, err := fmt.Fprintf(out, "%s: %s; takes effect at AC, reconnect with -b %s\n", s.name, rate, rate)
			return err
		}
		switch v := val.(uint64); v {
		case uint64(xbee.APIEscaped):
			_, err := fmt.Fprintf(out, "%s: 2; takes effect at AC and drops this connection, rerun and the CLI detects escaped framing\n", s.name)
			return err
		case uint64(xbee.APIUnescaped):
			_, err := fmt.Fprintf(out, "%s: 1; takes effect at AC and drops this connection, rerun and the CLI detects unescaped framing\n", s.name)
			return err
		}
		_, err := fmt.Fprintf(out, "%s: %s; takes effect at AC, the module now speaks a mode this CLI cannot detect\n", s.name, s.formatValue(val))
		return err
	}
	readCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	b, err := dev.AT(readCtx, s.cmd, nil)
	cancel()
	if err == nil {
		var v any
		if v, err = s.decodeValue(b); err == nil {
			_, perr := fmt.Fprintf(out, "%s: %s\n", s.name, s.formatValue(v))
			return perr
		}
	}
	if _, werr := fmt.Fprintf(errOut, "Warning: could not read back %s: %v\n", s.name, err); werr != nil {
		return werr
	}
	_, perr := fmt.Fprintf(out, "%s: %s\n", s.name, s.formatValue(val))
	return perr
}

// warnEffect reports what changing a setting can affect.
func warnEffect(s *setting, raw []byte, errOut io.Writer) error {
	switch s.effect {
	case effectConnection:
		if s.kind == kindBaud {
			_, err := fmt.Fprintf(errOut, "Warning: %s takes effect at AC; reconnect with -b <new rate> to keep talking.\n", s.name)
			return err
		}
		_, err := fmt.Fprintf(errOut, "Warning: %s changes the serial frame mode at AC; this connection drops until the CLI redetects framing.\n", s.name)
		return err
	case effectNetwork:
		if _, err := fmt.Fprintf(errOut, "Warning: changing %s can disassociate or rejoin devices on the network.\n", s.name); err != nil {
			return err
		}
		if s.isKey && len(raw) == 0 {
			if s.name == "KY" {
				_, err := fmt.Fprintln(errOut, "Warning: a zero KY makes the coordinator send the network key in the clear.")
				return err
			}
			_, err := fmt.Fprintln(errOut, "Warning: a zero NK makes the module select a random network key.")
			return err
		}
	}
	return nil
}

// settingApply is one validated entry from an import file.
type settingApply struct {
	s   *setting
	val any
	raw []byte
}

// parseSettingsFile reads and validates an import file without touching a
// device. It reports every problem at once.
func parseSettingsFile(path string, in io.Reader, force bool) ([]settingApply, map[string]string, error) {
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(in)
		if err != nil {
			return nil, nil, fmt.Errorf("read settings from stdin: %w", err)
		}
	} else {
		data, err = os.ReadFile(path)
		if err != nil {
			return nil, nil, fmt.Errorf("read settings file: %w", err)
		}
	}
	var doc struct {
		Meta     map[string]string          `json:"meta"`
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, nil, fmt.Errorf("decode settings file: %w", err)
	}
	if len(doc.Settings) == 0 {
		return nil, nil, errors.New("settings file contains no settings")
	}
	var errs []error
	var applies []settingApply
	for _, name := range slices.Sorted(maps.Keys(doc.Settings)) {
		rawValue := doc.Settings[name]
		s, ok := findSetting(name)
		if !ok {
			errs = append(errs, fmt.Errorf("unknown setting %q; valid names: %s", name, settingNames()))
			continue
		}
		if !s.writable {
			errs = append(errs, fmt.Errorf("%s is read-only", s.name))
			continue
		}
		text, err := jsonText(s, rawValue)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		val, err := s.parseValue(text)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := checkEnumForce(s, val, force, "import"); err != nil {
			errs = append(errs, err)
			continue
		}
		applies = append(applies, settingApply{s: s, val: val, raw: s.encodeValue(val)})
	}
	if len(errs) > 0 {
		return nil, nil, errors.Join(errs...)
	}
	return applies, doc.Meta, nil
}

// applySettings writes every entry, persists and applies once, and reports
// per-setting failures without aborting the rest of the file.
func applySettings(ctx context.Context, dev atDevice, applies []settingApply, meta map[string]string, write bool, out, errOut io.Writer) error {
	for _, a := range applies {
		if err := warnEffect(a.s, a.raw, errOut); err != nil {
			return err
		}
	}
	if err := warnMetaMismatch(ctx, dev, meta, errOut); err != nil {
		return err
	}
	var failed []string
	for _, a := range applies {
		if _, err := dev.AT(ctx, a.s.cmd, a.raw); err != nil {
			failed = append(failed, fmt.Sprintf("%s: %v", a.s.name, err))
		}
	}
	var applyErrs []error
	if write {
		if _, err := dev.AT(ctx, atWrite, nil); err != nil {
			applyErrs = append(applyErrs, fmt.Errorf("applied but not persisted: WR failed: %w", err))
		}
	}
	if _, err := dev.AT(ctx, atApplyChanges, nil); err != nil {
		applyErrs = append(applyErrs, fmt.Errorf("apply changes: %w; staged settings take effect at the next AC or reset", err))
	}
	if _, err := fmt.Fprintf(out, "Applied %d of %d settings.\n", len(applies)-len(failed), len(applies)); err != nil {
		return err
	}
	for _, f := range failed {
		if _, err := fmt.Fprintf(out, "\tfailed %s\n", f); err != nil {
			return err
		}
	}
	if len(failed) > 0 {
		applyErrs = append(applyErrs, fmt.Errorf("%d setting(s) failed to apply", len(failed)))
	}
	return errors.Join(applyErrs...)
}

// warnMetaMismatch warns when a file's recorded identity does not match the
// attached module.
func warnMetaMismatch(ctx context.Context, dev atDevice, meta map[string]string, errOut io.Writer) error {
	if len(meta) == 0 {
		return nil
	}
	current := func(names ...string) string {
		var joined strings.Builder
		for _, name := range names {
			if v, ok := readMetaValue(ctx, dev, name); ok {
				joined.WriteString(strings.TrimPrefix(v, "0x"))
			}
		}
		return joined.String()
	}
	for _, check := range []struct {
		key   string
		names []string
	}{
		{"serial", []string{"SH", "SL"}},
		{"firmware", []string{"VR"}},
		{"hardware", []string{"HV"}},
	} {
		want, ok := meta[check.key]
		if !ok {
			continue
		}
		if got := current(check.names...); got != "" && got != strings.TrimPrefix(want, "0x") {
			if _, err := fmt.Fprintf(errOut, "Warning: file %s is %s but the module reports %s.\n", check.key, want, got); err != nil {
				return err
			}
		}
	}
	return nil
}

// readMetaValue reads one identity setting, reporting failure as !ok.
func readMetaValue(ctx context.Context, dev atDevice, name string) (string, bool) {
	s, ok := findSetting(name)
	if !ok {
		return "", false
	}
	readCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	b, err := dev.AT(readCtx, s.cmd, nil)
	if err != nil {
		return "", false
	}
	v, err := s.decodeValue(b)
	if err != nil {
		return "", false
	}
	return s.formatValue(v), true
}

// runExport writes every readable and writable setting as JSON to the file
// argument or stdout.
func runExport(ctx context.Context, dev atDevice, file string, out, errOut io.Writer) error {
	doc := map[string]any{}
	for _, s := range settings {
		if !s.readable || !s.writable {
			continue
		}
		readCtx, cancel := context.WithTimeout(ctx, probeTimeout)
		b, err := dev.AT(readCtx, s.cmd, nil)
		cancel()
		if err == nil {
			var v any
			if v, err = s.decodeValue(b); err == nil {
				doc[s.name] = jsonValue(s, v)
				continue
			}
		}
		if _, werr := fmt.Fprintf(errOut, "Warning: could not read %s: %v\n", s.name, err); werr != nil {
			return werr
		}
	}
	meta := map[string]string{}
	var serial strings.Builder
	for _, name := range []string{"SH", "SL"} {
		if v, ok := readMetaValue(ctx, dev, name); ok {
			serial.WriteString(strings.TrimPrefix(v, "0x"))
		}
	}
	if serial.Len() > 0 {
		meta["serial"] = serial.String()
	}
	for _, m := range []struct {
		key, setting string
	}{{"firmware", "VR"}, {"hardware", "HV"}} {
		if v, ok := readMetaValue(ctx, dev, m.setting); ok {
			meta[m.key] = strings.TrimPrefix(v, "0x")
		}
	}
	payload := struct {
		Meta     map[string]string `json:"meta,omitempty"`
		Settings map[string]any    `json:"settings"`
	}{meta, doc}
	encoded, err := json.MarshalIndent(payload, "", "  ")
	if err != nil {
		return fmt.Errorf("encode settings: %w", err)
	}
	encoded = append(encoded, '\n')
	if file == "" {
		_, err = out.Write(encoded)
		return err
	}
	if err := os.WriteFile(file, encoded, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", file, err)
	}
	return nil
}

// jsonText converts a JSON value into the CLI text form for setting s.
func jsonText(s *setting, raw json.RawMessage) (string, error) {
	switch s.kind {
	case kindUint, kindBaud:
		var n int64
		if err := json.Unmarshal(raw, &n); err != nil {
			return "", fmt.Errorf("%s must be a JSON number", s.name)
		}
		return strconv.FormatInt(n, 10), nil
	case kindBool:
		var b bool
		if err := json.Unmarshal(raw, &b); err != nil {
			return "", fmt.Errorf("%s must be a JSON boolean", s.name)
		}
		if b {
			return "true", nil
		}
		return "false", nil
	default:
		var str string
		if err := json.Unmarshal(raw, &str); err != nil {
			return "", fmt.Errorf("%s must be a JSON string", s.name)
		}
		return str, nil
	}
}

// jsonValue returns the JSON representation of a setting value.
func jsonValue(s *setting, v any) any {
	switch s.kind {
	case kindUint, kindBaud:
		return v.(uint64)
	case kindBool:
		return v.(bool)
	default:
		return s.formatValue(v)
	}
}

// parseValue converts CLI text into a setting value.
func (s *setting) parseValue(text string) (any, error) {
	switch s.kind {
	case kindString:
		if len(text) > 20 {
			return nil, fmt.Errorf("%s must be at most 20 bytes", s.name)
		}
		for _, b := range []byte(text) {
			if b < 0x20 || b > 0x7e {
				return nil, fmt.Errorf("%s must contain printable ASCII", s.name)
			}
		}
		return text, nil
	case kindHex:
		if s.isKey && (text == "" || text == "0") {
			// The zero key.
			return []byte{}, nil
		}
		b, err := hex.DecodeString(strings.TrimPrefix(strings.ToLower(text), "0x"))
		if err != nil {
			return nil, fmt.Errorf("%s must be hexadecimal bytes", s.name)
		}
		if s.isKey && len(b) != 16 {
			return nil, fmt.Errorf("%s must be 16 bytes or 0 for the zero key", s.name)
		}
		return b, nil
	case kindUint, kindEnum:
		v, err := strconv.ParseUint(text, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s must be a decimal number", s.name)
		}
		if v < s.min || (s.max > 0 && v > s.max) {
			return nil, fmt.Errorf("%s must be between %d and %d", s.name, s.min, s.max)
		}
		return v, nil
	case kindBool:
		switch strings.ToLower(text) {
		case "0", "false":
			return false, nil
		case "1", "true":
			return true, nil
		}
		return nil, fmt.Errorf("%s must be 0, 1, true, or false", s.name)
	case kindBitfield:
		if strings.EqualFold(text, "None") {
			return uint64(0), nil
		}
		if v, err := strconv.ParseUint(text, 0, 64); err == nil {
			return v, nil
		}
		var value uint64
		for part := range strings.SplitSeq(text, "|") {
			var found bool
			for bit, name := range s.names {
				if name == part {
					value |= bit
					found = true
					break
				}
			}
			if !found {
				return nil, fmt.Errorf("%s has no option %q", s.name, part)
			}
		}
		return value, nil
	case kindBaud:
		v, err := strconv.ParseUint(text, 10, 64)
		if err != nil {
			return nil, errors.New("BD must be a decimal baud rate or an index 0-7")
		}
		if v <= 7 {
			return standardBaudRates[v], nil
		}
		if v >= 0x80 && v <= 0xE1000 {
			return v, nil
		}
		return nil, errors.New("BD must be a standard rate (1200-115200), an index 0-7, or a raw value from 128 to 0xE1000")
	}
	return nil, fmt.Errorf("%s: unhandled kind", s.name)
}

// encodeValue converts a parsed value to the AT parameter bytes.
func (s *setting) encodeValue(v any) []byte {
	switch s.kind {
	case kindString:
		return []byte(v.(string))
	case kindHex:
		return v.([]byte)
	case kindUint, kindEnum:
		return encodeUintBytes(v.(uint64))
	case kindBool:
		if v.(bool) {
			return []byte{1}
		}
		return []byte{0}
	case kindBitfield:
		return []byte{byte(v.(uint64))}
	case kindBaud:
		return encodeBaudRegister(v.(uint64))
	}
	return nil
}

// decodeValue converts an AT response into a setting value.
func (s *setting) decodeValue(b []byte) (any, error) {
	switch s.kind {
	case kindString:
		return strings.TrimRight(string(b), " "), nil
	case kindHex:
		if len(b) == 0 {
			return nil, fmt.Errorf("%s returned no data", s.name)
		}
		return fmt.Sprintf("0x%x", b), nil
	case kindUint, kindEnum:
		return decodeUintValue(b)
	case kindBool:
		if len(b) != 1 {
			return nil, fmt.Errorf("%s returned %d bytes, want 1", s.name, len(b))
		}
		return b[0] != 0, nil
	case kindBitfield:
		if len(b) != 1 {
			return nil, fmt.Errorf("%s returned %d bytes, want 1", s.name, len(b))
		}
		return uint64(b[0]), nil
	case kindBaud:
		v, err := decodeUintValue(b)
		if err != nil {
			return nil, err
		}
		if v <= 7 {
			return standardBaudRates[v], nil
		}
		return v, nil
	}
	return nil, fmt.Errorf("%s: unhandled kind", s.name)
}

// formatValue converts a setting value to CLI text that parseValue accepts.
func (s *setting) formatValue(v any) string {
	switch s.kind {
	case kindString:
		return v.(string)
	case kindHex:
		switch v := v.(type) {
		case string:
			return v
		case []byte:
			if len(v) == 0 {
				// The zero key.
				return "0"
			}
			return fmt.Sprintf("0x%x", v)
		}
	case kindUint, kindEnum, kindBaud:
		return strconv.FormatUint(v.(uint64), 10)
	case kindBool:
		if v.(bool) {
			return "true"
		}
		return "false"
	case kindBitfield:
		return formatBitfieldValue(s, v.(uint64))
	}
	return ""
}

// formatBitfieldValue prints names for known bits, None for zero, and a
// plain number when the value has bits outside the known set.
func formatBitfieldValue(s *setting, v uint64) string {
	if v == 0 {
		return "None"
	}
	var known uint64
	for bit := range s.names {
		known |= bit
	}
	if v&^known != 0 {
		return strconv.FormatUint(v, 10)
	}
	var bits []uint64
	for bit := range s.names {
		if v&bit != 0 {
			bits = append(bits, bit)
		}
	}
	slices.Sort(bits)
	parts := make([]string, 0, len(bits))
	for _, bit := range bits {
		parts = append(parts, s.names[bit])
	}
	return strings.Join(parts, "|")
}

// encodeUintBytes encodes v as big-endian bytes without leading zeros.
func encodeUintBytes(v uint64) []byte {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], v)
	out := buf[:]
	for len(out) > 1 && out[0] == 0 {
		out = out[1:]
	}
	return append([]byte(nil), out...)
}

// encodeBaudRegister converts a baud rate value to the 4-byte BD parameter:
// the index of a standard rate, or the raw value otherwise.
func encodeBaudRegister(rate uint64) []byte {
	reg := rate
	if i := slices.Index(standardBaudRates, rate); i >= 0 {
		reg = uint64(i)
	}
	var buf [4]byte
	binary.BigEndian.PutUint32(buf[:], uint32(reg))
	return buf[:]
}

// decodeUintValue decodes a big-endian unsigned value of up to 8 bytes.
func decodeUintValue(b []byte) (uint64, error) {
	if len(b) == 0 || len(b) > 8 {
		return 0, fmt.Errorf("expected 1-8 bytes, got %d", len(b))
	}
	var v uint64
	for _, x := range b {
		v = v<<8 | uint64(x)
	}
	return v, nil
}
