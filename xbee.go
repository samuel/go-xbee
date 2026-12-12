// Package xbee communicates with Digi XBee Zigbee modules over an API-mode
// serial connection.
//
// OpenPort opens the serial port and Open starts reading frames from it.
// The device must already be configured for API mode: unescaped (AP=1) by
// default, or escaped (AP=2) by passing APIMode in OpenOptions.
//
// Digi frame reference:
// https://www.digi.com/resources/documentation/digidocs/90002002/Containers/cont_frame_descriptions.htm
package xbee

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// https://www.digi.com/resources/documentation/digidocs/PDFs/90002273.pdf

const (
	frameDelimiter        = 0x7e
	defaultRequestTimeout = 10 * time.Second
	// Escaped API mode: 0x7d announces an escaped byte, which follows
	// XORed with 0x20. Only bytes after the delimiter are escaped; lengths
	// and checksums count unescaped bytes.
	frameEscapeMarker = 0x7d
	frameEscapeXOR    = 0x20
	// The XON/XOFF flow-control bytes are escaped so they cannot disturb
	// serial drivers.
	frameXON  = 0x11
	frameXOFF = 0x13
	// frame64BitTransmitRequest = 0x00
	// frame16BitTransmitRequest = 0x01
	frameLocalATCommandRequest    = 0x08
	frameQueueLocalATCommandQueue = 0x09
	frameZigBeeTransmitRequest    = 0x10
	// frameExplicitAddressingCommandRequest = 0x11
	frameRemoteATCommandRequest = 0x17
	frameCreateSourceRoute      = 0x21 // https://www.digi.com/resources/documentation/Digidocs/90002002/Reference/r_frame_0x21.htm?TocPath=Frame%20descriptions|_____6
	// frameBLEUnlockRequest                 = 0x2C
	// frameUserDataRelayInput               = 0x2D
	// frameSecureSessionControl             = 0x2E
	// frame64BitReceivePacket               = 0x80
	// frame16BitReceivePacket               = 0x81
	// frame64BitIOSampleIndicator           = 0x82
	// frame16BitIOSampleIndicator           = 0x83
	frameLocalATCommandResponse = 0x88
	// frameTransmitStatus = 0x89
	frameModemStatus                  = 0x8a
	frameZigBeeExtendedTransmitStatus = 0x8b
	frameZigBeeReceivePacket          = 0x90
	// frameExplicitReceiveIndicator = 0x91
	// frameIOSampleIndicator        = 0x92
	frameRemoteATCommandResponse = 0x97
	// frameExtendedModemStatus      = 0x98
	// frameOTAFirmwareUpdateStatus = 0xA0 // https://www.digi.com/resources/documentation/Digidocs/90002002/Reference/r_frame_0xA0.htm?tocpath=Frame%20descriptions%7C_____17
	frameRouteRecordIndicator = 0xA1 // https://www.digi.com/resources/documentation/Digidocs/90002002/Reference/r_frame_0xA1.htm?TocPath=Frame%20descriptions|_____18
	// frameManyToOneRouteRequestIndicator = 0xA3 // https://www.digi.com/resources/documentation/Digidocs/90002002/Reference/r_frame_0xA3.htm?TocPath=Frame%20descriptions|_____19
	// frameBLEUnlockResponse        = 0xAC
	// frameUserDataRelayOutput      = 0xAD
	// frameSecureSessionResoinse    = 0xAE
)

var (
	ErrInvalidParameter = errors.New("xbee: invalid parameter")
	ErrInvalidCommand   = errors.New("xbee: invalid AT command")
	ErrResponse         = errors.New("xbee: generic error response")
	ErrTXFailure        = errors.New("xbee: TX failure")
	ErrClosed           = errors.New("xbee: closed")
)

// ATError reports a failed AT command with the command and its status.
// errors.Is maps it onto the package sentinels: ErrResponse for CSError,
// ErrInvalidCommand for CSInvalidCommand, ErrInvalidParameter for
// CSInvalidParameter, and ErrTXFailure for CSTxFailure.
type ATError struct {
	Command ATCommand
	Status  CommandStatus
}

func (e *ATError) Error() string {
	return fmt.Sprintf("xbee: AT command %s failed: %s", string(e.Command[:]), e.Status)
}

func (e *ATError) Is(target error) bool {
	switch e.Status {
	case CSError:
		return target == ErrResponse
	case CSInvalidCommand:
		return target == ErrInvalidCommand
	case CSInvalidParameter:
		return target == ErrInvalidParameter
	case CSTxFailure:
		return target == ErrTXFailure
	}
	return false
}

type ManufacturerID uint16

const (
	ManufacturerIDDigi ManufacturerID = 0x101E
)

func (m ManufacturerID) String() string {
	switch m {
	case ManufacturerIDDigi:
		return "Digi"
	}
	return fmt.Sprintf("0x%04x", uint16(m))
}

type ProfileID uint16

const (
	ProfileIDZigbee           = 0x0000 // ZDP
	ProfileIDDigi   ProfileID = 0xC105
)

func (p ProfileID) String() string {
	switch p {
	case ProfileIDZigbee:
		return "Zigbee (ZDP)"
	case ProfileIDDigi:
		return "Digi"
	}
	return fmt.Sprintf("0x%04x", uint16(p))
}

type ActiveScanDevice struct {
	Type         byte // 2 - ZB firmware uses a different format than Wi-Fi XBee, which is type 1
	Channel      byte
	PAN          uint16
	ExtendedPAN  uint64
	AllowJoin    bool
	StackProfile byte
	LQI          byte // higher values are better
	RSSI         int8 // lower values are better
}

type Node struct {
	NetworkAddress       uint16
	SerialNumber         uint64
	NodeID               string
	ParentNetworkAddress uint16
	DeviceType           DeviceType
	Status               byte
	ProfileID            uint16
	ManufacturerID       ManufacturerID
}

func (n *Node) String() string {
	return fmt.Sprintf("NetworkAddress:%04x Serial:%08x NodeID:%q ParentNetworkAddress:%02x DeviceType:%s Status:%d ProfileID:%02x ManufacturerID:%02x",
		n.NetworkAddress, n.SerialNumber, n.NodeID, n.ParentNetworkAddress, n.DeviceType, n.Status, n.ProfileID, n.ManufacturerID)
}

type DeviceType byte

const (
	Coordinator DeviceType = 0
	Router      DeviceType = 1
	EndDevice   DeviceType = 2
)

func (dt DeviceType) String() string {
	switch dt {
	case Coordinator:
		return "Coordinator"
	case Router:
		return "Router"
	case EndDevice:
		return "EndDevice"
	}
	return fmt.Sprintf("DeviceType(%d)", dt)
}

type NodeDiscoveryOption int

const (
	NDOIncludeDeviceType  NodeDiscoveryOption = 1
	NDOIncludeLocalDevice NodeDiscoveryOption = 2
)

func (o NodeDiscoveryOption) Has(opt NodeDiscoveryOption) bool {
	return (o & opt) != 0
}

func (o NodeDiscoveryOption) String() string {
	if o == 0 {
		return "None"
	}
	var opts []string
	if o.Has(NDOIncludeDeviceType) {
		opts = append(opts, "IncludeDeviceType")
		o &^= NDOIncludeDeviceType
	}
	if o.Has(NDOIncludeLocalDevice) {
		opts = append(opts, "IncludeLocalDevice")
		o &^= NDOIncludeLocalDevice
	}
	if o != 0 {
		opts = append(opts, fmt.Sprintf("NodeDiscoveryOption(%d)", o))
	}
	return strings.Join(opts, "|")
}

type SecurityOption int

// Possible bits for SecurityOption.
const (
	SOSendUnsecureKeyOTA SecurityOption = 1
	SOUseTrustCenter     SecurityOption = 2
)

func (o SecurityOption) Has(opt SecurityOption) bool {
	return (o & opt) != 0
}

