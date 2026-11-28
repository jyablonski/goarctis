package device

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"time"
	"unsafe"

	"github.com/jyablonski/goarctis/pkg/debuglog"
	"github.com/jyablonski/goarctis/pkg/protocol"
	"golang.org/x/sys/unix"
)

// Razer Hammerhead V3 HyperSpeed, talked to directly over the dongle's hidraw
// control interface because OpenRazer does not support it (openrazer#2870).
// The protocol ("rzDevice40") was derived from Razer's public Synapse web
// middleware for product 2657 and github.com/abdooay/hammerhead-control; the
// battery, ANC, and connection reads are confirmed on hardware.
const (
	hammerheadVendorID  = 0x1532
	hammerheadProductID = 0x0A61
	// Only interface 3 carries the control channel; the others are audio and
	// media-key interfaces.
	hammerheadControlInterface = "03"

	hammerheadReportID     = 0x02
	hammerheadReportSize   = 64
	hammerheadMaxPayload   = 53
	hammerheadChecksumByte = 62

	// Header target nibble (byte 2, bits 5-7). Battery and connection queries
	// address the dongle (0); ANC addresses the audio device (3).
	hammerheadTargetDongle = 0
	hammerheadTargetAudio  = 3

	hammerheadStatusPending     = 0
	hammerheadStatusBusy        = 1
	hammerheadStatusOK          = 2
	hammerheadStatusFailed      = 3
	hammerheadStatusTimeout     = 4
	hammerheadStatusUnsupported = 5

	// Synapse waits 100ms after SET_FEATURE, then re-reads every 50ms; the
	// community tool gives up after ~1.5s.
	hammerheadInitialWait = 100 * time.Millisecond
	hammerheadRetryWait   = 50 * time.Millisecond
	hammerheadMaxReads    = 28
	// On hardware, all-zero replies only ever meant the earbuds were docked,
	// asleep, or on Bluetooth (real replies arrive on the first read), so stop
	// after a few in a row instead of spending the full ~1.5s on every poll.
	hammerheadMaxEmptyReads = 4
	hammerheadPollInterval  = 5 * time.Second
	// Three exchanges of up to ~1.5s each, plus slack.
	hammerheadPollTimeout = 8 * time.Second

	hammerheadLinkNone  = 0
	hammerheadLinkLeft  = 1
	hammerheadLinkRight = 2
	hammerheadLinkBoth  = 3

	hammerheadConnTypeEarbuds = 1

	hammerheadANCOff     = 0x00
	hammerheadANCActive  = 0x01
	hammerheadANCAmbient = 0x50

	hammerheadDeviceID   = "razer_hammerhead_v3_hyperspeed"
	hammerheadDeviceName = "Razer Hammerhead V3 HyperSpeed"
)

var (
	ErrHammerheadNotFound = errors.New("razer Hammerhead V3 HyperSpeed not found")
	// The dongle is present but cannot reach the earbuds (asleep, docked, out
	// of range, or switched to Bluetooth).
	ErrHammerheadNoResponse  = errors.New("hammerhead earbuds did not respond")
	ErrHammerheadRejected    = errors.New("hammerhead command rejected")
	ErrHammerheadUnsupported = errors.New("hammerhead command unsupported by firmware")
	errHammerheadMalformed   = errors.New("hammerhead malformed response")
	// Wraps ioctl failures, which mean the hidraw node must be reopened.
	errHammerheadTransport = errors.New("hammerhead transport error")
)

type hammerheadCommand struct {
	name    string
	class   byte
	id      byte
	payload []byte
	target  byte
}

var (
	hammerheadGetConnection = hammerheadCommand{name: "get connection", class: 0x18, id: 0x9A, payload: []byte{0x01}, target: hammerheadTargetDongle}
	hammerheadGetBattery    = hammerheadCommand{name: "get battery", class: 0x07, id: 0x80, target: hammerheadTargetDongle}
	hammerheadGetANC        = hammerheadCommand{name: "get ANC", class: 0x18, id: 0x86, payload: []byte{0x01}, target: hammerheadTargetAudio}
)

// hidFeatureTransport abstracts hidraw feature-report ioctls so framing,
// retries and parsing are testable without hardware.
type hidFeatureTransport interface {
	SetFeature(report []byte) error
	GetFeature(report []byte) (int, error)
	Close() error
}

type realHIDFeatureTransport struct {
	fd int
}

func openRealHIDFeatureTransport(path string) (hidFeatureTransport, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &realHIDFeatureTransport{fd: fd}, nil
}

