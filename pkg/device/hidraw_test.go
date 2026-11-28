package device

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jyablonski/goarctis/pkg/protocol"
	"golang.org/x/sys/unix"
)

type MockFileInfo struct {
	name string
}

func (m MockFileInfo) Name() string       { return m.name }
func (m MockFileInfo) Size() int64        { return 0 }
func (m MockFileInfo) Mode() os.FileMode  { return 0 }
func (m MockFileInfo) ModTime() time.Time { return time.Time{} }
func (m MockFileInfo) IsDir() bool        { return false }
func (m MockFileInfo) Sys() interface{}   { return nil }

type MockFileSystem struct {
	files       map[string][]byte
	dirContents map[string][]os.FileInfo
	openError   error
}

func (m *MockFileSystem) ReadDir(dirname string) ([]os.FileInfo, error) {
	if contents, ok := m.dirContents[dirname]; ok {
		return contents, nil
	}
	return nil, fmt.Errorf("directory not found")
}

func (m *MockFileSystem) ReadFile(filename string) ([]byte, error) {
	if data, ok := m.files[filename]; ok {
		return data, nil
	}
	return nil, fmt.Errorf("file not found")
}

func (m *MockFileSystem) OpenFile(name string, flag int, perm os.FileMode) (io.ReadCloser, error) {
	if m.openError != nil {
		return nil, m.openError
	}
	if data, ok := m.files[name]; ok {
		return io.NopCloser(bytes.NewReader(data)), nil
	}
	return nil, fmt.Errorf("file not found")
}

// fakeHIDRawNode behaves like an opened hidraw node: Read blocks until a
// report is queued, the node is unplugged, or it is closed.
type fakeHIDRawNode struct {
	mu      sync.Mutex
	writes  [][]byte
	reports chan []byte
	readErr chan error
	closed  chan struct{}
	once    sync.Once
	// onWrite lets a test answer a command (e.g. queue the 0xB0 reply).
	onWrite     func(n *fakeHIDRawNode, p []byte)
	writeErr    error
	deadline    time.Time
	deadlineErr error
}

func newFakeHIDRawNode() *fakeHIDRawNode {
	return &fakeHIDRawNode{
		reports: make(chan []byte, 8),
		readErr: make(chan error, 1),
		closed:  make(chan struct{}),
	}
}

func (n *fakeHIDRawNode) Read(p []byte) (int, error) {
	n.mu.Lock()
	deadline := n.deadline
	n.mu.Unlock()
	var timeout <-chan time.Time
	if !deadline.IsZero() {
		timeout = time.After(time.Until(deadline))
	}
	select {
	case r := <-n.reports:
		return copy(p, r), nil
	case err := <-n.readErr:
		return 0, err
	case <-n.closed:
		return 0, os.ErrClosed
	case <-timeout:
		return 0, os.ErrDeadlineExceeded
	}
}

func (n *fakeHIDRawNode) Write(p []byte) (int, error) {
	n.mu.Lock()
	if n.writeErr != nil {
		err := n.writeErr
		n.mu.Unlock()
		return 0, err
	}
	n.writes = append(n.writes, append([]byte(nil), p...))
	onWrite := n.onWrite
	n.mu.Unlock()
	if onWrite != nil {
		onWrite(n, p)
	}
	return len(p), nil
}

func (n *fakeHIDRawNode) SetReadDeadline(t time.Time) error {
	n.mu.Lock()
	if n.deadlineErr != nil {
		defer n.mu.Unlock()
		return n.deadlineErr
	}
	n.deadline = t
	n.mu.Unlock()
	return nil
}

func (n *fakeHIDRawNode) Close() error {
	n.once.Do(func() { close(n.closed) })
	return nil
}

func (n *fakeHIDRawNode) isClosed() bool {
	select {
	case <-n.closed:
		return true
	default:
		return false
	}
}

func (n *fakeHIDRawNode) writeCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.writes)
}

// gameBudsTestFS serves sysfs from MockFileSystem and hands out fake nodes.
type gameBudsTestFS struct {
	*MockFileSystem
	mu        sync.Mutex
	nodes     map[string]func() io.ReadCloser
	rdwrError map[string]error
}