func (o SecurityOption) String() string {
	if o == 0 {
		return "None"
	}
	var opts []string
	if o.Has(SOSendUnsecureKeyOTA) {
		opts = append(opts, "SendUnsecureKeyOTA")
		o &^= SOSendUnsecureKeyOTA
	}
	if o.Has(SOUseTrustCenter) {
		opts = append(opts, "UseTrustCenter")
		o &^= SOUseTrustCenter
	}
	if o != 0 {
		opts = append(opts, fmt.Sprintf("SecurityOption(%d)", o))
	}
	return strings.Join(opts, "|")
}

type ModemStatus byte

// Possible values for ModemStatus.
const (
	MSHardwareReset              ModemStatus = 0
	MSWatchdogTimerReset         ModemStatus = 1
	MSJoinedNetwork              ModemStatus = 2 // routers and end devices
	MSDisassociated              ModemStatus = 3
	MSCoordinatorStarted         ModemStatus = 6
	MSNetworkKeyUpdated          ModemStatus = 7
	MSVoltageSupplyLimitExceeded ModemStatus = 0x0d // PRO S2B only
	MSConfigChangeDuringJoin     ModemStatus = 0x11
)

func (ms ModemStatus) String() string {
	switch ms {
	case MSHardwareReset:
		return "HardwareReset"
	case MSWatchdogTimerReset:
		return "WatchdogTimerReset"
	case MSJoinedNetwork:
		return "JoinedNetwork"
	case MSDisassociated:
		return "Disassociated"
	case MSCoordinatorStarted:
		return "CoordinatorStarted"
	case MSNetworkKeyUpdated:
		return "NetworkKeyUpdated"
	case MSVoltageSupplyLimitExceeded:
		return "VoltageSupplyLimitExceeded"
	case MSConfigChangeDuringJoin:
		return "ConfigChangeDuringJoin"
	}
	if ms >= 0x80 {
		return "StackError"
	}
	return fmt.Sprintf("ModemStatus(%d)", ms)
}

type AssociationIndication byte

// Possible values for AssociationIndication, from the AI register. New
// values may appear in later firmware; unmapped values keep their numeric
// form.
const (
	AISuccessfullyFormedOrJoined AssociationIndication = 0x00
	AIScanFoundNoPANs            AssociationIndication = 0x21
	AIScanFoundNoValidPANs       AssociationIndication = 0x22
	AINotAllowingJoins           AssociationIndication = 0x23
	AINoJoinableBeacons          AssociationIndication = 0x24
	AIUnexpectedJoinAttempt      AssociationIndication = 0x25
	AIIncompatibleSecurity       AssociationIndication = 0x27
	AICoordinatorStartFailed     AssociationIndication = 0x2A
	AICheckingForCoordinator     AssociationIndication = 0x2B
	AILeaveNetworkFailed         AssociationIndication = 0x2C
	AIJoinNoResponse             AssociationIndication = 0xAB
	AINetworkKeyUnsecured        AssociationIndication = 0xAC
	AINetworkKeyNotReceived      AssociationIndication = 0xAD
	AILinkKeyMismatch            AssociationIndication = 0xAF
	AIScanning                   AssociationIndication = 0xFF
)

func (ai AssociationIndication) String() string {
	switch ai {
	case AISuccessfullyFormedOrJoined:
		return "SuccessfullyFormedOrJoined"
	case AIScanFoundNoPANs:
		return "ScanFoundNoPANs"
	case AIScanFoundNoValidPANs:
		return "ScanFoundNoValidPANs"
	case AINotAllowingJoins:
		return "NotAllowingJoins"
	case AINoJoinableBeacons:
		return "NoJoinableBeacons"
	case AIUnexpectedJoinAttempt:
		return "UnexpectedJoinAttempt"
	case AIIncompatibleSecurity:
		return "IncompatibleSecurity"
	case AICoordinatorStartFailed:
		return "CoordinatorStartFailed"
	case AICheckingForCoordinator:
		return "CheckingForCoordinator"
	case AILeaveNetworkFailed:
		return "LeaveNetworkFailed"
	case AIJoinNoResponse:
		return "JoinNoResponse"
	case AINetworkKeyUnsecured:
		return "NetworkKeyUnsecured"
	case AINetworkKeyNotReceived:
		return "NetworkKeyNotReceived"
	case AILinkKeyMismatch:
		return "LinkKeyMismatch"
	case AIScanning:
		return "Scanning"
	}
	return fmt.Sprintf("AssociationIndication(%d)", byte(ai))
}

type DeliveryStatus byte

const (
	DSSuccess                               DeliveryStatus = 0x00
	DSMACACKFailure                         DeliveryStatus = 0x01
	DSCCAFailure                            DeliveryStatus = 0x02
	DSInvalidDestinationEndpoint            DeliveryStatus = 0x15
	DSNetworkACKFailure                     DeliveryStatus = 0x21
	DSNotJoinedToNetwork                    DeliveryStatus = 0x22
	DSSelfAddressed                         DeliveryStatus = 0x23
	DSAddressNotFound                       DeliveryStatus = 0x24
	DSRouteNotFound                         DeliveryStatus = 0x25
	DSBroadcastFail                         DeliveryStatus = 0x26 // Broadcast source failed to hear a neighbor relay the message
	DSInvalidBindingTableIndex              DeliveryStatus = 0x2B
	DSResourceError                         DeliveryStatus = 0x2C // Resource error lack of free buffers, timers, and so forth.
	DSAttemptedBroadcastWithAPSTransmission DeliveryStatus = 0x2D
	DSAttemptedUnicastWithAPSTransmission   DeliveryStatus = 0x2E // Attempted unicast with APS transmission, but EE=0
	DSResourceError2                        DeliveryStatus = 0x32 // Resource error lack of free buffers, timers, and so
	DSDataPayloadTooLarge                   DeliveryStatus = 0x74
)

func (ds DeliveryStatus) String() string {
	switch ds {
	case DSSuccess:
		return "Success"
	case DSMACACKFailure:
		return "MACACKFailure"
	case DSCCAFailure:
		return "CCAFailure"
	case DSInvalidDestinationEndpoint:
		return "InvalidDestinationEndpoint"
	case DSNetworkACKFailure:
		return "NetworkACKFailure"
	case DSNotJoinedToNetwork:
		return "NotJoinedToNetwork"
	case DSSelfAddressed:
		return "SelfAddressed"
	case DSAddressNotFound:
		return "AddressNotFound"
	case DSRouteNotFound:
		return "RouteNotFound"
	case DSBroadcastFail:
		return "BroadcastFail"
	case DSInvalidBindingTableIndex:
		return "InvalidBindingTableIndex"
	case DSResourceError:
		return "ResourceError"
	case DSAttemptedBroadcastWithAPSTransmission:
		return "AttemptedBroadcastWithAPSTransmission"
	case DSAttemptedUnicastWithAPSTransmission:
		return "AttemptedUnicastWithAPSTransmission"
	case DSResourceError2:
		return "ResourceError2"
	case DSDataPayloadTooLarge:
		return "DataPayloadTooLarge"
	}
	return fmt.Sprintf("DeliveryStatus(%d)", ds)
}

type DiscoveryStatus byte

const (
	DSNoDiscoveryOverhead      DiscoveryStatus = 0x00
	DSAddressDiscovery         DiscoveryStatus = 0x01
	DSRouteDiscovery           DiscoveryStatus = 0x02
	DSAddressAndRoute          DiscoveryStatus = 0x03
	DSExtendedTimeoutDiscovery DiscoveryStatus = 0x40
)

func (ds DiscoveryStatus) String() string {
	switch ds {
	case DSNoDiscoveryOverhead:
		return "NoDiscoveryOverhead"
	case DSAddressDiscovery:
		return "AddressDiscovery"
	case DSRouteDiscovery:
		return "RouteDiscovery"
	case DSAddressAndRoute:
		return "AddressAndRoute"
	case DSExtendedTimeoutDiscovery:
		return "ExtendedTimeoutDiscovery"
	}
	return fmt.Sprintf("DiscoveryStatus(%d)", ds)
}

