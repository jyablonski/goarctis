package device

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jyablonski/goarctis/pkg/debuglog"
	"github.com/jyablonski/goarctis/pkg/protocol"
	"golang.org/x/sys/unix"
)

const (
	hyperxVendorID  = 0x03F0
	hyperxProductID = 0x098D

	hyperxReportSize   = 31
	hyperxReadTimeout  = 2 * time.Second
	hyperxPollInterval = 5 * time.Second
	// Three rounds of up to hyperxHeaderRetries reads each.
	hyperxPollTimeout = 10 * time.Second

	hyperxCmdHeader0 = 0x21
	hyperxCmdHeader1 = 0xBB
	hyperxSubOnline  = 0x03
	hyperxSubCharge  = 0x0C
	hyperxSubBattery = 0x0B

	// Max times we re-read after a header mismatch (unsolicited input reports,
	// stale responses). Small bound — after this we treat the round as failed
	// and the next tick's drain will clean up.
	hyperxHeaderRetries = 3

	hyperxDeviceID   = "hyperx_cloud_alpha_wireless"
	hyperxDeviceName = "HyperX Cloud Alpha Wireless"
)

var (
	errHyperXReadTimeout     = errors.New("hyperx read timeout")
	errHyperXUnexpectedPoll  = errors.New("hyperx unexpected poll event")
	ErrHyperXNotFound        = errors.New("HyperX Cloud Alpha Wireless not found")
	ErrHyperXNoValidResponse = errors.New("hyperx no valid response")
)

// hidTransport abstracts raw HID read/write so the three-round protocol,
// drain, and header validation are testable without real syscalls.
type hidTransport interface {
	Write(p []byte) (int, error)
	ReadTimeout(p []byte, timeout time.Duration) (int, error)
	Drain() error
	Close() error
}

// realHIDTransport wraps an O_RDWR|O_NONBLOCK hidraw file descriptor.
// We use raw syscalls (not *os.File) because Go's os package can layer in
// its runtime poller in ways that interact surprisingly with non-blocking
// character devices.
type realHIDTransport struct {
	fd int
}

func openRealHIDTransport(path string) (hidTransport, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return &realHIDTransport{fd: fd}, nil
}

func (t *realHIDTransport) Write(p []byte) (int, error) {
	return unix.Write(t.fd, p)
}

func (t *realHIDTransport) ReadTimeout(p []byte, timeout time.Duration) (int, error) {
	fds := []unix.PollFd{{Fd: int32(t.fd), Events: unix.POLLIN}}
	ms := int(timeout / time.Millisecond)
	for {
		n, err := unix.Poll(fds, ms)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("poll: %w", err)
		}
		if n == 0 {
			return 0, errHyperXReadTimeout
		}
		if fds[0].Revents&unix.POLLIN == 0 {
			return 0, fmt.Errorf("%w: revents=0x%x", errHyperXUnexpectedPoll, fds[0].Revents)
		}
		return unix.Read(t.fd, p)
	}
}

func (t *realHIDTransport) Drain() error {
	buf := make([]byte, hyperxReportSize)
	for {
		n, err := unix.Read(t.fd, buf)
		if err == unix.EAGAIN || err == unix.EWOULDBLOCK {
			return nil
		}
		if err != nil {
			return fmt.Errorf("drain: %w", err)
		}
		debuglog.Printf("🎧 HyperX: drained stale report (%d bytes): %s", n, hex.EncodeToString(buf[:n]))
	}
}

func (t *realHIDTransport) Close() error {
	return unix.Close(t.fd)
}

// NewHyperXDevice monitors the HyperX dongle, re-discovering it on each poll
// while it is absent.
func NewHyperXDevice() *PolledDevice {
	return newPolledDevice(hyperxDeviceID, hyperxDeviceName, DeviceTypeHyperXCloudAlpha,
		hyperxPollInterval, hyperxPollTimeout, newHyperXSource(RealFileSystem{}, openRealHIDTransport))
}

type hyperxSource struct {
	fs FileSystem
	tr reopenable[hidTransport]
}

func newHyperXSource(fs FileSystem, transportNew func(path string) (hidTransport, error)) *hyperxSource {
	s := &hyperxSource{fs: fs}
	s.tr = reopenable[hidTransport]{
		presence: presenceLog{name: "🎧 HyperX"},
		open: func() (hidTransport, string, error) {
			match, err := findHyperXDevice(s.fs)
			if err != nil {
				return nil, "", err
			}
			tr, err := transportNew(match.Path)
			if err != nil {
				return nil, "", err
			}
			return tr, fmt.Sprintf("%s (interface %s)", match.Path, match.InterfaceNumber), nil
		},
	}
	return s
}