func (f *gameBudsTestFS) OpenFile(name string, flag int, _ os.FileMode) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if flag&os.O_RDWR != 0 {
		if err := f.rdwrError[name]; err != nil {
			return nil, err
		}
	}
	if newNode, ok := f.nodes[name]; ok {
		return newNode(), nil
	}
	return nil, fmt.Errorf("open %s: %w", name, os.ErrNotExist)
}

const (
	testDongleUevent = "HID_ID=0003:00001038:0000230A\n"
	testCaseUevent   = "HID_ID=0003:00001038:0000230C\n"
)

func newGameBudsTestFS() *gameBudsTestFS {
	return &gameBudsTestFS{
		MockFileSystem: &MockFileSystem{
			dirContents: map[string][]os.FileInfo{"/sys/class/hidraw": {}},
			files:       map[string][]byte{},
		},
		nodes:     map[string]func() io.ReadCloser{},
		rdwrError: map[string]error{},
	}
}

func (f *gameBudsTestFS) plug(hidraw, uevent, iface string, newNode func() io.ReadCloser) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dirContents["/sys/class/hidraw"] = append(f.dirContents["/sys/class/hidraw"], MockFileInfo{name: hidraw})
	f.files["/sys/class/hidraw/"+hidraw+"/device/uevent"] = []byte(uevent)
	f.files["/sys/class/hidraw/"+hidraw+"/device/../bInterfaceNumber"] = []byte(iface + "\n")
	f.nodes["/dev/"+hidraw] = newNode
}

func (f *gameBudsTestFS) unplugAll() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dirContents["/sys/class/hidraw"] = nil
	f.nodes = map[string]func() io.ReadCloser{}
}

// statusReply builds a 0xB0 report: both worn, given batteries, ANC active.
func statusReply(left, right byte) []byte {
	r := make([]byte, 64)
	r[0] = protocol.ReportStatus
	r[3], r[4] = byte(protocol.StatusWorn), byte(protocol.StatusWorn)
	r[5], r[6] = left, right
	r[9] = byte(protocol.ANCActive)
	return r
}

func answerStatus(left, right byte) func(*fakeHIDRawNode, []byte) {
	return func(n *fakeHIDRawNode, p []byte) {
		if p[1] == statusQueryCommand {
			n.reports <- statusReply(left, right)
		}
	}
}

func closeGameBuds(t *testing.T, s *gameBudsSource) {
	t.Helper()
	if err := s.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

type publishRecorder struct {
	ch chan protocol.DeviceState
}

func newGameBudsHarness(fs FileSystem) (*gameBudsSource, *publishRecorder) {
	rec := &publishRecorder{ch: make(chan protocol.DeviceState, 32)}
	s := newGameBudsSource(fs)
	s.writeRetryWait = 0
	s.caseReadTimeout = 50 * time.Millisecond
	s.setNotifier(func() { rec.ch <- s.Current() })
	return s, rec
}

func (r *publishRecorder) waitFor(t *testing.T, match func(protocol.DeviceState) bool) protocol.DeviceState {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case st := <-r.ch:
			if match(st) {
				return st
			}
		case <-deadline:
			t.Fatal("timed out waiting for published state")
		}
	}
}

func hasBatteries(left, right int) func(protocol.DeviceState) bool {
	return func(s protocol.DeviceState) bool {
		return s.LeftBattery != nil && *s.LeftBattery == left && s.RightBattery != nil && *s.RightBattery == right
	}
}

func TestGameBuds_PollQueriesStatusAndPublishesReply(t *testing.T) {
	fs := newGameBudsTestFS()
	node := newFakeHIDRawNode()
	node.onWrite = answerStatus(80, 70)
	fs.plug("hidraw4", testDongleUevent, "03", func() io.ReadCloser { return node })

	s, rec := newGameBudsHarness(fs)
	defer closeGameBuds(t, s)

	if state := s.Poll(context.Background()); !state.IsConnected {
		t.Fatal("expected dongle session to report connected")
	}
	if node.writeCount() != 1 || node.writes[0][1] != statusQueryCommand {
		t.Fatalf("writes = %x, want one 0xB0 status query", node.writes)
	}
	st := rec.waitFor(t, hasBatteries(80, 70))
	if st.ANCMode == nil || *st.ANCMode != protocol.ANCActive {
		t.Fatalf("ANC = %v, want Active", st.ANCMode)
	}
}

