package xbee

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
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
		idMap:     make(map[byte]*frameListener),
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

func TestAPIModeRejectsEmptyResponse(t *testing.T) {
	xb, _, cleanup := startTestXBee(t, nil)
	defer cleanup()

	if _, err := xb.APIMode(context.Background()); err == nil {
		t.Fatal("APIMode() returned no error for an empty response")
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
		{name: "API mode", call: func(xb *XBee) error { _, err := xb.APIMode(context.Background()); return err }},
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

func TestNodeDiscoveryTimeoutAcceptsOneAndTwoByteResponses(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		want time.Duration
	}{
		{name: "one byte", data: []byte{0x3c}, want: 6 * time.Second},
		{name: "two bytes", data: []byte{0x00, 0x3c}, want: 6 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			xb, _, cleanup := startTestXBee(t, tt.data)
			defer cleanup()
			timeout, err := xb.NodeDiscoveryTimeout(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if timeout != tt.want {
				t.Fatalf("NodeDiscoveryTimeout() = %v, want %v", timeout, tt.want)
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
	case _, ok := <-xb.Events():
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

// TestCloseUnblocksReaderBlockedOnResponseDelivery verifies that closing the
// radio releases a read loop blocked delivering a response no one consumes.
func TestCloseUnblocksReaderBlockedOnResponseDelivery(t *testing.T) {
	// Two responses for one frame ID: the first fills the listener's
	// buffered channel, the second blocks the read loop in its send.
	data := encodeAPIPacket([]byte{frameLocalATCommandResponse, 1, 'V', 'R', byte(CSOK)})
	data = append(data, encodeAPIPacket([]byte{frameLocalATCommandResponse, 1, 'V', 'R', byte(CSOK)})...)
	xb := &XBee{
		port:           newScriptedPort(data),
		writeGate:      make(chan struct{}, 1),
		eventCh:        make(chan Event, 8),
		done:           make(chan struct{}),
		closeRequested: make(chan struct{}),
		readerDone:     make(chan struct{}),
		idMap:          make(map[byte]*frameListener),
	}
	if _, _, err := xb.registerListener(); err != nil {
		t.Fatal(err)
	}
	go func() {
		_ = xb.readLoop()
	}()
	time.Sleep(100 * time.Millisecond)
	closed := make(chan error, 1)
	go func() { closed <- xb.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close() error = %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close() hung while the read loop was blocked delivering a response")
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

// scriptedPort serves scripted read data and then blocks until closed.
type scriptedPort struct {
	mu     sync.Mutex
	data   []byte
	closed chan struct{}
	once   sync.Once
}

func newScriptedPort(data []byte) *scriptedPort {
	return &scriptedPort{data: data, closed: make(chan struct{})}
}

func (p *scriptedPort) Read(b []byte) (int, error) {
	p.mu.Lock()
	n := copy(b, p.data)
	p.data = p.data[n:]
	p.mu.Unlock()
	if n > 0 {
		return n, nil
	}
	<-p.closed
	return 0, io.EOF
}

func (p *scriptedPort) Write(b []byte) (int, error) {
	return len(b), nil
}

func (p *scriptedPort) Close() error {
	p.once.Do(func() { close(p.closed) })
	return nil
}

func TestDecodeFrameSupportedTypes(t *testing.T) {
	tests := []struct {
		name     string
		frame    []byte
		wantType any
	}{
		{name: "modem status", frame: []byte{frameModemStatus, byte(MSJoinedNetwork)}, wantType: ModemStatus(0)},
		{name: "local AT response", frame: []byte{frameLocalATCommandResponse, 4, 'V', 'R', 0, 0x12, 0x34}, wantType: &ATCommandResponse{}},
		{
			name: "remote AT response",
			frame: []byte{
				frameRemoteATCommandResponse, 4,
				0, 1, 2, 3, 4, 5, 6, 7,
				0x12, 0x34, 'V', 'R', 0, 0xaa,
			},
			wantType: &RemoteATCommandResponse{},
		},
		{name: "transmit status", frame: []byte{frameZigBeeExtendedTransmitStatus, 4, 0, 2, 1, 0, 0}, wantType: &TransmitStatus{}},
		{
			name:     "receive packet",
			frame:    []byte{frameZigBeeReceivePacket, 0, 1, 2, 3, 4, 5, 6, 7, 0x12, 0x34, 1, 0xaa},
			wantType: &ReceivePacket{},
		},
		{
			name:     "route record",
			frame:    []byte{frameRouteRecordIndicator, 0, 1, 2, 3, 4, 5, 6, 7, 0x12, 0x34, 1, 1, 0xab, 0xcd},
			wantType: &RouteRecordIndicator{},
		},
		{name: "unknown", frame: []byte{0xee, 0}, wantType: UnknownFrame{}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, event, err := decodeFrame(tt.frame)
			if err != nil {
				t.Fatal(err)
			}
			switch tt.wantType.(type) {
			case ModemStatus:
				if got := event.(ModemStatus); got != MSJoinedNetwork {
					t.Fatalf("modem status = %v", got)
				}
			case *ATCommandResponse:
				if got := event.(*ATCommandResponse); got.ATCommand != (ATCommand{'V', 'R'}) || string(got.Data) != "\x12\x34" {
					t.Fatalf("local AT response = %#v", got)
				}
			case *RemoteATCommandResponse:
				if got := event.(*RemoteATCommandResponse); got.Address != 0x0001020304050607 || got.Address16 != 0x1234 || string(got.Data) != "\xaa" {
					t.Fatalf("remote AT response = %#v", got)
				}
			case *TransmitStatus:
				if got := event.(*TransmitStatus); got.DestinationAddress != 2 || got.RetryCount != 1 || got.DeliveryStatus != DSSuccess {
					t.Fatalf("transmit status = %#v", got)
				}
			case *ReceivePacket:
				if got := event.(*ReceivePacket); got.SourceAddress != 0x0001020304050607 || got.SourceAddress16 != 0x1234 || len(got.Data) != 1 {
					t.Fatalf("receive packet = %#v", got)
				}
			case *RouteRecordIndicator:
				if got := event.(*RouteRecordIndicator); len(got.Addresses) != 1 || got.Addresses[0] != 0xabcd {
					t.Fatalf("route record = %#v", got)
				}
			case UnknownFrame:
				if _, ok := event.(UnknownFrame); !ok {
					t.Fatalf("unknown frame type = %T", event)
				}
			}
		})
	}
}

func TestNodeDiscoveryParser(t *testing.T) {
	data := []byte{0x12, 0x34}
	data = append(data, 0x00, 0x13, 0xa2, 0x00, 0x40, 0xaa, 0xbb, 0xcc)
	data = append(data, []byte("sensor\x00")...)
	data = append(data, 0x12, 0x34, byte(Router), 0x01, 0xc1, 0x05, 0x10, 0x1e)

	node, complete, err := parseNodeDiscovery(data)
	if err != nil {
		t.Fatal(err)
	}
	if complete {
		t.Fatal("data frame reported as completion")
	}
	if node.NetworkAddress != 0x1234 ||
		node.SerialNumber != 0x0013a20040aabbcc || node.NodeID != "sensor" ||
		node.ParentNetworkAddress != 0x1234 || node.DeviceType != Router ||
		node.Status != 1 || node.ProfileID != 0xc105 || node.ManufacturerID != ManufacturerIDDigi {
		t.Fatalf("parsed node = %#v", node)
	}

	if node, complete, err := parseNodeDiscovery(nil); err != nil || !complete || node != nil {
		t.Fatalf("empty response = (%#v, %t, %v), want completion", node, complete, err)
	}
	missingTerminator := append(make([]byte, 10), strings.Repeat("x", 9)...)
	shortFields := append(append(make([]byte, 10), 'n', 0), make([]byte, 7)...)
	for _, malformed := range [][]byte{{0, 0}, missingTerminator, shortFields} {
		if _, _, err := parseNodeDiscovery(malformed); err == nil {
			t.Fatalf("parseNodeDiscovery(%x) returned no error", malformed)
		}
	}
}

func TestTransmitOptionString(t *testing.T) {
	got := (TODisableRetriesAndRouteRepair | TOEnableAPSEncryption | TOExtendedTxTimeout).String()
	want := "DisableRetriesAndRouteRepair|EnableAPSEncryption|TOExtendedTxTimeout"
	if got != want {
		t.Fatalf("TransmitOption.String() = %q, want %q", got, want)
	}
	if got := RATApplyChanges.String(); got != "ApplyChanges" {
		t.Fatalf("RemoteATOption.String() = %q, want ApplyChanges", got)
	}
}

func TestSettersRejectInvalidValues(t *testing.T) {
	xb := &XBee{}
	ctx := context.Background()
	tests := []struct {
		name string
		call func() error
	}{
		{name: "long node ID", call: func() error { return xb.SetNodeIdentifier(ctx, strings.Repeat("x", 21)) }},
		{name: "non-ASCII node ID", call: func() error { return xb.SetNodeIdentifier(ctx, "café") }},
		{name: "control character node ID", call: func() error { return xb.SetNodeIdentifier(ctx, "bad\nid") }},
		{name: "negative baud", call: func() error { return xb.SetInterfaceDataRate(ctx, -1) }},
		{name: "unsupported baud", call: func() error { return xb.SetInterfaceDataRate(ctx, 100) }},
		{name: "too high baud", call: func() error { return xb.SetInterfaceDataRate(ctx, 0xE1001) }},
		{name: "unknown security option", call: func() error { return xb.SetEncryptionOptions(ctx, 4) }},
		{name: "unknown discovery option", call: func() error { return xb.SetNodeDiscoveryOptions(ctx, 4) }},
		{name: "unknown transmit option", call: func() error {
			_, err := xb.Transmit(ctx, TransmitRequest{Destination: 1, Options: TransmitOption(0x80)})
			return err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.call(); !errors.Is(err, ErrInvalidParameter) {
				t.Fatalf("error = %v, want ErrInvalidParameter", err)
			}
		})
	}
}

func TestOpenOptionsConfigureEventBuffer(t *testing.T) {
	host, peer := net.Pipe()
	xb, err := OpenWithOptions(host, OpenOptions{RequestTimeout: time.Second, EventBuffer: 3})
	if err != nil {
		t.Fatal(err)
	}
	if cap(xb.eventCh) != 3 {
		t.Fatalf("event buffer capacity = %d, want 3", cap(xb.eventCh))
	}
	if err := xb.Close(); err != nil {
		t.Fatal(err)
	}
	if err := peer.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := OpenWithOptions(&capturePort{}, OpenOptions{EventBuffer: -1}); !errors.Is(err, ErrInvalidParameter) {
		t.Fatalf("negative event buffer error = %v, want ErrInvalidParameter", err)
	}
}

func TestFullEventBufferDropsNewUnsolicitedEvents(t *testing.T) {
	host, peer := net.Pipe()
	xb, err := OpenWithOptions(host, OpenOptions{EventBuffer: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := xb.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()
	defer func() {
		if err := peer.Close(); err != nil {
			t.Errorf("closing test peer: %v", err)
		}
	}()

	for _, status := range []ModemStatus{MSJoinedNetwork, MSDisassociated} {
		if _, err := peer.Write(encodeAPIPacket([]byte{frameModemStatus, byte(status)})); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case event := <-xb.Events():
		if event != MSJoinedNetwork {
			t.Fatalf("first buffered event = %v, want %v", event, MSJoinedNetwork)
		}
	case <-time.After(time.Second):
		t.Fatal("event was not delivered")
	}
	select {
	case event := <-xb.Events():
		t.Fatalf("unexpected second event after buffer overflow: %v", event)
	default:
	}
}

func TestATHonorsRequestTimeout(t *testing.T) {
	xb, requests, cleanup := startUnresponsiveXBee(t, OpenOptions{RequestTimeout: 20 * time.Millisecond})
	defer cleanup()

	_, err := xb.AT(context.Background(), ATCommand{'V', 'R'}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AT() error = %v, want deadline exceeded", err)
	}
	request := <-requests
	if request[0] != frameLocalATCommandRequest {
		t.Fatalf("request frame type = %#x, want local AT", request[0])
	}
}

func TestConcurrentATResponsesRouteByFrameID(t *testing.T) {
	host, peer := net.Pipe()
	xb, err := Open(host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := xb.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()
	defer func() {
		if err := peer.Close(); err != nil {
			t.Errorf("closing test peer: %v", err)
		}
	}()

	serverErr := make(chan error, 1)
	go func() {
		requests := make([][]byte, 2)
		for i := range requests {
			request, err := readAPIPacket(peer)
			if err != nil {
				serverErr <- err
				return
			}
			requests[i] = request
		}
		for _, request := range slices.Backward(requests) {

			response := []byte{frameLocalATCommandResponse, request[1], request[2], request[3], byte(CSOK), request[3]}
			if _, err := peer.Write(encodeAPIPacket(response)); err != nil {
				serverErr <- err
				return
			}
		}
		serverErr <- nil
	}()

	type result struct {
		command ATCommand
		value   []byte
		err     error
	}
	results := make(chan result, 2)
	for _, command := range []ATCommand{{'A', '1'}, {'A', '2'}} {
		go func() {
			value, err := xb.AT(context.Background(), command, nil)
			results <- result{command: command, value: value, err: err}
		}()
	}
	for range 2 {
		res := <-results
		if res.err != nil {
			t.Fatal(res.err)
		}
		if len(res.value) != 1 || res.value[0] != res.command[1] {
			t.Fatalf("command %s got response %x", res.command, res.value)
		}
	}
	if err := <-serverErr; err != nil {
		t.Fatal(err)
	}
}

func TestRemoteATHonorsCancellation(t *testing.T) {
	xb, requests, cleanup := startUnresponsiveXBee(t, OpenOptions{RequestTimeout: time.Second})
	defer cleanup()

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := xb.RemoteDevice(0x0013a20040abcdef, Address16Unknown, 0).
			AT(ctx, ATCommand{'V', 'R'}, nil)
		result <- err
	}()
	request := <-requests
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("remote AT error = %v, want context canceled", err)
	}
	if request[0] != frameRemoteATCommandRequest {
		t.Fatalf("request frame type = %#x, want remote AT", request[0])
	}
}

func TestTransmitReturnsDeliveryStatus(t *testing.T) {
	xb, requests, cleanup := startRespondingXBee(t, func(request []byte) []byte {
		return []byte{frameZigBeeExtendedTransmitStatus, request[1], 0x12, 0x34, 1, byte(DSSuccess), byte(DSAddressDiscovery)}
	})
	defer cleanup()

	status, err := xb.Transmit(context.Background(), TransmitRequest{Destination: 0x0013a20040abcdef, Data: []byte("hello")})
	if err != nil {
		t.Fatal(err)
	}
	if status.DeliveryStatus != DSSuccess || status.DestinationAddress != 0x1234 {
		t.Fatalf("transmit status = %#v", status)
	}
	request := <-requests
	if request[0] != frameZigBeeTransmitRequest {
		t.Fatalf("request frame type = %#x, want transmit request", request[0])
	}
}

func TestTransmitReturnsDeliveryFailure(t *testing.T) {
	xb, _, cleanup := startRespondingXBee(t, func(request []byte) []byte {
		return []byte{frameZigBeeExtendedTransmitStatus, request[1], 0, 1, 2, byte(DSAddressNotFound), 0}
	})
	defer cleanup()

	status, err := xb.Transmit(context.Background(), TransmitRequest{Destination: 1})
	if status == nil || status.DeliveryStatus != DSAddressNotFound || !errors.Is(err, ErrTXFailure) {
		t.Fatalf("Transmit() = (%#v, %v), want address failure", status, err)
	}
}

func TestTransmitHonorsCancellation(t *testing.T) {
	xb, requests, cleanup := startUnresponsiveXBee(t, OpenOptions{RequestTimeout: time.Second})
	defer cleanup()

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := xb.Transmit(ctx, TransmitRequest{Destination: 1})
		result <- err
	}()
	request := <-requests
	if request[0] != frameZigBeeTransmitRequest {
		t.Fatalf("request frame type = %#x, want transmit request", request[0])
	}
	cancel()
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("Transmit() error = %v, want context canceled", err)
	}
}

func TestCanceledRequestDoesNotWriteAfterWaitingForWriter(t *testing.T) {
	port := &capturePort{}
	xb := &XBee{
		port:           port,
		writeGate:      make(chan struct{}, 1),
		done:           make(chan struct{}),
		requestTimeout: time.Second,
		idMap:          make(map[byte]*frameListener),
	}
	xb.writeGate <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := xb.Transmit(ctx, TransmitRequest{Destination: 1})
		result <- err
	}()
	time.Sleep(30 * time.Millisecond)
	<-xb.writeGate

	if err := <-result; !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Transmit() error = %v, want deadline exceeded", err)
	}
	if frames := port.frames(); len(frames) != 0 {
		t.Fatalf("wrote %d frame(s) after request cancellation", len(frames))
	}
}

func TestTransmitUsesConfiguredRequestTimeout(t *testing.T) {
	xb, requests, cleanup := startUnresponsiveXBee(t, OpenOptions{RequestTimeout: 20 * time.Millisecond})
	defer cleanup()

	_, err := xb.Transmit(context.Background(), TransmitRequest{Destination: 1})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Transmit() error = %v, want deadline exceeded", err)
	}
	if request := <-requests; request[0] != frameZigBeeTransmitRequest {
		t.Fatalf("request frame type = %#x, want transmit request", request[0])
	}
}

func TestNodeDiscoverStopsAtCompletionFrame(t *testing.T) {
	nodeData := []byte{0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 'n', 0, 0x12, 0x34, byte(EndDevice), 0, 0, 0, 0, 0, 0, 0}
	xb, requests, cleanup := startMultiResponseXBee(t, func(request []byte) [][]byte {
		if request[0] != frameLocalATCommandRequest || string(request[2:4]) != "ND" {
			return nil
		}
		nodeResponse := []byte{frameLocalATCommandResponse, request[1], 'N', 'D', byte(CSOK)}
		nodeResponse = append(nodeResponse, nodeData...)
		return [][]byte{
			nodeResponse,
			{frameLocalATCommandResponse, request[1], 'N', 'D', byte(CSOK)},
		}
	})
	defer cleanup()
	start := time.Now()
	nodes, err := xb.NodeDiscover(context.Background(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 1 || nodes[0].NodeID != "n" || nodes[0].DeviceType != EndDevice {
		t.Fatalf("discovered nodes = %#v", nodes)
	}
	if time.Since(start) > time.Second {
		t.Fatal("NodeDiscover waited for its timer instead of the completion response")
	}
	if request := <-requests; string(request[2:4]) != "ND" {
		t.Fatalf("AT command = %q, want ND", request[2:4])
	}
}

func startUnresponsiveXBee(t *testing.T, opts OpenOptions) (*XBee, <-chan []byte, func()) {
	t.Helper()
	host, peer := net.Pipe()
	xb, err := OpenWithOptions(host, opts)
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
		var buf [1]byte
		_, _ = peer.Read(buf[:])
	}()
	return xb, requests, func() {
		if err := xb.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}
}

func startRespondingXBee(t *testing.T, respond func([]byte) []byte) (*XBee, <-chan []byte, func()) {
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
		response := respond(request)
		if response != nil {
			if _, err := peer.Write(encodeAPIPacket(response)); err != nil {
				t.Errorf("writing test response: %v", err)
			}
		}
	}()
	return xb, requests, func() {
		if err := xb.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}
}

func startMultiResponseXBee(t *testing.T, respond func([]byte) [][]byte) (*XBee, <-chan []byte, func()) {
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
		for _, response := range respond(request) {
			if _, err := peer.Write(encodeAPIPacket(response)); err != nil {
				t.Errorf("writing test response: %v", err)
				return
			}
		}
	}()
	return xb, requests, func() {
		if err := xb.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}
}

func TestReadAPIPacketLength(t *testing.T) {
	payload := []byte{frameLocalATCommandRequest, 1, 'V', 'R'}
	packet, err := readAPIPacket(bytes.NewReader(encodeAPIPacket(payload)))
	if err != nil {
		t.Fatal(err)
	}
	if len(packet) != len(payload) || packet[0] != frameLocalATCommandRequest {
		t.Fatalf("read packet = %x", packet)
	}
}

func TestFrameLengthEncoding(t *testing.T) {
	payload := []byte{1, 2, 3, 4}
	packet := encodeAPIPacket(payload)
	if got := binary.BigEndian.Uint16(packet[1:3]); got != uint16(len(payload)) {
		t.Fatalf("encoded frame length = %d", got)
	}
}

func TestAPIMode(t *testing.T) {
	xb, _, cleanup := startTestXBee(t, []byte{1})
	defer cleanup()

	mode, err := xb.APIMode(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if mode != APIUnescaped || mode.String() != "API" {
		t.Fatalf("APIMode() = (%v, %q), want APIUnescaped", mode, mode.String())
	}
}

func TestAssociationIndicationEnum(t *testing.T) {
	xb, _, cleanup := startTestXBee(t, []byte{0})
	defer cleanup()

	ai, err := xb.AssociationIndication(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if ai != AISuccessfullyFormedOrJoined || ai.String() != "SuccessfullyFormedOrJoined" {
		t.Fatalf("AssociationIndication() = (%v, %q)", ai, ai.String())
	}
}

func TestRemoteDeviceTypedAccessors(t *testing.T) {
	xb, requests, cleanup := startRespondingXBee(t, func(request []byte) []byte {
		return []byte{
			frameRemoteATCommandResponse, request[1],
			0, 1, 2, 3, 4, 5, 6, 7, 0x12, 0x34, 'N', 'I', byte(CSOK), 'h', 'i',
		}
	})
	defer cleanup()

	remote := xb.RemoteDevice(0x0013a20040abcdef, 0x1234, 0)
	nodeID, err := remote.NodeIdentifier(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if nodeID != "hi" {
		t.Fatalf("remote NodeIdentifier() = %q, want hi", nodeID)
	}
	request := <-requests
	if request[0] != frameRemoteATCommandRequest || string(request[13:15]) != "NI" {
		t.Fatalf("request = %x, want remote AT NI", request)
	}
}

func TestATErrorMapsToSentinels(t *testing.T) {
	ni := ATCommand{'N', 'I'}
	tests := []struct {
		status CommandStatus
		want   error
	}{
		{status: CSError, want: ErrResponse},
		{status: CSInvalidCommand, want: ErrInvalidCommand},
		{status: CSInvalidParameter, want: ErrInvalidParameter},
		{status: CSTxFailure, want: ErrTXFailure},
	}
	for _, tt := range tests {
		err := validateCommandStatus(ni, tt.status)
		var atErr *ATError
		if !errors.As(err, &atErr) || atErr.Command != ni || atErr.Status != tt.status {
			t.Fatalf("validateCommandStatus(%v) = %#v, want ATError", tt.status, err)
		}
		if !errors.Is(err, tt.want) {
			t.Fatalf("errors.Is(%v, %v) = false", err, tt.want)
		}
		if !strings.Contains(err.Error(), "NI") {
			t.Fatalf("ATError.Error() = %q, want the command name", err.Error())
		}
	}
}

func TestEventSetIsClosed(t *testing.T) {
	for _, ev := range []Event{
		ModemStatus(0), &ATCommandResponse{}, &RemoteATCommandResponse{},
		&TransmitStatus{}, &ReceivePacket{}, &RouteRecordIndicator{}, UnknownFrame{},
	} {
		if ev == nil {
			t.Fatal("event in the closed set is nil")
		}
	}
}

func TestTransmitRequestDefaultsZeroAddress16ToUnknown(t *testing.T) {
	xb, requests, cleanup := startRespondingXBee(t, func(request []byte) []byte {
		return []byte{frameZigBeeExtendedTransmitStatus, request[1], 0, 1, 2, byte(DSSuccess), 0}
	})
	defer cleanup()

	if _, err := xb.Transmit(context.Background(), TransmitRequest{Destination: 1, Data: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	request := <-requests
	if request[10] != 0xff || request[11] != 0xfe {
		t.Fatalf("16-bit address = %x, want fffe", request[10:12])
	}
}

func TestTransmitTimeoutScalesForExtendedTimeout(t *testing.T) {
	xb := &XBee{requestTimeout: 10 * time.Second}
	if got := xb.transmitTimeout(0); got != 10*time.Second {
		t.Fatalf("transmitTimeout(0) = %v, want 10s", got)
	}
	if got := xb.transmitTimeout(TOExtendedTxTimeout); got != 70*time.Second {
		t.Fatalf("transmitTimeout(TOExtendedTxTimeout) = %v, want 70s", got)
	}
}

func TestEscapeFrame(t *testing.T) {
	frame := []byte{frameDelimiter, 0x00, 0x11, 0x42, 0x7d, 0x13, 0x7e, 0x33}
	got := escapeFrame(frame)
	want := []byte{frameDelimiter, 0x00, frameEscapeMarker, 0x31, 0x42, frameEscapeMarker, 0x5d, frameEscapeMarker, 0x33, frameEscapeMarker, 0x5e, 0x33}
	if !bytes.Equal(got, want) {
		t.Fatalf("escapeFrame(%x) = %x, want %x", frame, got, want)
	}
}

// TestEscapedFrameEveryPositionRoundTrip places each escapable byte in the
// length, the payload, and the checksum, then verifies the escaped wire form
// unescapes back to the raw frame.
func TestEscapedFrameEveryPositionRoundTrip(t *testing.T) {
	for _, b := range []byte{frameDelimiter, frameEscapeMarker, frameXON, frameXOFF} {
		t.Run(fmt.Sprintf("0x%02x", b), func(t *testing.T) {
			// The payload length puts b in the low length byte; b leads the
			// payload; the second byte makes the checksum land on b.
			payload := make([]byte, int(b))
			payload[0] = b
			payload[1] = 0xff - 2*b
			frame := append([]byte{frameDelimiter, 0x00, b}, payload...)
			frame = append(frame, b)

			wire := escapeFrame(frame)
			got := make([]byte, len(frame)-1)
			fr := &frameReader{rd: bufio.NewReader(bytes.NewReader(wire[1:])), escaped: true}
			if err := fr.ReadFull(got); err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, frame[1:]) {
				t.Fatalf("round trip = %x, want %x", got, frame[1:])
			}
		})
	}
}

func TestEscapedReadLoopDeliversFrames(t *testing.T) {
	// Frame ID 0 routes the response to the unsolicited event channel.
	raw := encodeAPIPacket([]byte{frameLocalATCommandResponse, 0, 'V', 'R', byte(CSOK), 0x42})
	xb, err := OpenWithOptions(newScriptedPort(escapeFrame(raw)), OpenOptions{APIMode: APIEscaped})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := xb.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()

	select {
	case ev := <-xb.Events():
		res, ok := ev.(*ATCommandResponse)
		if !ok || res.ATCommand != (ATCommand{'V', 'R'}) || len(res.Data) != 1 || res.Data[0] != 0x42 {
			t.Fatalf("event = %#v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("escaped frame was not delivered")
	}
}

func TestEscapedWriteFrameEscapes(t *testing.T) {
	port := &capturePort{}
	xb := &XBee{
		port:      port,
		writeGate: make(chan struct{}, 1),
		done:      make(chan struct{}),
		escaped:   true,
	}
	payload := []byte{frameLocalATCommandRequest, 1, frameXON, frameXOFF, frameDelimiter, frameEscapeMarker, 0x42}
	if err := xb.writeFrame(context.Background(), payload); err != nil {
		t.Fatal(err)
	}
	frames := port.frames()
	if len(frames) != 1 {
		t.Fatalf("wrote %d frames, want 1", len(frames))
	}
	want := escapeFrame(encodeAPIPacket(payload))
	if !bytes.Equal(frames[0], want) {
		t.Fatalf("wire = %x, want %x", frames[0], want)
	}
}

func FuzzEscapeFrameRoundTrip(f *testing.F) {
	f.Add([]byte{0x7e, 0x11, 0x13, 0x7d, 0x42})
	f.Add([]byte{0x00, 0x00})
	f.Add([]byte{0x7d})
	f.Fuzz(func(t *testing.T, content []byte) {
		wire := escapeFrame(append([]byte{frameDelimiter}, content...))
		got := make([]byte, len(content))
		fr := &frameReader{rd: bufio.NewReader(bytes.NewReader(wire[1:])), escaped: true}
		if err := fr.ReadFull(got); err != nil {
			t.Fatalf("ReadFull: %v", err)
		}
		if !bytes.Equal(got, content) {
			t.Fatalf("round trip = %x, want %x", got, content)
		}
	})
}

func TestSetDestinationAddressReportsPartialFailure(t *testing.T) {
	host, peer := net.Pipe()
	xb, err := Open(host)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := xb.Close(); err != nil {
			t.Errorf("Close() error = %v", err)
		}
	}()
	go func() {
		defer func() {
			if err := peer.Close(); err != nil {
				t.Errorf("closing test peer: %v", err)
			}
		}()
		for {
			request, err := readAPIPacket(peer)
			if err != nil {
				return
			}
			status := byte(CSOK)
			if string(request[2:4]) == "DL" {
				status = byte(CSInvalidParameter)
			}
			response := []byte{frameLocalATCommandResponse, request[1], request[2], request[3], status}
			if _, err := peer.Write(encodeAPIPacket(response)); err != nil {
				return
			}
		}
	}()

	err = xb.SetDestinationAddress(context.Background(), 0x0013a20040abcdef)
	if err == nil || !strings.Contains(err.Error(), "DH written, DL failed") {
		t.Fatalf("SetDestinationAddress() error = %v, want partial-failure report", err)
	}
	if !errors.Is(err, ErrInvalidParameter) {
		t.Fatalf("SetDestinationAddress() error = %v, want ErrInvalidParameter", err)
	}
}
