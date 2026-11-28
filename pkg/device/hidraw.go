package device

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"sync"
	"time"

	"github.com/jyablonski/goarctis/pkg/debuglog"
	"github.com/jyablonski/goarctis/pkg/protocol"
	"golang.org/x/sys/unix"
)

const (
	VendorID  = 0x1038
	ProductID = 0x230a

	// CaseProductID is the charging case, a separate USB device that only
	// enumerates while it is plugged into USB. Its FFC0 control interface
	// (interface 00) answers a 0xB7 query with the case battery in byte 3.
	CaseProductID        = 0x230c
	caseControlInterface = "00"

	// statusQueryCommand is written as a 64-byte OUTPUT report on the FFC0
	// control interface (interface 03). The dongle replies with a 0xB0 INPUT
	// report containing battery and wear state, which the read goroutine parses.
	// The device uses unnumbered reports, so byte 0 is the report number (0) and
	// the command goes in byte 1.
	statusQueryCommand = 0xB0

	// caseBatteryCommand queries the charging case; byte 3 of the reply is the
	// case battery percentage.
	caseBatteryCommand = 0xB7

	gameBudsPollInterval = 5 * time.Second
	gameBudsPollTimeout  = 5 * time.Second

	// The device occasionally NAKs a write (ETIMEDOUT/EAGAIN), so retry.
	gameBudsWriteAttempts   = 5
	gameBudsWriteRetryWait  = 150 * time.Millisecond
	gameBudsCaseReadTimeout = time.Second
	// Bounds Close if a blocking Read on a non-pollable node ignores Close.
	gameBudsReaderExitTimeout = 2 * time.Second

	gameBudsDeviceID   = "steelseries_gamebuds"
	gameBudsDeviceName = "SteelSeries Arctis GameBuds"
)

var (
	ErrNoGameBudsHIDRawDevices = errors.New("no GameBuds hidraw devices found")
	ErrNoHIDRawDevicesOpened   = errors.New("could not open any hidraw devices")
	ErrHIDWriteFailed          = errors.New("hidraw write failed")
)

type FileSystem interface {
	ReadDir(dirname string) ([]os.FileInfo, error)
	ReadFile(filename string) ([]byte, error)
	OpenFile(name string, flag int, perm os.FileMode) (io.ReadCloser, error)
}

type RealFileSystem struct{}

func (fs RealFileSystem) ReadDir(dirname string) ([]os.FileInfo, error) {
	entries, err := os.ReadDir(dirname)
	if err != nil {
		return nil, err
	}

	infos := make([]os.FileInfo, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			return nil, err
		}
		infos = append(infos, info)
	}
	return infos, nil
}

func (fs RealFileSystem) ReadFile(filename string) ([]byte, error) {
	return os.ReadFile(filename)
}

func (fs RealFileSystem) OpenFile(name string, flag int, perm os.FileMode) (io.ReadCloser, error) {
	return os.OpenFile(name, flag, perm)
}

// hidrawFile is the writable view of an opened hidraw node (*os.File in
// production). Read deadlines work because hidraw supports poll, so Go
// registers the fd with its runtime poller.
type hidrawFile interface {
	io.ReadWriteCloser
	SetReadDeadline(t time.Time) error
}

type gameBudsInterface struct {
	file   io.ReadCloser
	writer hidrawFile // nil when only read-only access was possible
	path   string
}

// gameBudsSession is one open set of dongle interfaces plus the read
// goroutines draining them. It is replaced wholesale on unplug/replug, with a
// fresh protocol handler so no stale earbud state survives a reconnect.
type gameBudsSession struct {
	interfaces []gameBudsInterface
	handler    *protocol.Handler
	wg         sync.WaitGroup

	lostOnce sync.Once
	lost     chan struct{}
	lostErr  error
}

func (s *gameBudsSession) markLost(err error) {
	s.lostOnce.Do(func() {
		s.lostErr = err
		close(s.lost)
	})
}

func (s *gameBudsSession) lostError() error {
	select {
	case <-s.lost:
		return s.lostErr
	default:
		return nil
	}
}

// control returns the first writable interface (the FFC0 control channel on
// interface 03), where status queries are written and replies are read.
func (s *gameBudsSession) control() *gameBudsInterface {
	for i := range s.interfaces {
		if s.interfaces[i].writer != nil {
			return &s.interfaces[i]
		}
	}
	return nil
}

func (s *gameBudsSession) readLoop(iface gameBudsInterface) {
	defer s.wg.Done()
	buf := make([]byte, 64)
	for {
		// GameBuds input reports are event-driven (ANC change, earbud
		// removal) plus replies to our 0xB0 query, so this mostly blocks.
		n, err := iface.file.Read(buf)
		if err != nil {
			if !errors.Is(err, os.ErrClosed) {
				s.markLost(fmt.Errorf("read %s: %w", iface.path, err))
			}
			return
		}
		if n == 0 {
			continue
		}
		data := make([]byte, n)
		copy(data, buf[:n])
		debuglog.Printf("🎧 GameBuds: report from %s: %x", iface.path, data)
		if err := s.handler.ParseReport(data); err != nil {
			log.Printf("🎧 GameBuds: failed to parse HID report: %v", err)
		}
	}
}