// hidiocFeature builds _IOC(_IOC_WRITE|_IOC_READ, 'H', nr, size), i.e.
// HIDIOCSFEATURE (nr 0x06) / HIDIOCGFEATURE (nr 0x07). Linux includes the
// report ID as byte 0 of the buffer in both directions.
func hidiocFeature(nr uintptr, size int) uintptr {
	return (3 << 30) | (uintptr(size) << 16) | ('H' << 8) | nr
}

// Feature ioctls are USB control transfers, which the kernel bounds with its
// own control-message timeout, so they cannot block indefinitely.
func (t *realHIDFeatureTransport) ioctl(nr uintptr, buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, fmt.Errorf("hidraw feature ioctl: empty buffer")
	}
	for {
		n, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(t.fd), hidiocFeature(nr, len(buf)), uintptr(unsafe.Pointer(&buf[0])))
		if errno == unix.EINTR {
			continue
		}
		if errno != 0 {
			return 0, errno
		}
		return int(n), nil
	}
}

func (t *realHIDFeatureTransport) SetFeature(report []byte) error {
	n, err := t.ioctl(0x06, report)
	if err != nil {
		return fmt.Errorf("HIDIOCSFEATURE: %w", err)
	}
	if n != len(report) {
		return fmt.Errorf("HIDIOCSFEATURE: short write %d of %d bytes", n, len(report))
	}
	return nil
}

func (t *realHIDFeatureTransport) GetFeature(report []byte) (int, error) {
	n, err := t.ioctl(0x07, report)
	if err != nil {
		return 0, fmt.Errorf("HIDIOCGFEATURE: %w", err)
	}
	return n, nil
}

func (t *realHIDFeatureTransport) Close() error {
	return unix.Close(t.fd)
}

// NewHammerheadDevice monitors the Hammerhead dongle, re-discovering it on each
// poll while it is absent.
func NewHammerheadDevice() *PolledDevice {
	return newPolledDevice(hammerheadDeviceID, hammerheadDeviceName, DeviceTypeRazerHammerhead,
		hammerheadPollInterval, hammerheadPollTimeout, newHammerheadSource(RealFileSystem{}, openRealHIDFeatureTransport))
}

type hammerheadSource struct {
	fs FileSystem
	tr reopenable[hidFeatureTransport]

	initialWait time.Duration
	retryWait   time.Duration
	counter     byte
}

func newHammerheadSource(fs FileSystem, transportNew func(path string) (hidFeatureTransport, error)) *hammerheadSource {
	s := &hammerheadSource{
		fs:          fs,
		initialWait: hammerheadInitialWait,
		retryWait:   hammerheadRetryWait,
	}
	s.tr = reopenable[hidFeatureTransport]{
		presence: presenceLog{name: "🎧 Hammerhead"},
		open: func() (hidFeatureTransport, string, error) {
			path, err := FindHammerheadControlPath(s.fs)
			if err != nil {
				return nil, "", err
			}
			tr, err := transportNew(path)
			if err != nil {
				return nil, "", err
			}
			return tr, "control interface at " + path, nil
		},
	}
	return s
}

// FindHammerheadControlPath returns the hidraw node for the dongle's control
// interface.
func FindHammerheadControlPath(fs FileSystem) (string, error) {
	matches, err := findHIDRawDevices(fs, hammerheadVendorID, hammerheadProductID)
	if err != nil {
		return "", fmt.Errorf("read hidraw: %w", err)
	}
	for _, match := range matches {
		if match.InterfaceNumber == hammerheadControlInterface {
			return match.Path, nil
		}
	}
	return "", ErrHammerheadNotFound
}

func (s *hammerheadSource) Poll(ctx context.Context) protocol.DeviceState {
	tr, ok := s.tr.get()
	if !ok {
		return protocol.DeviceState{}
	}
	return s.pollTransport(ctx, tr)
}

func (s *hammerheadSource) Close() error {
	return s.tr.Close()
}

// handleError logs an exchange error at the right level and drops the
// transport on ioctl failures.
func (s *hammerheadSource) handleError(ctx context.Context, op string, err error) {
	switch {
	case ctx.Err() != nil:
	case errors.Is(err, errHammerheadTransport):
		s.tr.drop(err)
	case errors.Is(err, ErrHammerheadNoResponse):
		// Normal while the earbuds are asleep or docked; don't flood the journal.
		debuglog.Printf("🎧 Hammerhead: %s: %v", op, err)
	default:
		log.Printf("🎧 Hammerhead: %s failed: %v", op, err)
	}
}

