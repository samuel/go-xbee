package xbee

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func TestDecodeFrameRejectsTruncatedFrames(t *testing.T) {
	tests := []struct {
		name  string
		frame []byte
	}{
		{name: "local AT response", frame: []byte{frameLocalATCommandResponse, 1}},
		{name: "remote AT response", frame: []byte{frameRemoteATCommandResponse, 1}},
		{name: "transmit status", frame: []byte{frameZigBeeExtendedTransmitStatus, 1}},
		{name: "receive packet", frame: []byte{frameZigBeeReceivePacket, 1}},
		{
			name:  "route record address count",
			frame: []byte{frameRouteRecordIndicator, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, _, err := decodeFrame(tt.frame); err == nil {
				t.Fatal("decodeFrame() returned no error for a truncated frame")
			}
		})
	}
}

func TestConcurrentFrameWritesAreComplete(t *testing.T) {
	port := &capturePort{}
	xb := &XBee{
		port:      port,
		writeGate: make(chan struct{}, 1),
		done:      make(chan struct{}),
		idMap:     make(map[byte]chan Event),
	}

	const count = 100
	var wg sync.WaitGroup
	errs := make(chan error, count)
	for i := range count {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			payload := []byte{frameZigBeeTransmitRequest, byte(i + 1), byte(i), byte(i >> 8)}
			errs <- xb.writeFrame(context.Background(), payload)
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Transmit() error = %v", err)
		}
	}

	frames := port.frames()
	if len(frames) != count {
		t.Fatalf("got %d frames, want %d", len(frames), count)
	}
	seenIDs := make(map[byte]bool, count)
	for _, frame := range frames {
		if len(frame) < 4 || frame[0] != frameDelimiter {
			t.Fatalf("invalid frame header: %x", frame)
		}
		length := int(binary.BigEndian.Uint16(frame[1:3]))
		if len(frame) != length+4 {
			t.Fatalf("frame length = %d, header says %d", len(frame)-4, length)
		}
		var checksum byte
		for _, b := range frame[3:] {
			checksum += b
		}
		if checksum != 0xff {
			t.Fatalf("invalid frame checksum: %x", frame)
		}
		if seenIDs[frame[4]] {
			t.Fatalf("duplicate frame ID %d", frame[4])
		}
		seenIDs[frame[4]] = true
	}
}

func TestWriteFrameReportsShortWrite(t *testing.T) {
	xb := &XBee{
		port:      &shortWritePort{},
		writeGate: make(chan struct{}, 1),
		done:      make(chan struct{}),
	}
	if err := xb.writeFrame(context.Background(), []byte{frameLocalATCommandRequest, 1}); !errors.Is(err, io.ErrShortWrite) {
		t.Fatalf("writeFrame() error = %v, want %v", err, io.ErrShortWrite)
	}
}

