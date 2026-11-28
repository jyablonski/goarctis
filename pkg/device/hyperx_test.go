package device

import (
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type scriptedTransport struct {
	mu sync.Mutex

	writes  [][]byte
	reads   []readResult
	readIdx int

	drainCount int
	drainErr   error

	closed bool
}

type readResult struct {
	data []byte
	err  error
}

func (s *scriptedTransport) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	buf := make([]byte, len(p))
	copy(buf, p)
	s.writes = append(s.writes, buf)
	return len(p), nil
}

func (s *scriptedTransport) ReadTimeout(p []byte, _ time.Duration) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readIdx >= len(s.reads) {
		return 0, errHyperXReadTimeout
	}
	r := s.reads[s.readIdx]
	s.readIdx++
	if r.err != nil {
		return 0, r.err
	}
	n := copy(p, r.data)
	return n, nil
}

func (s *scriptedTransport) Drain() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.drainCount++
	return s.drainErr
}

func (s *scriptedTransport) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func makeResp(subcmd, dataByte byte) []byte {
	r := make([]byte, hyperxReportSize)
	r[0] = hyperxCmdHeader0
	r[1] = hyperxCmdHeader1
	r[2] = subcmd
	r[3] = dataByte
	return r
}

func newHarness(tr *scriptedTransport) *hyperxSource {
	s := newHyperXSource(nil, func(string) (hidTransport, error) { return tr, nil })
	s.tr.set(tr)
	return s
}

func hyperxFS(present bool) *MockFileSystem {
	fs := &MockFileSystem{
		dirContents: map[string][]os.FileInfo{"/sys/class/hidraw": {MockFileInfo{name: "hidraw0"}}},
		files:       map[string][]byte{"/sys/class/hidraw/hidraw0/device/uevent": []byte("HID_ID=0003:00001234:00005678\n")},
	}
	if present {
		fs.dirContents["/sys/class/hidraw"] = append(fs.dirContents["/sys/class/hidraw"], MockFileInfo{name: "hidraw7"})
		fs.files["/sys/class/hidraw/hidraw7/device/uevent"] = []byte("HID_ID=0003:000003F0:0000098D\n")
		fs.files["/sys/class/hidraw/hidraw7/device/../bInterfaceNumber"] = []byte("03\n")
	}
	return fs
}

func TestHyperX_FindDevice_Success(t *testing.T) {
	match, err := findHyperXDevice(hyperxFS(true))
	if err != nil {
		t.Fatalf("findHyperXDevice: %v", err)
	}
	if match.Path != "/dev/hidraw7" || match.InterfaceNumber != "03" {
		t.Errorf("match = %+v, want /dev/hidraw7 interface 03", match)
	}
}

func TestHyperX_FindDevice_NotFound(t *testing.T) {
	if _, err := findHyperXDevice(hyperxFS(false)); !errors.Is(err, ErrHyperXNotFound) {
		t.Fatalf("err = %v, want ErrHyperXNotFound", err)
	}
}

func TestHyperX_Poll_Normal(t *testing.T) {
	tr := &scriptedTransport{
		reads: []readResult{
			{data: makeResp(hyperxSubOnline, 0x00)},
			{data: makeResp(hyperxSubCharge, 0x00)},
			{data: makeResp(hyperxSubBattery, 0x55)},
		},
	}
	state := newHarness(tr).Poll(context.Background())

	if tr.drainCount != 1 {
		t.Errorf("drainCount = %d, want 1", tr.drainCount)
	}
	if len(tr.writes) != 3 {
		t.Fatalf("writes = %d, want 3", len(tr.writes))
	}
	for i, want := range []byte{hyperxSubOnline, hyperxSubCharge, hyperxSubBattery} {
		if tr.writes[i][2] != want {
			t.Errorf("write[%d] subcmd = 0x%02X, want 0x%02X", i, tr.writes[i][2], want)
		}
	}
	if !state.IsConnected {
		t.Error("IsConnected = false, want true")
	}
	if state.Battery == nil || *state.Battery != 0x55 {
		t.Errorf("Battery = %v, want 85", state.Battery)
	}
	if state.IsCharging == nil || *state.IsCharging {
		t.Errorf("IsCharging = %v, want &false", state.IsCharging)
	}
}

func TestHyperX_Poll_HeadsetOff(t *testing.T) {
	tr := &scriptedTransport{reads: []readResult{{data: makeResp(hyperxSubOnline, 0x01)}}}
	state := newHarness(tr).Poll(context.Background())

	if len(tr.writes) != 1 {
		t.Errorf("writes = %d, want 1 (should short-circuit)", len(tr.writes))
	}
	if state.IsConnected || state.Battery != nil {
		t.Errorf("state = %+v, want disconnected without battery", state)
	}
}

func TestHyperX_Poll_Charging(t *testing.T) {
	tr := &scriptedTransport{
		reads: []readResult{
			{data: makeResp(hyperxSubOnline, 0x00)},
			{data: makeResp(hyperxSubCharge, 0x01)},
		},
	}
	state := newHarness(tr).Poll(context.Background())

	if len(tr.writes) != 2 {
		t.Errorf("writes = %d, want 2 (should short-circuit before battery round)", len(tr.writes))
	}
	if !state.IsConnected || state.Battery != nil {
		t.Errorf("state = %+v, want connected without battery", state)
	}
	if state.IsCharging == nil || !*state.IsCharging {
		t.Errorf("IsCharging = %v, want &true", state.IsCharging)
	}
}

