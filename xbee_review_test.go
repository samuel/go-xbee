package xbee

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"slices"
	"strings"
	"testing"
	"time"
)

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
	data := []byte{0, 0}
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
	if node.SerialNumber != 0x0013a20040aabbcc || node.NodeID != "sensor" ||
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
	got := (TODisableRetriesAndRouteRepair | TOApplyChanges | TOExtendedTxTimeout).String()
	want := "DisableRetriesAndRouteRepair|ApplyChanges|TOExtendedTxTimeout"
	if got != want {
		t.Fatalf("TransmitOption.String() = %q, want %q", got, want)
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
			_, err := xb.Transmit(ctx, 1, Address16Unknown, 0, TransmitOption(0x80), nil)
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
	case event := <-xb.EventChan():
		if event != MSJoinedNetwork {
			t.Fatalf("first buffered event = %v, want %v", event, MSJoinedNetwork)
		}
	case <-time.After(time.Second):
		t.Fatal("event was not delivered")
	}
	select {
	case event := <-xb.EventChan():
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

	status, err := xb.Transmit(context.Background(), 0x0013a20040abcdef, Address16Unknown, 0, 0, []byte("hello"))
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

	status, err := xb.Transmit(context.Background(), 1, Address16Unknown, 0, 0, nil)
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
		_, err := xb.Transmit(ctx, 1, Address16Unknown, 0, 0, nil)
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
		idMap:          make(map[byte]chan Event),
	}
	xb.writeGate <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := xb.Transmit(ctx, 1, Address16Unknown, 0, 0, nil)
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

	_, err := xb.Transmit(context.Background(), 1, Address16Unknown, 0, 0, nil)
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