func (s *hammerheadSource) pollTransport(ctx context.Context, tr hidFeatureTransport) protocol.DeviceState {
	link, err := s.readConnection(ctx, tr)
	if err != nil {
		s.handleError(ctx, "connection check", err)
		return protocol.DeviceState{}
	}
	if link == hammerheadLinkNone {
		// Dongle present but no earbud on the HyperSpeed link (powered off,
		// docked, or switched to Bluetooth). Treated as disconnected, like HyperX.
		return protocol.DeviceState{}
	}

	state := protocol.DeviceState{IsConnected: true}

	left, right, err := s.readBattery(ctx, tr)
	if err != nil {
		s.handleError(ctx, "battery read", err)
		if !s.tr.isOpen {
			return protocol.DeviceState{}
		}
	} else {
		// An earbud that isn't on the link can't report a fresh level.
		if link == hammerheadLinkLeft || link == hammerheadLinkBoth {
			state.LeftBattery = left
		}
		if link == hammerheadLinkRight || link == hammerheadLinkBoth {
			state.RightBattery = right
		}
	}

	anc, err := s.readANC(ctx, tr)
	if err != nil {
		s.handleError(ctx, "ANC read", err)
		if !s.tr.isOpen {
			return protocol.DeviceState{}
		}
	} else {
		state.ANCMode = &anc
	}

	return state
}

func (s *hammerheadSource) readConnection(ctx context.Context, tr hidFeatureTransport) (byte, error) {
	data, err := s.exchange(ctx, tr, hammerheadGetConnection)
	if err != nil {
		return 0, err
	}
	return parseHammerheadConnection(data)
}

func (s *hammerheadSource) readBattery(ctx context.Context, tr hidFeatureTransport) (*int, *int, error) {
	data, err := s.exchange(ctx, tr, hammerheadGetBattery)
	if err != nil {
		return nil, nil, err
	}
	return parseHammerheadBattery(data)
}

func (s *hammerheadSource) readANC(ctx context.Context, tr hidFeatureTransport) (protocol.ANCMode, error) {
	data, err := s.exchange(ctx, tr, hammerheadGetANC)
	if err != nil {
		return 0, err
	}
	return parseHammerheadANC(data)
}

// exchange sends one command and polls GET_FEATURE until a reply matching its
// transaction, class and ID arrives.
func (s *hammerheadSource) exchange(ctx context.Context, tr hidFeatureTransport, cmd hammerheadCommand) ([]byte, error) {
	s.counter = s.counter%31 + 1
	req, err := buildHammerheadReport(cmd, s.counter)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", cmd.name, err)
	}
	debuglog.Printf("🎧 Hammerhead: %s -> %s", cmd.name, hex.EncodeToString(req))
	if err := tr.SetFeature(req); err != nil {
		return nil, fmt.Errorf("%s: %w: %w", cmd.name, errHammerheadTransport, err)
	}
	if !sleepCtx(ctx, s.initialWait) {
		return nil, fmt.Errorf("%s: %w", cmd.name, ctx.Err())
	}

	empty := 0
	for range hammerheadMaxReads {
		resp := make([]byte, hammerheadReportSize)
		resp[0] = hammerheadReportID
		n, err := tr.GetFeature(resp)
		if err != nil {
			return nil, fmt.Errorf("%s: %w: %w", cmd.name, errHammerheadTransport, err)
		}
		if n == 0 || isAllZero(resp[:n]) {
			empty++
			if empty >= hammerheadMaxEmptyReads {
				return nil, fmt.Errorf("%s: %w (%d empty reads)", cmd.name, ErrHammerheadNoResponse, empty)
			}
		} else {
			empty = 0
			debuglog.Printf("🎧 Hammerhead: %s <- %s", cmd.name, hex.EncodeToString(resp[:n]))
			data, err := parseHammerheadResponse(resp[:n], req)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", cmd.name, err)
			}
			if data != nil {
				return data, nil
			}
		}
		if !sleepCtx(ctx, s.retryWait) {
			return nil, fmt.Errorf("%s: %w", cmd.name, ctx.Err())
		}
	}
	return nil, fmt.Errorf("%s: %w after %d reads", cmd.name, ErrHammerheadNoResponse, hammerheadMaxReads)
}

// Frame layout (64 bytes including report ID):
//
//	[0] report ID 0x02   [1] status (0 in requests)
//	[2] target<<5 | transaction (1-31)   [3-4] zero
//	[5-6] payload length, big endian   [7] class   [8] command ID
//	[9..61] payload   [62] XOR of bytes 3..61   [63] zero
func buildHammerheadReport(cmd hammerheadCommand, transaction byte) ([]byte, error) {
	if transaction < 1 || transaction > 31 {
		return nil, fmt.Errorf("invalid transaction counter %d", transaction)
	}
	if cmd.target > 7 {
		return nil, fmt.Errorf("invalid target %d", cmd.target)
	}
	if len(cmd.payload) > hammerheadMaxPayload {
		return nil, fmt.Errorf("payload of %d bytes exceeds %d", len(cmd.payload), hammerheadMaxPayload)
	}
	report := make([]byte, hammerheadReportSize)
	report[0] = hammerheadReportID
	report[2] = cmd.target<<5 | transaction
	report[5] = byte(len(cmd.payload) >> 8)
	report[6] = byte(len(cmd.payload))
	report[7] = cmd.class
	report[8] = cmd.id
	copy(report[9:], cmd.payload)
	report[hammerheadChecksumByte] = hammerheadChecksum(report)
	return report, nil
}