func findHyperXDevice(fs FileSystem) (hidrawSysfsDevice, error) {
	matches, err := findHIDRawDevices(fs, hyperxVendorID, hyperxProductID)
	if err != nil {
		return hidrawSysfsDevice{}, fmt.Errorf("read hidraw: %w", err)
	}
	if len(matches) == 0 {
		return hidrawSysfsDevice{}, ErrHyperXNotFound
	}
	return matches[0], nil
}

func (s *hyperxSource) Poll(ctx context.Context) protocol.DeviceState {
	tr, ok := s.tr.get()
	if !ok {
		return hyperxDisconnected()
	}

	state, err := s.pollTransport(ctx, tr)
	if err != nil {
		// Timeouts and garbled replies mean the dongle is there but the
		// headset isn't answering; anything else is a transport failure
		// (typically ENODEV after unplug), so reopen on the next poll.
		if errors.Is(err, errHyperXReadTimeout) || errors.Is(err, ErrHyperXNoValidResponse) {
			debuglog.Printf("🎧 HyperX: %v", err)
		} else {
			s.tr.drop(err)
		}
	}
	return state
}

func (s *hyperxSource) Close() error {
	return s.tr.Close()
}

func (s *hyperxSource) pollTransport(ctx context.Context, tr hidTransport) (protocol.DeviceState, error) {
	if err := tr.Drain(); err != nil {
		return hyperxDisconnected(), fmt.Errorf("drain: %w", err)
	}

	resp, err := doHyperXRound(ctx, tr, hyperxSubOnline)
	if err != nil {
		return hyperxDisconnected(), fmt.Errorf("online check: %w", err)
	}
	if resp[3] == 0x01 {
		// Headset powered off / out of range. Dongle present, but treat as
		// not connected so the tray section hides.
		return hyperxDisconnected(), nil
	}

	resp, err = doHyperXRound(ctx, tr, hyperxSubCharge)
	if err != nil {
		return hyperxDisconnected(), fmt.Errorf("charge check: %w", err)
	}
	if resp[3] == 0x01 {
		isCharging := true
		return protocol.DeviceState{IsConnected: true, IsCharging: &isCharging}, nil
	}

	resp, err = doHyperXRound(ctx, tr, hyperxSubBattery)
	if err != nil {
		return hyperxDisconnected(), fmt.Errorf("battery read: %w", err)
	}
	level := int(resp[3])
	isCharging := false
	return protocol.DeviceState{IsConnected: true, Battery: &level, IsCharging: &isCharging}, nil
}

func hyperxDisconnected() protocol.DeviceState {
	return protocol.DeviceState{IsConnected: false}
}

// doHyperXRound writes a request and reads the matching response, retrying on
// header mismatch (unsolicited input reports that arrived between drain
// and read). Returns the first response whose header matches.
func doHyperXRound(ctx context.Context, tr hidTransport, subcmd byte) ([]byte, error) {
	req := make([]byte, hyperxReportSize)
	req[0] = hyperxCmdHeader0
	req[1] = hyperxCmdHeader1
	req[2] = subcmd

	if _, err := tr.Write(req); err != nil {
		return nil, fmt.Errorf("write subcmd 0x%02X: %w", subcmd, err)
	}

	resp := make([]byte, hyperxReportSize)
	for range hyperxHeaderRetries {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := tr.ReadTimeout(resp, readTimeoutFor(ctx, hyperxReadTimeout))
		if err != nil {
			return nil, fmt.Errorf("read subcmd 0x%02X: %w", subcmd, err)
		}
		if n < 4 {
			debuglog.Printf("🎧 HyperX: short response (%d bytes) for 0x%02X, retrying", n, subcmd)
			continue
		}
		if resp[0] == hyperxCmdHeader0 && resp[1] == hyperxCmdHeader1 && resp[2] == subcmd {
			return resp, nil
		}
		debuglog.Printf("🎧 HyperX: header mismatch for 0x%02X (got %02X %02X %02X), retrying",
			subcmd, resp[0], resp[1], resp[2])
	}
	return nil, fmt.Errorf("%w for 0x%02X after %d reads", ErrHyperXNoValidResponse, subcmd, hyperxHeaderRetries)
}

// readTimeoutFor caps a read timeout at the context deadline so a poll never
// outlives its budget.
func readTimeoutFor(ctx context.Context, timeout time.Duration) time.Duration {
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < timeout {
			return max(remaining, 0)
		}
	}
	return timeout
}
