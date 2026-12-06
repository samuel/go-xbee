package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestRunRejectsInvalidArgumentsBeforeOpeningPort(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "missing device", args: []string{"info"}, want: "device is required"},
		{name: "missing command", args: []string{"-d", "/dev/not-opened"}, want: "command is required"},
		{name: "unknown command", args: []string{"-d", "/dev/not-opened", "unknown"}, want: "unknown command"},
		{name: "missing send arguments", args: []string{"-d", "/dev/not-opened", "send"}, want: "send requires"},
		{name: "bad serial number", args: []string{"-d", "/dev/not-opened", "send", "zz", "payload"}, want: "invalid serial address"},
		{name: "bad scan duration", args: []string{"-d", "/dev/not-opened", "scan", "later"}, want: "invalid scan duration"},
		{name: "extra info argument", args: []string{"-d", "/dev/not-opened", "info", "extra"}, want: "does not accept arguments"},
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