type TransmitStatus struct {
	DestinationAddress uint16
	RetryCount         int
	DeliveryStatus     DeliveryStatus
	DiscoveryStatus    DiscoveryStatus
}

type ReceiveOption byte

const (
	ROAcknowledged  ReceiveOption = 0x01
	ROBroadcast     ReceiveOption = 0x02
	ROEncrypted     ReceiveOption = 0x20
	ROFromEndDevice ReceiveOption = 0x40
)

func (o ReceiveOption) Has(opt ReceiveOption) bool {
	return (o & opt) != 0
}

func (o ReceiveOption) String() string {
	if o == 0 {
		return "None"
	}
	var opts []string
	if o.Has(ROAcknowledged) {
		opts = append(opts, "Acknowledged")
		o &^= ROAcknowledged
	}
	if o.Has(ROBroadcast) {
		opts = append(opts, "Broadcast")
		o &^= ROBroadcast
	}
	if o.Has(ROEncrypted) {
		opts = append(opts, "Encrypted")
		o &^= ROEncrypted
	}
	if o.Has(ROFromEndDevice) {
		opts = append(opts, "FromEndDevice")
		o &^= ROFromEndDevice
	}
	if o != 0 {
		opts = append(opts, fmt.Sprintf("ReceiveOption(%d)", o))
	}
	return strings.Join(opts, "|")
}

type ReceivePacket struct {
	SourceAddress   uint64
	SourceAddress16 uint16
	ReceiveOptions  ReceiveOption
	Data            []byte
}

type RouteRecordIndicator struct {
	SourceAddress   uint64
	SourceAddress16 uint16
	ReceiveOptions  ReceiveOption
	Addresses       []uint16
}

type CommandStatus byte

const (
	CSOK               CommandStatus = 0
	CSError            CommandStatus = 1
	CSInvalidCommand   CommandStatus = 2
	CSInvalidParameter CommandStatus = 3
	CSTxFailure        CommandStatus = 4
)

func (cs CommandStatus) String() string {
	switch cs {
	case CSOK:
		return "OK"
	case CSError:
		return "Error"
	case CSInvalidCommand:
		return "InvalidCommand"
	case CSInvalidParameter:
		return "InvalidParameter"
	case CSTxFailure:
		return "TxFailure"
	}
	return fmt.Sprintf("CommandStatus(%d)", cs)
}

type ATCommandResponse struct {
	ATCommand     ATCommand
	CommandStatus CommandStatus
	Data          []byte
}

type RemoteATCommandResponse struct {
	Address       uint64
	Address16     uint16
	ATCommand     ATCommand
	CommandStatus CommandStatus
	Data          []byte
}

type UnknownFrame []byte

// frameListener pairs a request's response channel with a done channel
// closed when the request finishes, so the read loop never blocks on a
// consumer that is gone.
type frameListener struct {
	ch   chan Event
	done chan struct{}
}

type XBee struct {
	Device
	port             io.ReadWriteCloser
	requestTimeout   time.Duration
	escaped          bool
	writeGate        chan struct{}
	eventCh          chan Event
	done             chan struct{}
	closeRequested   chan struct{}
	readerDone       chan struct{}
	doneOnce         sync.Once
	closeRequestOnce sync.Once
	portCloseOnce    sync.Once
	closeErr         error
	mu               sync.Mutex
	frameID          byte
	idMap            map[byte]*frameListener
}

// Event is a frame decoded from the device. The set of implementations is
// closed: ModemStatus, *ATCommandResponse, *RemoteATCommandResponse,
// *TransmitStatus, *ReceivePacket, *RouteRecordIndicator, and UnknownFrame.
type Event interface {
	isEvent()
}

func (ModemStatus) isEvent()              {}
func (*ATCommandResponse) isEvent()       {}
func (*RemoteATCommandResponse) isEvent() {}
func (*TransmitStatus) isEvent()          {}
func (*ReceivePacket) isEvent()           {}
func (*RouteRecordIndicator) isEvent()    {}
func (UnknownFrame) isEvent()             {}

const (
	AddressCoordinator uint64 = 0x0000000000000000
	AddressBroadcast   uint64 = 0x000000000000FFFF
	Address16Unknown   uint16 = 0xFFFE
	Address16Broadcast uint16 = 0xFFFE
)

type TransmitOption byte

const (
	TODisableRetriesAndRouteRepair TransmitOption = 0x01
	TOEnableAPSEncryption          TransmitOption = 0x20
	TOExtendedTxTimeout            TransmitOption = 0x40
	validTransmitOptions           TransmitOption = TODisableRetriesAndRouteRepair | TOEnableAPSEncryption | TOExtendedTxTimeout
)

func (o TransmitOption) Has(opt TransmitOption) bool {
	return (o & opt) != 0
}

func (o TransmitOption) String() string {
	if o == 0 {
		return "None"
	}
	var opts []string
	if o.Has(TODisableRetriesAndRouteRepair) {
		opts = append(opts, "DisableRetriesAndRouteRepair")
		o &^= TODisableRetriesAndRouteRepair
	}
	if o.Has(TOEnableAPSEncryption) {
		opts = append(opts, "EnableAPSEncryption")
		o &^= TOEnableAPSEncryption
	}
	if o.Has(TOExtendedTxTimeout) {
		opts = append(opts, "TOExtendedTxTimeout")
		o &^= TOExtendedTxTimeout
	}
	if o != 0 {
		opts = append(opts, fmt.Sprintf("TransmitOption(%d)", o))
	}
	return strings.Join(opts, "|")
}

// RemoteATOption is the option byte for remote AT command frames.
type RemoteATOption byte

const (
	// RATApplyChanges applies register writes on the remote device
	// immediately instead of staging them until its next apply or reset.
	RATApplyChanges      RemoteATOption = 0x02
	validRemoteATOptions RemoteATOption = RATApplyChanges
)

func (o RemoteATOption) String() string {
	if o == 0 {
		return "None"
	}
	var opts []string
	if o&RATApplyChanges != 0 {
		opts = append(opts, "ApplyChanges")
		o &^= RATApplyChanges
	}
	if o != 0 {
		opts = append(opts, fmt.Sprintf("RemoteATOption(%d)", o))
	}
	return strings.Join(opts, "|")
}

// APIMode is the device's serial framing mode reported by the AP register.
type APIMode byte

const (
	APITransparent APIMode = 0
	APIUnescaped   APIMode = 1
	APIEscaped     APIMode = 2
)

func (m APIMode) String() string {
	switch m {
	case APITransparent:
		return "Transparent"
	case APIUnescaped:
		return "API"
	case APIEscaped:
		return "EscapedAPI"
	}
	return fmt.Sprintf("APIMode(%d)", byte(m))
}

// OpenOptions configures request waits and the unsolicited event buffer.
type OpenOptions struct {
	// RequestTimeout bounds local AT, remote AT, and transmit status waits
	// as a ceiling on top of the caller's context deadline. Values less
	// than or equal to zero use the default timeout.
	RequestTimeout time.Duration
	// EventBuffer sets the number of unsolicited events buffered before new
	// events are dropped. Zero uses the default buffer size; negative values
	// are invalid.
	EventBuffer int
	// APIMode selects the framing used to talk to the device: the zero
	// value and APIUnescaped read and write unescaped frames, APIEscaped
	// escapes and unescapes them.
	APIMode APIMode
}

// Open starts reading frames from device. The XBee instance owns device and
// closes it when Close is called.
func Open(device io.ReadWriteCloser) (*XBee, error) {
	return OpenWithOptions(device, OpenOptions{})
}