func TestGameBuds_AbsentDongle(t *testing.T) {
	s, _ := newGameBudsHarness(newGameBudsTestFS())
	if state := s.Poll(context.Background()); state.IsConnected {
		t.Fatal("expected disconnected with no dongle")
	}
	if s.session != nil {
		t.Fatal("no session should be open")
	}
}

func TestGameBuds_UnplugAndReplugStartsFreshSession(t *testing.T) {
	fs := newGameBudsTestFS()
	first := newFakeHIDRawNode()
	first.onWrite = answerStatus(80, 70)
	fs.plug("hidraw4", testDongleUevent, "03", func() io.ReadCloser { return first })

	s, rec := newGameBudsHarness(fs)
	defer closeGameBuds(t, s)
	s.Poll(context.Background())
	rec.waitFor(t, hasBatteries(80, 70))

	// Unplug: the blocked read fails with ENODEV and sysfs entries vanish.
	fs.unplugAll()
	first.readErr <- fmt.Errorf("read: %w", unix.ENODEV)
	deadline := time.Now().Add(2 * time.Second)
	for s.session.lostError() == nil {
		if time.Now().After(deadline) {
			t.Fatal("session never noticed the unplug")
		}
		time.Sleep(time.Millisecond)
	}

	if state := s.Poll(context.Background()); state.IsConnected {
		t.Fatal("expected disconnected after unplug")
	}
	if !first.isClosed() || s.session != nil {
		t.Fatal("lost session should be closed and dropped")
	}

	second := newFakeHIDRawNode()
	second.onWrite = answerStatus(55, 50)
	fs.plug("hidraw9", testDongleUevent, "03", func() io.ReadCloser { return second })

	// The fresh reply may already be parsed by the time Poll returns; what
	// must never appear is the old session's 80%.
	state := s.Poll(context.Background())
	if state.LeftBattery != nil && *state.LeftBattery == 80 {
		t.Fatal("new session carried the stale battery from before the unplug")
	}
	rec.waitFor(t, hasBatteries(55, 50))
}

func TestGameBuds_ReadOnlyFallbackSkipsQuery(t *testing.T) {
	fs := newGameBudsTestFS()
	fs.plug("hidraw4", testDongleUevent, "03", func() io.ReadCloser { return io.NopCloser(bytes.NewReader(nil)) })
	fs.rdwrError["/dev/hidraw4"] = os.ErrPermission

	s, _ := newGameBudsHarness(fs)
	defer closeGameBuds(t, s)
	s.Poll(context.Background())
	if s.session == nil || len(s.session.interfaces) != 1 || s.session.control() != nil {
		t.Fatal("expected one read-only interface and no control interface")
	}
}

func TestGameBuds_CaseBatteryAndUnplugClearsIt(t *testing.T) {
	fs := newGameBudsTestFS()
	dongle := newFakeHIDRawNode()
	fs.plug("hidraw4", testDongleUevent, "03", func() io.ReadCloser { return dongle })
	caseNode := newFakeHIDRawNode()
	caseNode.onWrite = func(n *fakeHIDRawNode, p []byte) {
		if p[1] == caseBatteryCommand {
			n.reports <- []byte{caseBatteryCommand, 0, 0, 85}
		}
	}
	fs.plug("hidraw13", testCaseUevent, "00", func() io.ReadCloser { return caseNode })
	// Interfaces other than 00 never answer the battery query.
	fs.plug("hidraw14", testCaseUevent, "01", func() io.ReadCloser { return newFakeHIDRawNode() })

	s, _ := newGameBudsHarness(fs)
	defer closeGameBuds(t, s)

	state := s.Poll(context.Background())
	if state.DockBattery == nil || *state.DockBattery != 85 {
		t.Fatalf("DockBattery = %v, want 85", state.DockBattery)
	}
	if s.casePath != "/dev/hidraw13" {
		t.Fatalf("casePath = %q, want /dev/hidraw13", s.casePath)
	}

	caseNode.mu.Lock()
	caseNode.writeErr = fmt.Errorf("write: %w", unix.ENODEV)
	caseNode.mu.Unlock()
	state = s.Poll(context.Background())
	if state.DockBattery != nil {
		t.Fatalf("DockBattery = %d after case unplug, want nil", *state.DockBattery)
	}
	if s.caseFile != nil || !caseNode.isClosed() {
		t.Fatal("case node should be closed and dropped")
	}
}