// close closes every interface (unblocking the read goroutines) and waits for
// them to exit so no stale reader publishes after a new session starts.
func (s *gameBudsSession) close() error {
	var errs []error
	for _, iface := range s.interfaces {
		if err := iface.file.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close %s: %w", iface.path, err))
		}
	}

	exited := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(exited)
	}()
	select {
	case <-exited:
	case <-time.After(gameBudsReaderExitTimeout):
		log.Printf("🎧 GameBuds: read goroutines did not exit after close")
	}
	return errors.Join(errs...)
}

// NewGameBudsDevice monitors the SteelSeries Arctis GameBuds dongle and, when
// plugged into USB, its charging case. Both are re-discovered while absent.
func NewGameBudsDevice() *PolledDevice {
	return newPolledDevice(gameBudsDeviceID, gameBudsDeviceName, DeviceTypeSteelSeriesGameBuds,
		gameBudsPollInterval, gameBudsPollTimeout, newGameBudsSource(RealFileSystem{}))
}

type gameBudsSource struct {
	fs     FileSystem
	notify func()

	// session is replaced only by the poll goroutine, but read by Current
	// from read goroutines, so swaps go through sessionMu.
	sessionMu sync.Mutex
	session   *gameBudsSession

	caseFile hidrawFile
	casePath string
	// Set if the case node can't take read deadlines; an unbounded read is
	// not allowed, so case polling is turned off for the process lifetime.
	caseDisabled bool

	presence     presenceLog
	casePresence presenceLog

	writeRetryWait  time.Duration
	caseReadTimeout time.Duration
}

func newGameBudsSource(fs FileSystem) *gameBudsSource {
	return &gameBudsSource{
		fs:              fs,
		presence:        presenceLog{name: "🎧 GameBuds"},
		casePresence:    presenceLog{name: "🎧 GameBuds case"},
		writeRetryWait:  gameBudsWriteRetryWait,
		caseReadTimeout: gameBudsCaseReadTimeout,
	}
}

func (g *gameBudsSource) setNotifier(notify func()) {
	g.notify = notify
}

// Current is the latest earbud state, or disconnected with no open session.
func (g *gameBudsSource) Current() protocol.DeviceState {
	g.sessionMu.Lock()
	session := g.session
	g.sessionMu.Unlock()
	if session == nil {
		return protocol.DeviceState{}
	}
	return session.handler.GetState()
}

func (g *gameBudsSource) setSession(session *gameBudsSession) {
	g.sessionMu.Lock()
	g.session = session
	g.sessionMu.Unlock()
}

func (g *gameBudsSource) Poll(ctx context.Context) protocol.DeviceState {
	if g.session != nil {
		if err := g.session.lostError(); err != nil {
			if closeErr := g.closeSession(); closeErr != nil {
				debuglog.Printf("🎧 GameBuds: close lost session: %v", closeErr)
			}
			g.presence.missing(err)
		}
	}
	if g.session == nil {
		session, err := g.openSession()
		if err != nil {
			g.presence.missing(err)
			if closeErr := g.closeCase(); closeErr != nil {
				debuglog.Printf("🎧 GameBuds: close case: %v", closeErr)
			}
			return protocol.DeviceState{}
		}
		g.setSession(session)
		g.presence.found(fmt.Sprintf("%d HID interface(s)", len(session.interfaces)))
	}

	if ctrl := g.session.control(); ctrl != nil {
		if err := writeWithRetry(ctx, ctrl.writer, gameBudsCommand(statusQueryCommand), g.writeRetryWait); err != nil {
			if isDeviceGone(err) {
				g.session.markLost(err)
			} else if ctx.Err() == nil {
				log.Printf("🎧 GameBuds: %v", err)
			}
		}
	} else {
		debuglog.Printf("🎧 GameBuds: no writable interface; relying on unsolicited reports")
	}

	g.pollCase(ctx)
	return g.session.handler.GetState()
}