func hammerheadChecksum(report []byte) byte {
	var sum byte
	for _, b := range report[3:hammerheadChecksumByte] {
		sum ^= b
	}
	return sum
}

// parseHammerheadResponse returns the payload of a successful reply to req.
// A nil payload with nil error means "not ready yet, read again".
func parseHammerheadResponse(resp, req []byte) ([]byte, error) {
	if len(resp) != hammerheadReportSize {
		return nil, fmt.Errorf("%w: length %d, want %d", errHammerheadMalformed, len(resp), hammerheadReportSize)
	}
	// The dongle answers with an all-zero buffer when the wireless control
	// link to the earbuds is down.
	if isAllZero(resp) {
		return nil, nil
	}
	if resp[0] != hammerheadReportID {
		return nil, fmt.Errorf("%w: report ID 0x%02X", errHammerheadMalformed, resp[0])
	}
	// Stale reply to an earlier transaction; keep reading.
	if resp[2] != req[2] || resp[7] != req[7] || resp[8] != req[8] {
		return nil, nil
	}
	if resp[hammerheadChecksumByte] != hammerheadChecksum(resp) {
		return nil, fmt.Errorf("%w: checksum 0x%02X, want 0x%02X", errHammerheadMalformed, resp[hammerheadChecksumByte], hammerheadChecksum(resp))
	}
	size := int(resp[5])<<8 | int(resp[6])
	if size > hammerheadMaxPayload {
		return nil, fmt.Errorf("%w: payload length %d", errHammerheadMalformed, size)
	}

	switch resp[1] {
	case hammerheadStatusPending, hammerheadStatusBusy:
		return nil, nil
	case hammerheadStatusOK:
		data := make([]byte, size)
		copy(data, resp[9:9+size])
		return data, nil
	case hammerheadStatusTimeout:
		return nil, ErrHammerheadNoResponse
	case hammerheadStatusFailed:
		return nil, ErrHammerheadRejected
	case hammerheadStatusUnsupported:
		return nil, ErrHammerheadUnsupported
	default:
		return nil, fmt.Errorf("%w: status %d", errHammerheadMalformed, resp[1])
	}
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// Payload: [connection type, HyperSpeed link, Bluetooth link]. Link values:
// 0 none, 1 left only, 2 right only, 3 both. Returns the HyperSpeed link.
func parseHammerheadConnection(data []byte) (byte, error) {
	if len(data) != 3 {
		return 0, fmt.Errorf("%w: connection payload length %d, want 3", errHammerheadMalformed, len(data))
	}
	if data[0] != hammerheadConnTypeEarbuds {
		return 0, fmt.Errorf("%w: connection type %d", errHammerheadMalformed, data[0])
	}
	if data[1] > hammerheadLinkBoth || data[2] > hammerheadLinkBoth {
		return 0, fmt.Errorf("%w: link status %d/%d", errHammerheadMalformed, data[1], data[2])
	}
	return data[1], nil
}

// Payload: [left %, right %]. Out-of-range sides come back nil. Zero is also
// treated as unknown: Synapse re-queries when it reads 0%, which suggests the
// firmware reports 0 before it has measured.
func parseHammerheadBattery(data []byte) (*int, *int, error) {
	if len(data) < 2 {
		return nil, nil, fmt.Errorf("%w: battery payload length %d, want >= 2", errHammerheadMalformed, len(data))
	}
	return hammerheadBatteryLevel(data[0]), hammerheadBatteryLevel(data[1]), nil
}

func hammerheadBatteryLevel(b byte) *int {
	if b == 0 || b > 100 {
		return nil
	}
	level := int(b)
	return &level
}

// Payload: [profile (1), state, level 0-10]. Razer's "ambient" maps to
// transparency.
func parseHammerheadANC(data []byte) (protocol.ANCMode, error) {
	if len(data) != 3 || data[0] != 0x01 {
		return 0, fmt.Errorf("%w: ANC payload %s", errHammerheadMalformed, hex.EncodeToString(data))
	}
	switch data[1] {
	case hammerheadANCOff:
		return protocol.ANCOff, nil
	case hammerheadANCActive:
		return protocol.ANCActive, nil
	case hammerheadANCAmbient:
		return protocol.ANCTransparency, nil
	default:
		return 0, fmt.Errorf("%w: ANC state 0x%02X", errHammerheadMalformed, data[1])
	}
}