func TestGameBuds_CaseReadTimeoutKeepsCase(t *testing.T) {
	fs := newGameBudsTestFS()
	fs.plug("hidraw4", testDongleUevent, "03", func() io.ReadCloser { return newFakeHIDRawNode() })
	caseNode := newFakeHIDRawNode()
	fs.plug("hidraw13", testCaseUevent, "00", func() io.ReadCloser { return caseNode })

	s, _ := newGameBudsHarness(fs)
	defer closeGameBuds(t, s)

	start := time.Now()
	state := s.Poll(context.Background())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("poll took %v; case read must be bounded", elapsed)
	}
	if state.DockBattery != nil || s.caseFile == nil {
		t.Fatal("a silent case should be kept open with no reading")
	}
}

func TestGameBuds_CaseWithoutDeadlineSupportIsDisabledOnce(t *testing.T) {
	fs := newGameBudsTestFS()
	fs.plug("hidraw4", testDongleUevent, "03", func() io.ReadCloser { return newFakeHIDRawNode() })
	opens := 0
	fs.plug("hidraw13", testCaseUevent, "00", func() io.ReadCloser {
		opens++
		n := newFakeHIDRawNode()
		n.deadlineErr = os.ErrNoDeadline
		return n
	})

	s, _ := newGameBudsHarness(fs)
	defer closeGameBuds(t, s)
	for range 3 {
		s.Poll(context.Background())
	}
	if !s.caseDisabled || s.caseFile != nil {
		t.Fatal("case polling should be disabled and the node closed")
	}
	if opens != 1 {
		t.Fatalf("case opened %d times, want 1 (no retry loop)", opens)
	}
}

func TestGameBuds_CloseStopsReaders(t *testing.T) {
	fs := newGameBudsTestFS()
	node := newFakeHIDRawNode()
	fs.plug("hidraw4", testDongleUevent, "03", func() io.ReadCloser { return node })

	s, _ := newGameBudsHarness(fs)
	s.Poll(context.Background())
	session := s.session

	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !node.isClosed() || s.session != nil {
		t.Fatal("Close should close every interface")
	}
	exited := make(chan struct{})
	go func() {
		session.wg.Wait()
		close(exited)
	}()
	select {
	case <-exited:
	case <-time.After(time.Second):
		t.Fatal("reader goroutines still running after Close")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestWriteWithRetry(t *testing.T) {
	t.Run("retries transient errors", func(t *testing.T) {
		node := newFakeHIDRawNode()
		node.writeErr = unix.ETIMEDOUT
		err := writeWithRetry(context.Background(), node, gameBudsCommand(statusQueryCommand), 0)
		if !errors.Is(err, ErrHIDWriteFailed) || !errors.Is(err, unix.ETIMEDOUT) {
			t.Fatalf("err = %v, want ErrHIDWriteFailed wrapping ETIMEDOUT", err)
		}
	})
	t.Run("stops on unplug", func(t *testing.T) {
		calls := 0
		w := writerFunc(func(p []byte) (int, error) {
			calls++
			return 0, unix.ENODEV
		})
		err := writeWithRetry(context.Background(), w, gameBudsCommand(statusQueryCommand), 0)
		if !isDeviceGone(err) || calls != 1 {
			t.Fatalf("err = %v after %d calls, want one ENODEV attempt", err, calls)
		}
	})
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestGameBuds_DeviceIdentity(t *testing.T) {
	d := NewGameBudsDevice()
	if d.GetID() != gameBudsDeviceID || d.GetName() != gameBudsDeviceName || d.GetType() != DeviceTypeSteelSeriesGameBuds {
		t.Errorf("got %q / %q / %q", d.GetID(), d.GetName(), d.GetType())
	}
	if d.IsConnected() {
		t.Error("a device that has not polled yet must not report connected")
	}
}

func TestRealFileSystem_ReadDir(t *testing.T) {
	if _, err := (RealFileSystem{}).ReadDir(os.TempDir()); err != nil {
		t.Fatalf("ReadDir(%s): %v", os.TempDir(), err)
	}
}