func (g *gameBudsSource) Close() error {
	var errs []error
	if err := g.closeSession(); err != nil {
		errs = append(errs, err)
	}
	if err := g.closeCase(); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (g *gameBudsSource) closeSession() error {
	if g.session == nil {
		return nil
	}
	session := g.session
	g.setSession(nil)
	return session.close()
}

func (g *gameBudsSource) openSession() (*gameBudsSession, error) {
	matches, err := findHIDRawDevices(g.fs, VendorID, ProductID)
	if err != nil {
		return nil, fmt.Errorf("read hidraw devices: %w", err)
	}
	if len(matches) == 0 {
		return nil, ErrNoGameBudsHIDRawDevices
	}

	session := &gameBudsSession{handler: protocol.NewHandler(), lost: make(chan struct{})}
	session.handler.SetOnChange(func(protocol.DeviceState) {
		if g.notify != nil {
			g.notify()
		}
	})

	for _, match := range matches {
		// Some systems (e.g. Arch) only deliver certain reports when the node
		// is opened read-write, so prefer that and fall back to read-only.
		f, err := g.fs.OpenFile(match.Path, os.O_RDWR, 0)
		if err != nil {
			debuglog.Printf("🎧 GameBuds: open %s read-write failed, trying read-only: %v", match.Path, err)
			f, err = g.fs.OpenFile(match.Path, os.O_RDONLY, 0)
			if err != nil {
				log.Printf("🎧 GameBuds: could not open %s: %v", match.Path, err)
				continue
			}
		}
		writer, _ := f.(hidrawFile)
		session.interfaces = append(session.interfaces, gameBudsInterface{file: f, writer: writer, path: match.Path})
		debuglog.Printf("🎧 GameBuds: opened %s (interface %s, writable=%v)", match.Path, match.InterfaceNumber, writer != nil)
	}
	if len(session.interfaces) == 0 {
		return nil, ErrNoHIDRawDevicesOpened
	}

	for _, iface := range session.interfaces {
		session.wg.Add(1)
		go session.readLoop(iface)
	}
	return session, nil
}

// pollCase queries the charging case when it is plugged into USB. Unlike the
// dongle, the case answers synchronously on the same interface and emits no
// unsolicited reports, so the reply is read here with a deadline.
func (g *gameBudsSource) pollCase(ctx context.Context) {
	if g.caseDisabled || (g.caseFile == nil && !g.openCase()) {
		return
	}

	if err := writeWithRetry(ctx, g.caseFile, gameBudsCommand(caseBatteryCommand), g.writeRetryWait); err != nil {
		g.handleCaseError(fmt.Errorf("case battery query: %w", err))
		return
	}

	if err := g.caseFile.SetReadDeadline(time.Now().Add(g.caseReadTimeout)); err != nil {
		if errors.Is(err, os.ErrNoDeadline) {
			log.Printf("🎧 GameBuds: %s does not support read deadlines; case battery disabled", g.casePath)
			g.caseDisabled = true
			_ = g.closeCase()
			return
		}
		g.handleCaseError(fmt.Errorf("set case read deadline: %w", err))
		return
	}
	reply := make([]byte, 64)
	n, err := g.caseFile.Read(reply)
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			debuglog.Printf("🎧 GameBuds: case battery reply timed out")
			return
		}
		g.handleCaseError(fmt.Errorf("case battery read: %w", err))
		return
	}

	// Reply is b7 00 00 <battery> ...
	if n >= 4 && reply[0] == caseBatteryCommand {
		g.session.handler.SetDockBattery(int(reply[3]))
	}
}

func (g *gameBudsSource) openCase() bool {
	matches, err := findHIDRawDevices(g.fs, VendorID, CaseProductID)
	if err != nil {
		debuglog.Printf("🎧 GameBuds: case lookup failed: %v", err)
		return false
	}
	for _, match := range matches {
		if match.InterfaceNumber != caseControlInterface {
			continue
		}
		f, err := g.fs.OpenFile(match.Path, os.O_RDWR, 0)
		if err != nil {
			g.casePresence.missing(err)
			return false
		}
		file, ok := f.(hidrawFile)
		if !ok {
			_ = f.Close()
			g.casePresence.missing(fmt.Errorf("%s is not writable", match.Path))
			return false
		}
		g.caseFile, g.casePath = file, match.Path
		g.casePresence.found("control interface at " + match.Path)
		return true
	}
	return false
}

// handleCaseError drops the case on unplug-class errors and clears its
// battery so the tray doesn't keep showing a stale reading.
func (g *gameBudsSource) handleCaseError(err error) {
	if !isDeviceGone(err) {
		log.Printf("🎧 GameBuds: %v", err)
		return
	}
	g.casePresence.missing(err)
	_ = g.closeCase()
	if g.session != nil {
		g.session.handler.ClearDockBattery()
	}
}

func (g *gameBudsSource) closeCase() error {
	if g.caseFile == nil {
		return nil
	}
	err := g.caseFile.Close()
	g.caseFile, g.casePath = nil, ""
	return err
}

func gameBudsCommand(cmd byte) []byte {
	buf := make([]byte, 64)
	buf[0] = 0x00 // report number (device uses unnumbered reports)
	buf[1] = cmd
	return buf
}

func writeWithRetry(ctx context.Context, w io.Writer, buf []byte, retryWait time.Duration) error {
	var lastErr error
	for attempt := range gameBudsWriteAttempts {
		_, err := w.Write(buf)
		if err == nil {
			return nil
		}
		lastErr = err
		if isDeviceGone(err) {
			break
		}
		if attempt < gameBudsWriteAttempts-1 && !sleepCtx(ctx, retryWait) {
			return ctx.Err()
		}
	}
	return fmt.Errorf("%w (command 0x%02X): %w", ErrHIDWriteFailed, buf[1], lastErr)
}

// isDeviceGone reports errors meaning the hidraw node vanished (unplug) or was
// closed underneath us, so it must be reopened rather than retried.
func isDeviceGone(err error) bool {
	return errors.Is(err, unix.ENODEV) || errors.Is(err, unix.EIO) || errors.Is(err, unix.ENOENT) ||
		errors.Is(err, unix.EBADF) || errors.Is(err, os.ErrClosed) || errors.Is(err, io.EOF)
}