// OpenWithOptions starts a device reader with the given request timeout and
// event buffer configuration. On success the XBee owns device and closes it
// when Close is called; on error the caller retains ownership.
func OpenWithOptions(device io.ReadWriteCloser, opts OpenOptions) (*XBee, error) {
	if device == nil || opts.EventBuffer < 0 {
		return nil, ErrInvalidParameter
	}
	if opts.RequestTimeout <= 0 {
		opts.RequestTimeout = defaultRequestTimeout
	}
	xb := &XBee{
		port:           device,
		escaped:        opts.APIMode == APIEscaped,
		writeGate:      make(chan struct{}, 1),
		eventCh:        make(chan Event, opts.eventBuffer()),
		done:           make(chan struct{}),
		closeRequested: make(chan struct{}),
		readerDone:     make(chan struct{}),
		requestTimeout: opts.RequestTimeout,
		idMap:          make(map[byte]*frameListener),
	}
	go func() {
		err := xb.readLoop()
		if err != nil {
			select {
			case <-xb.closeRequested:
			default:
				slog.Warn("XBee read loop stopped unexpectedly", "err", err)
			}
		}
	}()
	xb.d = xb
	return xb, nil
}

func (opts OpenOptions) eventBuffer() int {
	if opts.EventBuffer == 0 {
		return 8
	}
	return opts.EventBuffer
}

// Close stops the read loop and closes the underlying port. It requires
// the port's Close to unblock a pending Read, which samuelks.com/serial
// guarantees.
func (xb *XBee) Close() error {
	xb.closeRequestOnce.Do(func() {
		close(xb.closeRequested)
	})
	xb.doneOnce.Do(func() {
		close(xb.done)
	})
	xb.portCloseOnce.Do(func() {
		xb.closeErr = xb.port.Close()
	})
	<-xb.readerDone
	return xb.closeErr
}

// Events returns the channel of unsolicited device events. It is
// receive-only and closes after the reader exits. Its buffer defaults to
// eight events and can be changed with OpenWithOptions. When full, new
// unsolicited events are dropped and logged; read events promptly.
func (xb *XBee) Events() <-chan Event {
	return xb.eventCh
}

