package main

import (
	"bytes"
	"strings"
	"testing"

	"samuelks.com/serial"
)

func TestRunRejectsInvalidArgumentsBeforeOpeningPort(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing command", args: []string{"-d", "/dev/not-opened"}, want: "command is required"},
		{name: "unknown command", args: []string{"-d", "/dev/not-opened", "unknown"}, want: "unknown command"},
		{name: "missing send arguments", args: []string{"-d", "/dev/not-opened", "send"}, want: "send requires"},
		{name: "bad serial number", args: []string{"-d", "/dev/not-opened", "send", "zz", "payload"}, want: "invalid serial address"},
		{name: "bad scan duration", args: []string{"-d", "/dev/not-opened", "scan", "later"}, want: "invalid scan duration"},
		{name: "extra info argument", args: []string{"-d", "/dev/not-opened", "info", "extra"}, want: "does not accept arguments"},
		{name: "extra ports argument", args: []string{"ports", "extra"}, want: "does not accept arguments"},
		{name: "missing flash image", args: []string{"-d", "/dev/not-opened", "flash"}, want: "flash requires"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			err := run(tt.args, &bytes.Buffer{}, &stderr)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("run() error = %v, want substring %q", err, tt.want)
			}
		})
	}
}

func TestRunHelp(t *testing.T) {
	var stderr bytes.Buffer
	if err := run([]string{"-h"}, &bytes.Buffer{}, &stderr); err != nil {
		t.Fatalf("run(-h) error = %v", err)
	}
	if !strings.Contains(stderr.String(), "Usage: xbee") {
		t.Fatalf("help output = %q", stderr.String())
	}
}

func TestRunPorts(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run([]string{"ports"}, &stdout, &stderr); err != nil {
		t.Fatalf("run(ports) error = %v", err)
	}
}

func TestPortLabel(t *testing.T) {
	tests := []struct {
		name string
		port serial.PortInfo
		want string
	}{
		{name: "no description", port: serial.PortInfo{Path: "/dev/ttyUSB0"}, want: "/dev/ttyUSB0"},
		{name: "with description", port: serial.PortInfo{Path: "/dev/cu.usbserial-1410", Description: "FT231X USB UART"}, want: "/dev/cu.usbserial-1410 (FT231X USB UART)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := portLabel(tt.port); got != tt.want {
				t.Fatalf("portLabel(%+v) = %q, want %q", tt.port, got, tt.want)
			}
		})
	}
}