func TestHyperX_Poll_HeaderMismatchRetries(t *testing.T) {
	// An unsolicited input report arriving before our answer must be skipped.
	bogus := make([]byte, hyperxReportSize)
	bogus[0] = 0xFF

	tr := &scriptedTransport{
		reads: []readResult{
			{data: bogus},
			{data: makeResp(hyperxSubOnline, 0x00)},
			{data: makeResp(hyperxSubCharge, 0x00)},
			{data: makeResp(hyperxSubBattery, 0x2A)},
		},
	}
	state := newHarness(tr).Poll(context.Background())

	if state.Battery == nil || *state.Battery != 0x2A {
		t.Errorf("Battery = %v, want 42", state.Battery)
	}
}

func TestHyperX_Poll_TimeoutKeepsTransport(t *testing.T) {
	tr := &scriptedTransport{reads: []readResult{{err: errHyperXReadTimeout}}}
	s := newHarness(tr)

	if state := s.Poll(context.Background()); state.IsConnected {
		t.Error("IsConnected should be false after timeout")
	}
	if !s.tr.isOpen || tr.closed {
		t.Fatal("a read timeout means the headset is quiet, not that the dongle is gone; transport must stay open")
	}
}

func TestHyperX_Poll_TransportErrorReopensNextPoll(t *testing.T) {
	broken := &scriptedTransport{reads: []readResult{{err: unix.ENODEV}}}
	fresh := &scriptedTransport{
		reads: []readResult{
			{data: makeResp(hyperxSubOnline, 0x00)},
			{data: makeResp(hyperxSubCharge, 0x00)},
			{data: makeResp(hyperxSubBattery, 0x40)},
		},
	}
	opens := 0
	s := newHyperXSource(hyperxFS(true), func(string) (hidTransport, error) {
		opens++
		return fresh, nil
	})
	s.tr.set(broken)

	if state := s.Poll(context.Background()); state.IsConnected {
		t.Fatal("expected disconnected after ENODEV")
	}
	if !broken.closed || s.tr.isOpen {
		t.Fatal("transport should be closed and dropped after ENODEV")
	}

	state := s.Poll(context.Background())
	if opens != 1 {
		t.Fatalf("transport opened %d times, want 1", opens)
	}
	if !state.IsConnected || state.Battery == nil || *state.Battery != 0x40 {
		t.Fatalf("state after reopen = %+v, want connected at 64%%", state)
	}
}

func TestHyperX_Poll_HotPlug(t *testing.T) {
	fs := hyperxFS(false)
	tr := &scriptedTransport{
		reads: []readResult{
			{data: makeResp(hyperxSubOnline, 0x00)},
			{data: makeResp(hyperxSubCharge, 0x00)},
			{data: makeResp(hyperxSubBattery, 0x30)},
		},
	}
	s := newHyperXSource(fs, func(path string) (hidTransport, error) {
		if path != "/dev/hidraw7" {
			t.Fatalf("opened %q, want /dev/hidraw7", path)
		}
		return tr, nil
	})

	if state := s.Poll(context.Background()); state.IsConnected {
		t.Fatal("expected disconnected while the dongle is absent")
	}

	plugged := hyperxFS(true)
	s.fs = plugged
	if state := s.Poll(context.Background()); !state.IsConnected {
		t.Fatal("expected the dongle to be picked up once plugged in")
	}
}

func TestHyperX_DoRound_GivesUpAfterRetries(t *testing.T) {
	bogus := make([]byte, hyperxReportSize)
	bogus[0] = 0xDE

	reads := make([]readResult, hyperxHeaderRetries)
	for i := range reads {
		reads[i] = readResult{data: bogus}
	}
	_, err := doHyperXRound(context.Background(), &scriptedTransport{reads: reads}, hyperxSubOnline)
	if !errors.Is(err, ErrHyperXNoValidResponse) {
		t.Fatalf("err = %v, want ErrHyperXNoValidResponse", err)
	}
}

func TestHyperX_DoRound_PropagatesTransportError(t *testing.T) {
	sentinel := errors.New("boom")
	_, err := doHyperXRound(context.Background(), &scriptedTransport{reads: []readResult{{err: sentinel}}}, hyperxSubOnline)
	if !errors.Is(err, sentinel) {
		t.Fatalf("err = %v, want wrapped sentinel", err)
	}
}

func TestHyperX_DoRound_HonorsCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := doHyperXRound(ctx, &scriptedTransport{}, hyperxSubOnline)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestReadTimeoutFor(t *testing.T) {
	if got := readTimeoutFor(context.Background(), time.Second); got != time.Second {
		t.Errorf("no deadline: got %v, want 1s", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if got := readTimeoutFor(ctx, time.Second); got > 10*time.Millisecond {
		t.Errorf("deadline in 10ms: got %v", got)
	}
}

func TestHyperX_GetIDNameType(t *testing.T) {
	d := NewHyperXDevice()
	if d.GetID() != hyperxDeviceID || d.GetName() != hyperxDeviceName || d.GetType() != DeviceTypeHyperXCloudAlpha {
		t.Errorf("got %q / %q / %q", d.GetID(), d.GetName(), d.GetType())
	}
}