func TestAggregateRoutingNotificationUsesARCommand(t *testing.T) {
	xb, requests, cleanup := startTestXBee(t, []byte{0xff})
	defer cleanup()

	value, err := xb.AggregateRoutingNotification(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if value != 0xff {
		t.Fatalf("AggregateRoutingNotification() = %#x, want %#x", value, byte(0xff))
	}
	request := <-requests
	if got := string(request[2:4]); got != "AR" {
		t.Fatalf("AT command = %q, want %q", got, "AR")
	}
}

func TestSetAggregateRoutingNotificationUsesARCommand(t *testing.T) {
	xb, requests, cleanup := startTestXBee(t, nil)
	defer cleanup()

	if err := xb.SetAggregateRoutingNotification(context.Background(), 0x2a); err != nil {
		t.Fatal(err)
	}
	request := <-requests
	if got := string(request[2:4]); got != "AR" {
		t.Fatalf("AT command = %q, want %q", got, "AR")
	}
	if got := request[4:]; !bytes.Equal(got, []byte{0x2a}) {
		t.Fatalf("AT command value = %x, want 2a", got)
	}
}

func TestAPIEnabledRejectsEmptyResponse(t *testing.T) {
	xb, _, cleanup := startTestXBee(t, nil)
	defer cleanup()

	if _, err := xb.APIEnabled(context.Background()); err == nil {
		t.Fatal("APIEnabled() returned no error for an empty response")
	}
}

func TestTypedAccessorsRejectEmptyResponses(t *testing.T) {
	tests := []struct {
		name string
		call func(*XBee) error
	}{
		{name: "serial number", call: func(xb *XBee) error { _, err := xb.SerialNumber(context.Background()); return err }},
		{name: "device type identifier", call: func(xb *XBee) error { _, err := xb.DeviceTypeIdentifier(context.Background()); return err }},
		{name: "firmware version", call: func(xb *XBee) error { _, err := xb.FirmwareVersion(context.Background()); return err }},
		{name: "hardware version", call: func(xb *XBee) error { _, err := xb.HardwareVersion(context.Background()); return err }},
		{name: "association indication", call: func(xb *XBee) error { _, err := xb.AssociationIndication(context.Background()); return err }},
		{name: "interface data rate", call: func(xb *XBee) error { _, err := xb.InterfaceDataRate(context.Background()); return err }},
		{name: "aggregate routing notification", call: func(xb *XBee) error { _, err := xb.AggregateRoutingNotification(context.Background()); return err }},
		{name: "extended PAN ID", call: func(xb *XBee) error { _, err := xb.ExtendedPANID(context.Background()); return err }},
		{name: "operating extended PAN ID", call: func(xb *XBee) error { _, err := xb.OperatingExtendedPANID(context.Background()); return err }},
		{name: "maximum RF payload bytes", call: func(xb *XBee) error { _, err := xb.MaximumRFPayloadBytes(context.Background()); return err }},
		{name: "encryption enabled", call: func(xb *XBee) error { _, err := xb.EncryptionEnabled(context.Background()); return err }},
		{name: "encryption options", call: func(xb *XBee) error { _, err := xb.EncryptionOptions(context.Background()); return err }},
		{name: "node discovery timeout", call: func(xb *XBee) error { _, err := xb.NodeDiscoveryTimeout(context.Background()); return err }},
		{name: "node discovery options", call: func(xb *XBee) error { _, err := xb.NodeDiscoveryOptions(context.Background()); return err }},
		{name: "API enabled", call: func(xb *XBee) error { _, err := xb.APIEnabled(context.Background()); return err }},
		{name: "end device association", call: func(xb *XBee) error { _, err := xb.EndDeviceAssociation(context.Background()); return err }},
		{name: "coordinator association", call: func(xb *XBee) error { _, err := xb.CoordinatorAssociation(context.Background()); return err }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			xb, _, cleanup := startTestXBee(t, nil)
			defer cleanup()
			if err := tt.call(xb); err == nil {
				t.Fatal("accessor returned no error for an empty response")
			}
		})
	}
}

func TestCloseClosesEventChannelAfterReaderStops(t *testing.T) {
	host, peer := net.Pipe()
	xb, err := Open(host)
	if err != nil {
		t.Fatal(err)
	}
	if err := xb.Close(); err != nil {
		t.Fatal(err)
	}

	select {
	case _, ok := <-xb.EventChan():
		if ok {
			t.Fatal("event channel is open after Close()")
		}
	case <-time.After(time.Second):
		t.Fatal("event channel was not closed")
	}
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}
}

func startTestXBee(t *testing.T, responseData []byte) (*XBee, <-chan []byte, func()) {
	t.Helper()
	host, peer := net.Pipe()
	xb, err := Open(host)
	if err != nil {
		t.Fatal(err)
	}

	requests := make(chan []byte, 1)
	go func() {
		defer func() {
			if err := peer.Close(); err != nil {
				t.Errorf("closing test peer: %v", err)
			}
		}()
		request, err := readAPIPacket(peer)
		if err != nil {
			return
		}
		requests <- request
		response := []byte{
			frameLocalATCommandResponse,
			request[1],
			request[2],
			request[3],
			byte(CSOK),
		}
		response = append(response, responseData...)
		_, _ = peer.Write(encodeAPIPacket(response))
	}()

	cleanup := func() {
		if err := xb.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}
	return xb, requests, cleanup
}

func readAPIPacket(r io.Reader) ([]byte, error) {
	var header [3]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, err
	}
	if header[0] != frameDelimiter {
		return nil, errors.New("invalid API frame delimiter")
	}
	length := int(binary.BigEndian.Uint16(header[1:]))
	packet := make([]byte, length+1)
	if _, err := io.ReadFull(r, packet); err != nil {
		return nil, err
	}
	return packet[:length], nil
}

func encodeAPIPacket(payload []byte) []byte {
	packet := make([]byte, len(payload)+4)
	packet[0] = frameDelimiter
	binary.BigEndian.PutUint16(packet[1:3], uint16(len(payload)))
	copy(packet[3:], payload)
	var checksum byte
	for _, b := range payload {
		checksum += b
	}
	packet[len(packet)-1] = 0xff - checksum
	return packet
}

type capturePort struct {
	mu     sync.Mutex
	writes [][]byte
}

func (p *capturePort) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (p *capturePort) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.writes = append(p.writes, append([]byte(nil), b...))
	return len(b), nil
}

func (p *capturePort) Close() error {
	return nil
}

func (p *capturePort) frames() [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]byte(nil), p.writes...)
}

type shortWritePort struct{}

func (shortWritePort) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (shortWritePort) Write(b []byte) (int, error) {
	return len(b) - 1, nil
}

func (shortWritePort) Close() error {
	return nil
}