func (xb *XBee) atCommand(ctx context.Context, cmd ATCommand, val []byte) ([]byte, error) {
	if len(val) > 65536-8 {
		return nil, fmt.Errorf("xbee: value too long for at command write (%d bytes)", len(val))
	}
	ctx, cancel := context.WithTimeout(ctx, xb.requestTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	frameID, l, err := xb.registerListener()
	if err != nil {
		return nil, err
	}
	defer xb.unregisterListener(frameID)
	frame := []byte{frameLocalATCommandRequest, frameID, cmd[0], cmd[1]}
	frame = append(frame, val...)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := xb.writeFrame(ctx, frame); err != nil {
		return nil, err
	}
	ev, err := xb.waitForEvent(ctx, l.ch)
	if err != nil {
		return nil, err
	}
	res, ok := ev.(*ATCommandResponse)
	if !ok {
		return nil, fmt.Errorf("xbee: wrong frame, expected AT response got %T", ev)
	}
	if err := validateATResponse(cmd, res); err != nil {
		return nil, err
	}
	return res.Data, nil
}

func (xb *XBee) remoteATCommand(ctx context.Context, remoteAddr uint64, remoteAddr16 uint16, opts RemoteATOption, cmd ATCommand, val []byte) ([]byte, error) {
	if len(val) > 65536-20 {
		return nil, fmt.Errorf("xbee: value too long for at command write (%d bytes)", len(val))
	}
	if opts&^validRemoteATOptions != 0 {
		return nil, fmt.Errorf("%w: unknown remote AT options %#x", ErrInvalidParameter, opts&^validRemoteATOptions)
	}
	ctx, cancel := context.WithTimeout(ctx, xb.requestTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	frameID, l, err := xb.registerListener()
	if err != nil {
		return nil, err
	}
	defer xb.unregisterListener(frameID)
	frame := []byte{
		frameRemoteATCommandRequest, frameID,
		byte(remoteAddr >> 56), byte(remoteAddr >> 48), byte(remoteAddr >> 40), byte(remoteAddr >> 32),
		byte(remoteAddr >> 24), byte(remoteAddr >> 16), byte(remoteAddr >> 8), byte(remoteAddr),
		byte(remoteAddr16 >> 8), byte(remoteAddr16), byte(opts), cmd[0], cmd[1],
	}
	frame = append(frame, val...)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := xb.writeFrame(ctx, frame); err != nil {
		return nil, err
	}
	ev, err := xb.waitForEvent(ctx, l.ch)
	if err != nil {
		return nil, err
	}
	res, ok := ev.(*RemoteATCommandResponse)
	if !ok {
		return nil, fmt.Errorf("xbee: wrong frame, expected AT response got %T", ev)
	}
	if err := validateRemoteATResponse(cmd, res); err != nil {
		return nil, err
	}
	return res.Data, nil
}

// RemoteDevice returns a Device that runs AT commands on a remote module
// over the mesh network.
func (xb *XBee) RemoteDevice(remoteAddr uint64, remoteAddr16 uint16, opts RemoteATOption) *Device {
	return &Device{
		d: &remoteDevice{
			remoteAddr:   remoteAddr,
			remoteAddr16: remoteAddr16,
			opts:         opts,
			d:            xb,
		},
	}
}

func (dev *Device) SerialNumber(ctx context.Context) (uint64, error) {
	res, err := dev.d.atCommand(ctx, atSerialNumberHigh, nil)
	if err != nil {
		return 0, err
	}
	if len(res) != 4 {
		return 0, fmt.Errorf("xbee.SerialNumber: expected 4 bytes got %d", len(res))
	}
	serial := uint64(binary.BigEndian.Uint32(res)) << 32
	res, err = dev.d.atCommand(ctx, atSerialNumberLow, nil)
	if err != nil {
		return 0, err
	}
	if len(res) != 4 {
		return 0, fmt.Errorf("xbee.SerialNumber: expected 4 bytes got %d", len(res))
	}
	serial |= uint64(binary.BigEndian.Uint32(res))
	return serial, nil
}

func (dev *Device) NodeIdentifier(ctx context.Context) (string, error) {
	ni, err := dev.d.atCommand(ctx, atNodeIdentifier, nil)
	if err != nil {
		return "", err
	}
	if err := validateNodeIdentifier(string(ni)); err != nil {
		return "", fmt.Errorf("xbee.NodeIdentifier: invalid response: %w", err)
	}
	return string(ni), nil
}

func (dev *Device) SetNodeIdentifier(ctx context.Context, ni string) error {
	if err := validateNodeIdentifier(ni); err != nil {
		return fmt.Errorf("xbee.SetNodeIdentifier: %w", err)
	}
	_, err := dev.d.atCommand(ctx, atNodeIdentifier, []byte(ni))
	return err
}

func validateNodeIdentifier(ni string) error {
	if len(ni) > 20 {
		return fmt.Errorf("%w: node identifier must be at most 20 bytes", ErrInvalidParameter)
	}
	for _, b := range []byte(ni) {
		if b < 0x20 || b > 0x7e {
			return fmt.Errorf("%w: node identifier must contain printable ASCII", ErrInvalidParameter)
		}
	}
	return nil
}

func (dev *Device) DeviceTypeIdentifier(ctx context.Context) (uint32, error) {
	b, err := dev.d.atCommand(ctx, atDeviceTypeIdentifier, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("DeviceTypeIdentifier", b, 4); err != nil {
		return 0, err
	}
	var did uint32
	for _, b := range b {
		did <<= 8
		did |= uint32(b)
	}
	return did, err
}

func (dev *Device) HardwareVersion(ctx context.Context) (uint16, error) {
	b, err := dev.d.atCommand(ctx, atHardwareVersion, nil)
	if err != nil {
		return 0, err
	}
	if len(b) != 2 {
		return 0, fmt.Errorf("xbee.HardwareVersion: expected 2 byte response got %d", len(b))
	}
	return (uint16(b[0]) << 8) | uint16(b[1]), nil
}

// AssociationIndication reads information about the last join attempt.
func (dev *Device) AssociationIndication(ctx context.Context) (AssociationIndication, error) {
	b, err := dev.d.atCommand(ctx, atAssociationIndication, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("AssociationIndication", b, 1); err != nil {
		return 0, err
	}
	return AssociationIndication(b[0]), nil
}

func (dev *Device) InterfaceDataRate(ctx context.Context) (int, error) {
	b, err := dev.d.atCommand(ctx, atInterfaceDataRate, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("InterfaceDataRate", b, 1, 4); err != nil {
		return 0, err
	}
	rate := decodeUint(b)
	if rate <= 7 {
		return standardDataRates[rate], nil
	}
	return int(rate), nil
}

func (dev *Device) SetInterfaceDataRate(ctx context.Context, baud int) error {
	// Match against standard rates first
	si := -1
	for i, b := range standardDataRates {
		if b == baud {
			si = i
			break
		}
	}
	if si < 0 {
		if baud < 0x80 || baud > 0xE1000 {
			return fmt.Errorf("%w: baud rate %d is outside the supported range", ErrInvalidParameter, baud)
		}
		si = baud
	}
	buf := []byte{
		byte(si >> 24),
		byte(si >> 16),
		byte(si >> 8),
		byte(si & 0xff),
	}
	_, err := dev.d.atCommand(ctx, atInterfaceDataRate, buf)
	return err
}

// AggregateRoutingNotification returns the periodic time for
// broadcasting aggregate route messages. If used, these messages
// enable many-to-one routing to the broadcasting device. Set AR to 0x00
// to send only one broadcast, to 0xFF to disable broadcasts, or to other
// values for periodic broadcasts in 10 second units.
func (dev *Device) AggregateRoutingNotification(ctx context.Context) (byte, error) {
	b, err := dev.d.atCommand(ctx, atAggregateRoutingNotification, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("AggregateRoutingNotification", b, 1); err != nil {
		return 0, err
	}
	return byte(decodeUint(b)), err
}

// SetAggregateRoutingNotification sets the periodic time for
// broadcasting aggregate route messages. If used, these messages
// enable many-to-one routing to the broadcasting device. Set AR to 0x00
// to send only one broadcast, to 0xFF to disable broadcasts, or to other
// values for periodic broadcasts in 10 second units.
func (dev *Device) SetAggregateRoutingNotification(ctx context.Context, units byte) error {
	buf := []byte{units}
	_, err := dev.d.atCommand(ctx, atAggregateRoutingNotification, buf)
	return err
}

func (dev *Device) ExtendedPANID(ctx context.Context) (uint64, error) {
	b, err := dev.d.atCommand(ctx, atExtendedPANID, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("ExtendedPANID", b, 8); err != nil {
		return 0, err
	}
	return uint64(decodeUint(b)), nil
}

func (dev *Device) SetExtendedPANID(ctx context.Context, id uint64) error {
	b := []byte{
		byte(id >> 56),
		byte(id >> 48),
		byte(id >> 40),
		byte(id >> 32),
		byte(id >> 24),
		byte(id >> 16),
		byte(id >> 8),
		byte(id & 0xff),
	}
	_, err := dev.d.atCommand(ctx, atExtendedPANID, b)
	return err
}

func (dev *Device) OperatingExtendedPANID(ctx context.Context) (uint64, error) {
	b, err := dev.d.atCommand(ctx, atOperatingExtendedPANID, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("OperatingExtendedPANID", b, 8); err != nil {
		return 0, err
	}
	return uint64(decodeUint(b)), nil
}

func (dev *Device) MaximumRFPayloadBytes(ctx context.Context) (int, error) {
	b, err := dev.d.atCommand(ctx, atMaximumRFPayloadBytes, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("MaximumRFPayloadBytes", b, 2); err != nil {
		return 0, err
	}
	return int(decodeUint(b)), nil
}

func (dev *Device) EncryptionEnabled(ctx context.Context) (bool, error) {
	b, err := dev.d.atCommand(ctx, atEncryptionEnabled, nil)
	if err != nil {
		return false, err
	}
	if err := requireResponseLength("EncryptionEnabled", b, 1); err != nil {
		return false, err
	}
	return b[0] != 0, nil
}

func (dev *Device) SetEncryptionEnabled(ctx context.Context, enabled bool) error {
	b := []byte{0}
	if enabled {
		b[0] = 1
	}
	_, err := dev.d.atCommand(ctx, atEncryptionEnabled, b)
	return err
}

func (dev *Device) EncryptionOptions(ctx context.Context) (SecurityOption, error) {
	b, err := dev.d.atCommand(ctx, atEncryptionOptions, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("EncryptionOptions", b, 1); err != nil {
		return 0, err
	}
	return SecurityOption(decodeUint(b)), nil
}

func (dev *Device) SetEncryptionOptions(ctx context.Context, opt SecurityOption) error {
	if opt&^SecurityOption(SOSendUnsecureKeyOTA|SOUseTrustCenter) != 0 {
		return fmt.Errorf("%w: unknown security options %#x", ErrInvalidParameter, opt&^SecurityOption(SOSendUnsecureKeyOTA|SOUseTrustCenter))
	}
	_, err := dev.d.atCommand(ctx, atEncryptionOptions, []byte{byte(opt)})
	return err
}

func (dev *Device) SetNetworkEncryptionKey(ctx context.Context, key []byte) error {
	if len(key) == 0 {
		// The xbee will set a random key when provided with zero key
		key = make([]byte, 16)
	} else if len(key) != 16 {
		return fmt.Errorf("xbee.SetNetworkEncryptionKey: key must be 128 bits (16 bytes), got %d bits", len(key)*8)
	}
	_, err := dev.d.atCommand(ctx, atNetworkEncryptionKey, key)
	return err
}

func (dev *Device) SetLinkKey(ctx context.Context, key []byte) error {
	if len(key) != 16 {
		return fmt.Errorf("xbee.SetLinkKey: key must be 128-bits (16 bytes) not %d-bits", len(key)*8)
	}
	_, err := dev.d.atCommand(ctx, atLinkKey, key)
	return err
}

func (dev *Device) NodeDiscoveryTimeout(ctx context.Context) (time.Duration, error) {
	b, err := dev.d.atCommand(ctx, atNodeDiscoveryTimeout, nil)
	if err != nil {
		return 0, err
	}
	// Some firmware returns NT as a two-byte value.
	if err := requireResponseLength("NodeDiscoveryTimeout", b, 1, 2); err != nil {
		return 0, err
	}
	return time.Duration(time.Duration(decodeUint(b)) * 100 * time.Millisecond), nil
}

func (dev *Device) NodeDiscoveryOptions(ctx context.Context) (NodeDiscoveryOption, error) {
	b, err := dev.d.atCommand(ctx, atNodeDiscoveryOptions, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("NodeDiscoveryOptions", b, 1); err != nil {
		return 0, err
	}
	return NodeDiscoveryOption(int(decodeUint(b))), nil
}

func (dev *Device) SetNodeDiscoveryOptions(ctx context.Context, o NodeDiscoveryOption) error {
	const validOptions = NDOIncludeDeviceType | NDOIncludeLocalDevice
	if o < 0 || o&^validOptions != 0 {
		return fmt.Errorf("%w: unknown node discovery options %#x", ErrInvalidParameter, o&^validOptions)
	}
	_, err := dev.d.atCommand(ctx, atNodeDiscoveryOptions, []byte{byte(o)})
	return err
}

// APIMode reads the device's serial framing mode.
func (dev *Device) APIMode(ctx context.Context) (APIMode, error) {
	b, err := dev.d.atCommand(ctx, atAPIEnable, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("APIMode", b, 1); err != nil {
		return 0, err
	}
	return APIMode(b[0]), nil
}

// WriteConfig writes the current configuration registers to non-volatile
// memory so they persist across power cycles. Use it sparingly; the module
// supports a limited number of write cycles.
func (dev *Device) WriteConfig(ctx context.Context) error {
	_, err := dev.d.atCommand(ctx, atWrite, nil)
	return err
}

// ApplyChanges applies staged register writes, taking effect without a
// reset.
func (dev *Device) ApplyChanges(ctx context.Context) error {
	_, err := dev.d.atCommand(ctx, atApplyChanges, nil)
	return err
}

// RestoreDefaults restores the module's configuration registers to
// factory defaults. On a remote device this can strand it off the network.
func (dev *Device) RestoreDefaults(ctx context.Context) error {
	_, err := dev.d.atCommand(ctx, atRestoreDefaults, nil)
	return err
}

// SoftwareReset resets the module. The module answers OK and then resets
// about two seconds later, announced as a ModemStatus hardware-reset event
// on the open connection; wait for the event rather than reopening.
func (dev *Device) SoftwareReset(ctx context.Context) error {
	_, err := dev.d.atCommand(ctx, atSoftwareReset, nil)
	return err
}

// DestinationAddress returns the 64-bit destination address formed from
// the DH and DL registers.
func (dev *Device) DestinationAddress(ctx context.Context) (uint64, error) {
	high, err := dev.d.atCommand(ctx, atDestinationAddressHigh, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("DestinationAddress high", high, 4); err != nil {
		return 0, err
	}
	low, err := dev.d.atCommand(ctx, atDestinationAddressLow, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("DestinationAddress low", low, 4); err != nil {
		return 0, err
	}
	return decodeUint(high)<<32 | decodeUint(low), nil
}

// SetDestinationAddress writes the 64-bit destination address to the DH and
// DL registers. If one half fails the error says which half was written.
func (dev *Device) SetDestinationAddress(ctx context.Context, addr uint64) error {
	high := []byte{byte(addr >> 56), byte(addr >> 48), byte(addr >> 40), byte(addr >> 32)}
	if _, err := dev.d.atCommand(ctx, atDestinationAddressHigh, high); err != nil {
		return fmt.Errorf("xbee.SetDestinationAddress: DH failed, DL not written: %w", err)
	}
	low := []byte{byte(addr >> 24), byte(addr >> 16), byte(addr >> 8), byte(addr)}
	if _, err := dev.d.atCommand(ctx, atDestinationAddressLow, low); err != nil {
		return fmt.Errorf("xbee.SetDestinationAddress: DH written, DL failed: %w", err)
	}
	return nil
}

// NetworkAddress returns the 16-bit network address from the MY register.
// Address16Unknown means the module has not joined a network.
func (dev *Device) NetworkAddress(ctx context.Context) (uint16, error) {
	b, err := dev.d.atCommand(ctx, at16BitNetworkAddress, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("NetworkAddress", b, 2); err != nil {
		return 0, err
	}
	return (uint16(b[0]) << 8) | uint16(b[1]), nil
}

// ParentNetworkAddress returns the 16-bit network address of the module's
// parent from the MP register.
func (dev *Device) ParentNetworkAddress(ctx context.Context) (uint16, error) {
	b, err := dev.d.atCommand(ctx, at16BitParentNetworkAddress, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("ParentNetworkAddress", b, 2); err != nil {
		return 0, err
	}
	return (uint16(b[0]) << 8) | uint16(b[1]), nil
}

// RemainingChildren returns the number of end device children the module
// can still allow to join, from the NC register.
func (dev *Device) RemainingChildren(ctx context.Context) (int, error) {
	b, err := dev.d.atCommand(ctx, atChildrenRemaining, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("RemainingChildren", b, 1, 2); err != nil {
		return 0, err
	}
	return int(decodeUint(b)), nil
}

// PANConflictThreshold returns the number of PAN id conflict reports
// needed within one minute to trigger a PAN id change, from the CR
// register.
func (dev *Device) PANConflictThreshold(ctx context.Context) (int, error) {
	b, err := dev.d.atCommand(ctx, atConflictReport, nil)
	if err != nil {
		return 0, err
	}
	if err := requireResponseLength("PANConflictThreshold", b, 1); err != nil {
		return 0, err
	}
	return int(decodeUint(b)), nil
}

// SetPANConflictThreshold sets the number of PAN id conflict reports
// needed within one minute to trigger a PAN id change.
func (dev *Device) SetPANConflictThreshold(ctx context.Context, threshold int) error {
	if threshold < 1 || threshold > 0x3f {
		return fmt.Errorf("%w: PAN conflict threshold %d is outside 1-63", ErrInvalidParameter, threshold)
	}
	_, err := dev.d.atCommand(ctx, atConflictReport, []byte{byte(threshold)})
	return err
}

func (xb *XBee) NodeDiscover(ctx context.Context, wait time.Duration) ([]*Node, error) {
	if wait < 0 {
		return nil, fmt.Errorf("%w: node discovery wait must not be negative", ErrInvalidParameter)
	}
	frameID, l, err := xb.registerListener()
	if err != nil {
		return nil, err
	}
	defer xb.unregisterListener(frameID)
	if err := xb.writeFrame(ctx, []byte{frameLocalATCommandRequest, frameID, atNodeDiscover[0], atNodeDiscover[1]}); err != nil {
		return nil, err
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var nodes []*Node
	for {
		var ev Event
		select {
		case <-timer.C:
			return nodes, nil
		case <-ctx.Done():
			return nodes, ctx.Err()
		case <-xb.done:
			select {
			case ev = <-l.ch:
			default:
				return nodes, ErrClosed
			}
		case ev = <-l.ch:
		}
		res, ok := ev.(*ATCommandResponse)
		if !ok {
			return nil, fmt.Errorf("xbee: wrong frame, expected AT response got %T", ev)
		}
		if err := validateATResponse(atNodeDiscover, res); err != nil {
			return nodes, err
		}
		node, complete, err := parseNodeDiscovery(res.Data)
		if err != nil {
			return nodes, err
		}
		if complete {
			return nodes, nil
		}
		nodes = append(nodes, node)
	}
}

func parseNodeDiscovery(data []byte) (*Node, bool, error) {
	if len(data) == 0 {
		return nil, true, nil
	}
	if len(data) < 19 {
		return nil, false, fmt.Errorf("xbee.NodeDiscover: device frame is too short: %d bytes", len(data))
	}

	nodeIDData := data[10:]
	terminator := bytes.IndexByte(nodeIDData, 0)
	if terminator < 0 {
		return nil, false, errors.New("xbee.NodeDiscover: null terminator not found for node identifier")
	}
	if terminator > 20 {
		return nil, false, fmt.Errorf("xbee.NodeDiscover: node identifier is too long: %d bytes", terminator)
	}
	fields := nodeIDData[terminator+1:]
	if len(fields) < 8 {
		return nil, false, fmt.Errorf("xbee.NodeDiscover: device frame has %d trailing bytes, expected at least 8", len(fields))
	}
	return &Node{
		NetworkAddress:       (uint16(data[0]) << 8) | uint16(data[1]),
		SerialNumber:         decodeUint(data[2:10]),
		NodeID:               string(nodeIDData[:terminator]),
		ParentNetworkAddress: (uint16(fields[0]) << 8) | uint16(fields[1]),
		DeviceType:           DeviceType(fields[2]),
		Status:               fields[3],
		ProfileID:            (uint16(fields[4]) << 8) | uint16(fields[5]),
		ManufacturerID:       ManufacturerID((uint16(fields[6]) << 8) | uint16(fields[7])),
	}, false, nil
}

func (xb *XBee) ActiveScan(ctx context.Context, wait time.Duration) ([]*ActiveScanDevice, error) {
	if wait < 0 {
		return nil, fmt.Errorf("%w: active scan wait must not be negative", ErrInvalidParameter)
	}
	frameID, l, err := xb.registerListener()
	if err != nil {
		return nil, err
	}
	defer xb.unregisterListener(frameID)
	if err := xb.writeFrame(ctx, []byte{frameLocalATCommandRequest, frameID, atActiveScan[0], atActiveScan[1]}); err != nil {
		return nil, err
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	var devices []*ActiveScanDevice
	for {
		var ev Event
		select {
		case <-timer.C:
			return devices, nil
		case <-ctx.Done():
			return devices, ctx.Err()
		case <-xb.done:
			select {
			case ev = <-l.ch:
			default:
				return devices, ErrClosed
			}
		case ev = <-l.ch:
		}
		res, ok := ev.(*ATCommandResponse)
		if !ok {
			return nil, fmt.Errorf("xbee: wrong frame, expected AT response got %T", ev)
		}
		if err := validateATResponse(atActiveScan, res); err != nil {
			return devices, err
		}
		if len(res.Data) == 0 {
			return devices, nil
		}
		if len(res.Data) != 16 {
			return devices, fmt.Errorf("xbee.ActiveScan: expected 16-byte device frame, got %d", len(res.Data))
		}
		devices = append(devices, &ActiveScanDevice{
			Type:         res.Data[0],
			Channel:      res.Data[1],
			PAN:          uint16(decodeUint(res.Data[2:4])),
			ExtendedPAN:  uint64(decodeUint(res.Data[4:12])),
			AllowJoin:    res.Data[12] != 0,
			StackProfile: res.Data[13],
			LQI:          res.Data[14],
			RSSI:         int8(res.Data[15]),
		})
	}
}

func validateATResponse(cmd ATCommand, res *ATCommandResponse) error {
	if res.ATCommand != cmd {
		return fmt.Errorf("xbee: expected AT command response cmd %02x%02x got %02x%02x", cmd[0], cmd[1], res.ATCommand[0], res.ATCommand[1])
	}
	return validateCommandStatus(cmd, res.CommandStatus)
}

func validateRemoteATResponse(cmd ATCommand, res *RemoteATCommandResponse) error {
	if res.ATCommand != cmd {
		return fmt.Errorf("xbee: expected AT command response cmd %02x%02x got %02x%02x", cmd[0], cmd[1], res.ATCommand[0], res.ATCommand[1])
	}
	return validateCommandStatus(cmd, res.CommandStatus)
}

func validateCommandStatus(cmd ATCommand, status CommandStatus) error {
	switch status {
	case CSOK:
	case CSError, CSInvalidCommand, CSInvalidParameter, CSTxFailure:
		return &ATError{Command: cmd, Status: status}
	default:
		return fmt.Errorf("xbee: unknown error %d", status)
	}
	return nil
}

func requireResponseLength(name string, data []byte, lengths ...int) error {
	if slices.Contains(lengths, len(data)) {
		return nil
	}
	return fmt.Errorf("xbee.%s: unexpected response length %d", name, len(data))
}

// TransmitRequest describes one Zigbee data transmission.
type TransmitRequest struct {
	// Destination is the 64-bit address of the target device.
	Destination uint64
	// Address16 is the target's 16-bit network address. Zero selects the
	// unknown address, letting the network resolve the destination from
	// the 64-bit address; the coordinator's 16-bit address cannot be
	// selected this way.
	Address16 uint16
	// BroadcastRadius is the maximum number of hops for broadcasts; zero
	// uses the network maximum.
	BroadcastRadius byte
	Options         TransmitOption
	Data            []byte
}

// extendedTimeoutFactor scales the transmit status wait when
// TOExtendedTxTimeout is set, covering the module's extended retry window
// for sleepy end devices.
const extendedTimeoutFactor = 7

// Transmit sends a Zigbee packet and waits for its delivery status. It
// returns the status and an error together when delivery fails.
// Cancellation stops waiting but cannot retract a request already sent.
func (xb *XBee) Transmit(ctx context.Context, req TransmitRequest) (*TransmitStatus, error) {
	if len(req.Data) > 65536-20 {
		return nil, fmt.Errorf("xbee: data too long for transmit (%d bytes)", len(req.Data))
	}
	if req.Options&^validTransmitOptions != 0 {
		return nil, fmt.Errorf("%w: unknown transmit options %#x", ErrInvalidParameter, req.Options&^validTransmitOptions)
	}
	if req.Address16 == 0 {
		req.Address16 = Address16Unknown
	}
	ctx, cancel := context.WithTimeout(ctx, xb.transmitTimeout(req.Options))
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	frameID, l, err := xb.registerListener()
	if err != nil {
		return nil, err
	}
	defer xb.unregisterListener(frameID)
	frame := []byte{
		frameZigBeeTransmitRequest, frameID,
		byte(req.Destination >> 56), byte(req.Destination >> 48), byte(req.Destination >> 40), byte(req.Destination >> 32),
		byte(req.Destination >> 24), byte(req.Destination >> 16), byte(req.Destination >> 8), byte(req.Destination),
		byte(req.Address16 >> 8), byte(req.Address16), req.BroadcastRadius, byte(req.Options),
	}
	frame = append(frame, req.Data...)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := xb.writeFrame(ctx, frame); err != nil {
		return nil, err
	}
	ev, err := xb.waitForEvent(ctx, l.ch)
	if err != nil {
		return nil, err
	}
	status, ok := ev.(*TransmitStatus)
	if !ok {
		return nil, fmt.Errorf("xbee: wrong frame, expected transmit status got %T", ev)
	}
	if status.DeliveryStatus != DSSuccess {
		return status, fmt.Errorf("%w: %s", ErrTXFailure, status.DeliveryStatus)
	}
	return status, nil
}

func (xb *XBee) transmitTimeout(options TransmitOption) time.Duration {
	if options.Has(TOExtendedTxTimeout) {
		return xb.requestTimeout * extendedTimeoutFactor
	}
	return xb.requestTimeout
}

func (xb *XBee) registerListener() (byte, *frameListener, error) {
	xb.mu.Lock()
	defer xb.mu.Unlock()
	for range 255 {
		xb.frameID++
		if xb.frameID == 0 {
			xb.frameID = 1
		}
		if _, exists := xb.idMap[xb.frameID]; exists {
			continue
		}
		l := &frameListener{ch: make(chan Event, 1), done: make(chan struct{})}
		xb.idMap[xb.frameID] = l
		return xb.frameID, l, nil
	}
	return 0, nil, errors.New("xbee: all frame IDs are in use")
}

func (xb *XBee) unregisterListener(frameID byte) {
	xb.mu.Lock()
	defer xb.mu.Unlock()
	if l, ok := xb.idMap[frameID]; ok {
		delete(xb.idMap, frameID)
		close(l.done)
	}
}

func (xb *XBee) waitForEvent(ctx context.Context, ch <-chan Event) (Event, error) {
	select {
	case ev := <-ch:
		return ev, nil
	default:
	}
	select {
	case ev := <-ch:
		return ev, nil
	case <-ctx.Done():
		select {
		case ev := <-ch:
			return ev, nil
		default:
		}
		return nil, ctx.Err()
	case <-xb.done:
		select {
		case ev := <-ch:
			return ev, nil
		default:
		}
		return nil, ErrClosed
	}
}

func (xb *XBee) writeFrame(ctx context.Context, payload []byte) error {
	if len(payload) > 65535 {
		return fmt.Errorf("xbee: cannot write frame of size %d", len(payload))
	}
	frame := make([]byte, len(payload)+4)
	frame[0] = frameDelimiter
	frame[1] = byte(len(payload) >> 8)
	frame[2] = byte(len(payload))
	copy(frame[3:], payload)
	var checksum byte
	for _, v := range payload {
		checksum += v
	}
	frame[len(frame)-1] = 0xff - checksum
	if xb.escaped {
		frame = escapeFrame(frame)
	}

	select {
	case xb.writeGate <- struct{}{}:
		defer func() {
			<-xb.writeGate
		}()
	case <-ctx.Done():
		return ctx.Err()
	case <-xb.done:
		return ErrClosed
	}
	select {
	case <-xb.done:
		return ErrClosed
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	n, err := xb.port.Write(frame)
	if err != nil {
		return err
	}
	if n != len(frame) {
		return io.ErrShortWrite
	}
	return nil
}

// escapeFrame escapes every byte after the frame delimiter for escaped API
// mode: bytes needing escape become 0x7d followed by the byte XOR 0x20.
func escapeFrame(frame []byte) []byte {
	out := make([]byte, 0, len(frame))
	out = append(out, frame[0])
	for _, b := range frame[1:] {
		if frameNeedsEscape(b) {
			out = append(out, frameEscapeMarker, b^frameEscapeXOR)
			continue
		}
		out = append(out, b)
	}
	return out
}

// frameNeedsEscape reports whether b must be escaped in escaped API mode.
func frameNeedsEscape(b byte) bool {
	return b == frameDelimiter || b == frameEscapeMarker || b == frameXON || b == frameXOFF
}

// frameReader reads frame bytes from the device stream, transparently
// unescaping in escaped API mode.
type frameReader struct {
	rd      *bufio.Reader
	escaped bool
}

// ReadFull reads exactly len(buf) frame bytes.
func (r *frameReader) ReadFull(buf []byte) error {
	if !r.escaped {
		_, err := io.ReadFull(r.rd, buf)
		return err
	}
	for i := range buf {
		b, err := r.rd.ReadByte()
		if err != nil {
			return err
		}
		if b == frameEscapeMarker {
			if b, err = r.rd.ReadByte(); err != nil {
				return err
			}
			b ^= frameEscapeXOR
		}
		buf[i] = b
	}
	return nil
}

func (xb *XBee) readLoop() error {
	defer func() {
		xb.doneOnce.Do(func() {
			close(xb.done)
		})
		close(xb.eventCh)
		close(xb.readerDone)
	}()
	rd := bufio.NewReader(xb.port)
	fr := &frameReader{rd: rd, escaped: xb.escaped}
	for {
		// The delimiter is never escaped; scan for it raw.
		if b, err := rd.ReadByte(); err != nil {
			return err
		} else if b != frameDelimiter {
			slog.Debug("discarding byte while looking for XBee frame delimiter", "byte", b)
			continue
		}
		// Read frame length
		var header [2]byte
		if err := fr.ReadFull(header[:]); err != nil {
			return err
		}
		frameLen := (int(header[0]) << 8) | int(header[1])
		// +1 for checksum
		buf := make([]byte, frameLen+1)
		if err := fr.ReadFull(buf); err != nil {
			return err
		}
		checksum := byte(0)
		for _, b := range buf {
			checksum += b
		}
		if checksum != 0xff {
			slog.Warn("dropping XBee frame with invalid checksum", "checksum", checksum, "frame_length", frameLen)
		} else {
			frameID, ev, err := decodeFrame(buf[:len(buf)-1])
			if err != nil {
				slog.Warn("dropping malformed XBee frame", "frame_length", frameLen, "err", err)
				continue
			}
			var l *frameListener
			if frameID != 0 {
				xb.mu.Lock()
				l = xb.idMap[frameID]
				xb.mu.Unlock()
			}
			if l != nil {
				// Request consumers drain their channel or unregister, so
				// block until the response is delivered instead of dropping it.
				select {
				case l.ch <- ev:
				case <-l.done:
					slog.Debug("dropping late XBee response after its request finished", "frame_id", frameID)
				case <-xb.done:
					return nil
				}
			} else {
				select {
				case xb.eventCh <- ev:
				case <-xb.done:
					return nil
				default:
					slog.Warn("dropping unsolicited XBee event because the event queue is full",
						"event_type", fmt.Sprintf("%T", ev))
				}
			}
		}
	}
}

func decodeFrame(frame []byte) (byte, Event, error) {
	if len(frame) < 2 {
		return 0, nil, errors.New("frame is too short")
	}

	switch frame[0] {
	case frameModemStatus:
		return 0, ModemStatus(frame[1]), nil
	case frameLocalATCommandResponse:
		if len(frame) < 5 {
			return 0, nil, fmt.Errorf("local AT response is too short: %d bytes", len(frame))
		}
		return frame[1], &ATCommandResponse{
			ATCommand:     ATCommand([2]byte{frame[2], frame[3]}),
			CommandStatus: CommandStatus(frame[4]),
			Data:          frame[5:],
		}, nil
	case frameRemoteATCommandResponse:
		if len(frame) < 15 {
			return 0, nil, fmt.Errorf("remote AT response is too short: %d bytes", len(frame))
		}
		return frame[1], &RemoteATCommandResponse{
			Address: (uint64(frame[2]) << 56) | (uint64(frame[3]) << 48) |
				(uint64(frame[4]) << 40) | (uint64(frame[5]) << 32) |
				(uint64(frame[6]) << 24) | (uint64(frame[7]) << 16) |
				(uint64(frame[8]) << 8) | uint64(frame[9]),
			Address16:     (uint16(frame[10]) << 8) | uint16(frame[11]),
			ATCommand:     ATCommand([2]byte{frame[12], frame[13]}),
			CommandStatus: CommandStatus(frame[14]),
			Data:          frame[15:],
		}, nil
	case frameZigBeeExtendedTransmitStatus:
		if len(frame) < 7 {
			return 0, nil, fmt.Errorf("transmit status is too short: %d bytes", len(frame))
		}
		return frame[1], &TransmitStatus{
			DestinationAddress: (uint16(frame[2]) << 8) | uint16(frame[3]),
			RetryCount:         int(frame[4]),
			DeliveryStatus:     DeliveryStatus(frame[5]),
			DiscoveryStatus:    DiscoveryStatus(frame[6]),
		}, nil
	case frameZigBeeReceivePacket:
		if len(frame) < 12 {
			return 0, nil, fmt.Errorf("receive packet is too short: %d bytes", len(frame))
		}
		return 0, &ReceivePacket{
			SourceAddress: (uint64(frame[1]) << 56) | (uint64(frame[2]) << 48) |
				(uint64(frame[3]) << 40) | (uint64(frame[4]) << 32) |
				(uint64(frame[5]) << 24) | (uint64(frame[6]) << 16) |
				(uint64(frame[7]) << 8) | uint64(frame[8]),
			SourceAddress16: (uint16(frame[9]) << 8) | uint16(frame[10]),
			ReceiveOptions:  ReceiveOption(frame[11]),
			Data:            frame[12:],
		}, nil
	case frameRouteRecordIndicator:
		if len(frame) < 13 {
			return 0, nil, fmt.Errorf("route record is too short: %d bytes", len(frame))
		}
		addressCount := int(frame[12])
		if len(frame) < 13+addressCount*2 {
			return 0, nil, fmt.Errorf("route record has %d addresses but only %d address bytes", addressCount, len(frame)-13)
		}
		rri := &RouteRecordIndicator{
			SourceAddress: (uint64(frame[1]) << 56) | (uint64(frame[2]) << 48) |
				(uint64(frame[3]) << 40) | (uint64(frame[4]) << 32) |
				(uint64(frame[5]) << 24) | (uint64(frame[6]) << 16) |
				(uint64(frame[7]) << 8) | uint64(frame[8]),
			SourceAddress16: (uint16(frame[9]) << 8) | uint16(frame[10]),
			ReceiveOptions:  ReceiveOption(frame[11]),
			Addresses:       make([]uint16, addressCount),
		}
		for i := range addressCount {
			offset := 13 + i*2
			rri.Addresses[i] = (uint16(frame[offset]) << 8) | uint16(frame[offset+1])
		}
		return 0, rri, nil
	default:
		return 0, UnknownFrame(frame), nil
	}
}

func decodeUint(b []byte) uint64 {
	var v uint64
	for _, b := range b {
		v = (v << 8) | uint64(b)
	}
	return v
}
