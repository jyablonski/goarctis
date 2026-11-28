package device

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jyablonski/goarctis/pkg/protocol"
	"golang.org/x/sys/unix"
)

// fakeHammerheadDongle answers SET_FEATURE requests the way the dongle does:
// subsequent GET_FEATURE calls return queued frames, then all-zero buffers.
type fakeHammerheadDongle struct {
	mu      sync.Mutex
	sets    [][]byte
	gets    int
	queue   [][]byte
	respond func(req []byte) [][]byte
	setErr  error
	closed  int
}

func (f *fakeHammerheadDongle) SetFeature(report []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.setErr != nil {
		return f.setErr
	}
	f.sets = append(f.sets, append([]byte(nil), report...))
	f.queue = nil
	if f.respond != nil {
		f.queue = f.respond(report)
	}
	return nil
}

func (f *fakeHammerheadDongle) GetFeature(report []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gets++
	if len(f.queue) == 0 {
		clear(report)
		return len(report), nil
	}
	frame := f.queue[0]
	f.queue = f.queue[1:]
	return copy(report, frame), nil
}

func (f *fakeHammerheadDongle) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed++
	return nil
}

func (f *fakeHammerheadDongle) sentCommands() [][2]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	cmds := make([][2]byte, 0, len(f.sets))
	for _, s := range f.sets {
		cmds = append(cmds, [2]byte{s[7], s[8]})
	}
	return cmds
}

func hammerheadReply(req []byte, status byte, payload ...byte) []byte {
	resp := make([]byte, hammerheadReportSize)
	copy(resp[:9], req[:9])
	resp[1] = status
	resp[5] = byte(len(payload) >> 8)
	resp[6] = byte(len(payload))
	copy(resp[9:], payload)
	resp[hammerheadChecksumByte] = hammerheadChecksum(resp)
	return resp
}

// dongleWith answers each command (keyed by class/ID) with a successful reply.
func dongleWith(payloads map[[2]byte][]byte) *fakeHammerheadDongle {
	return &fakeHammerheadDongle{
		respond: func(req []byte) [][]byte {
			payload, ok := payloads[[2]byte{req[7], req[8]}]
			if !ok {
				return nil
			}
			return [][]byte{hammerheadReply(req, hammerheadStatusOK, payload...)}
		},
	}
}

var (
	keyConnection = [2]byte{hammerheadGetConnection.class, hammerheadGetConnection.id}
	keyBattery    = [2]byte{hammerheadGetBattery.class, hammerheadGetBattery.id}
	keyANC        = [2]byte{hammerheadGetANC.class, hammerheadGetANC.id}
)

func newHammerheadHarness(tr hidFeatureTransport) *hammerheadSource {
	s := newHammerheadSource(nil, func(string) (hidFeatureTransport, error) { return tr, nil })
	s.tr.set(tr)
	s.initialWait = 0
	s.retryWait = 0
	return s
}

func TestBuildHammerheadReport_MatchesHardwareCapture(t *testing.T) {
	// ANC read captured from a real dongle by hammerhead-control:
	// request prefix 02 00 61 00 00 00 01 18 86 01.
	req, err := buildHammerheadReport(hammerheadGetANC, 1)
	if err != nil {
		t.Fatalf("buildHammerheadReport: %v", err)
	}
	if len(req) != hammerheadReportSize {
		t.Fatalf("len = %d, want %d", len(req), hammerheadReportSize)
	}
	wantPrefix := []byte{0x02, 0x00, 0x61, 0x00, 0x00, 0x00, 0x01, 0x18, 0x86, 0x01}
	if !bytes.Equal(req[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("prefix = % x, want % x", req[:len(wantPrefix)], wantPrefix)
	}
	if want := byte(0x01 ^ 0x18 ^ 0x86 ^ 0x01); req[hammerheadChecksumByte] != want {
		t.Fatalf("checksum = 0x%02X, want 0x%02X", req[hammerheadChecksumByte], want)
	}
	if req[63] != 0 {
		t.Fatalf("reserved byte = 0x%02X, want 0", req[63])
	}
}

func TestBuildHammerheadReport_DongleTarget(t *testing.T) {
	req, err := buildHammerheadReport(hammerheadGetBattery, 5)
	if err != nil {
		t.Fatalf("buildHammerheadReport: %v", err)
	}
	if req[2] != 0x05 {
		t.Fatalf("header byte = 0x%02X, want 0x05 (target 0, transaction 5)", req[2])
	}
	if req[5] != 0 || req[6] != 0 || req[7] != 0x07 || req[8] != 0x80 {
		t.Fatalf("battery frame = % x", req[:9])
	}
}

func TestBuildHammerheadReport_RejectsInvalidInput(t *testing.T) {
	if _, err := buildHammerheadReport(hammerheadGetANC, 0); err == nil {
		t.Error("expected error for transaction 0")
	}
	if _, err := buildHammerheadReport(hammerheadGetANC, 32); err == nil {
		t.Error("expected error for transaction 32")
	}
	big := hammerheadCommand{name: "big", payload: make([]byte, hammerheadMaxPayload+1)}
	if _, err := buildHammerheadReport(big, 1); err == nil {
		t.Error("expected error for oversized payload")
	}
}

func TestParseHammerheadResponse_HardwareCapture(t *testing.T) {
	// Response captured by hammerhead-control: 02 02 61 00 00 00 03 18 86 01 00 0a
	// (profile 1, ANC off, level 10).
	req, _ := buildHammerheadReport(hammerheadGetANC, 1)
	resp := make([]byte, hammerheadReportSize)
	copy(resp, []byte{0x02, 0x02, 0x61, 0x00, 0x00, 0x00, 0x03, 0x18, 0x86, 0x01, 0x00, 0x0a})
	resp[hammerheadChecksumByte] = hammerheadChecksum(resp)

	data, err := parseHammerheadResponse(resp, req)
	if err != nil {
		t.Fatalf("parseHammerheadResponse: %v", err)
	}
	mode, err := parseHammerheadANC(data)
	if err != nil {
		t.Fatalf("parseHammerheadANC: %v", err)
	}
	if mode != protocol.ANCOff {
		t.Fatalf("mode = %v, want Off", mode)
	}
}

// Replies captured from a real dongle (both earbuds in ears, ANC on). Only the
// non-zero prefix and the checksum byte are listed; the rest is zero padding.
func TestParseHammerheadResponse_OwnHardwareCapture(t *testing.T) {
	frame := func(prefix string, checksum byte) []byte {
		b, err := hex.DecodeString(prefix)
		if err != nil {
			t.Fatalf("bad fixture %q: %v", prefix, err)
		}
		resp := make([]byte, hammerheadReportSize)
		copy(resp, b)
		resp[hammerheadChecksumByte] = checksum
		return resp
	}

	connReq, _ := buildHammerheadReport(hammerheadGetConnection, 1)
	data, err := parseHammerheadResponse(frame("02020100000003189a0103", 0x83), connReq)
	if err != nil {
		t.Fatalf("connection: %v", err)
	}
	if link, err := parseHammerheadConnection(data); err != nil || link != hammerheadLinkBoth {
		t.Fatalf("connection link = %d, %v; want both", link, err)
	}

	battReq, _ := buildHammerheadReport(hammerheadGetBattery, 2)
	data, err = parseHammerheadResponse(frame("0202020000000207803b3b", 0x85), battReq)
	if err != nil {
		t.Fatalf("battery: %v", err)
	}
	left, right, err := parseHammerheadBattery(data)
	if err != nil || left == nil || right == nil || *left != 59 || *right != 59 {
		t.Fatalf("battery = %v/%v, %v; want 59/59", left, right, err)
	}

	ancReq, _ := buildHammerheadReport(hammerheadGetANC, 3)
	data, err = parseHammerheadResponse(frame("02026300000003188601010a", 0x97), ancReq)
	if err != nil {
		t.Fatalf("ANC: %v", err)
	}
	if mode, err := parseHammerheadANC(data); err != nil || mode != protocol.ANCActive {
		t.Fatalf("ANC = %v, %v; want Active", mode, err)
	}

	// Seen while the earbuds were being docked: an unsolicited battery push
	// (transaction 0, status 5) left in the feature buffer. Must be skipped.
	connReq4, _ := buildHammerheadReport(hammerheadGetConnection, 4)
	if data, err := parseHammerheadResponse(frame("0205600000000207803b3c", 0x82), connReq4); err != nil || data != nil {
		t.Fatalf("unsolicited frame = % x, %v; want skipped", data, err)
	}
}

func TestParseHammerheadResponse(t *testing.T) {
	req, _ := buildHammerheadReport(hammerheadGetBattery, 7)
	ok := hammerheadReply(req, hammerheadStatusOK, 80, 75)

	stale := hammerheadReply(req, hammerheadStatusOK, 1, 2)
	stale[2] = 0x06
	stale[hammerheadChecksumByte] = hammerheadChecksum(stale)

	badChecksum := append([]byte(nil), ok...)
	badChecksum[hammerheadChecksumByte] ^= 0xFF

	badReportID := append([]byte(nil), ok...)
	badReportID[0] = 0x05

	badLength := hammerheadReply(req, hammerheadStatusOK)
	badLength[6] = hammerheadMaxPayload + 1
	badLength[hammerheadChecksumByte] = hammerheadChecksum(badLength)

	tests := []struct {
		name     string
		resp     []byte
		wantData []byte
		wantErr  error
	}{
		{name: "success", resp: ok, wantData: []byte{80, 75}},
		{name: "all zero means no link yet", resp: make([]byte, hammerheadReportSize)},
		{name: "stale transaction", resp: stale},
		{name: "pending", resp: hammerheadReply(req, hammerheadStatusPending)},
		{name: "busy", resp: hammerheadReply(req, hammerheadStatusBusy)},
		{name: "timeout", resp: hammerheadReply(req, hammerheadStatusTimeout), wantErr: ErrHammerheadNoResponse},
		{name: "failed", resp: hammerheadReply(req, hammerheadStatusFailed), wantErr: ErrHammerheadRejected},
		{name: "unsupported", resp: hammerheadReply(req, hammerheadStatusUnsupported), wantErr: ErrHammerheadUnsupported},
		{name: "unknown status", resp: hammerheadReply(req, 9), wantErr: errHammerheadMalformed},
		{name: "short frame", resp: ok[:20], wantErr: errHammerheadMalformed},
		{name: "bad checksum", resp: badChecksum, wantErr: errHammerheadMalformed},
		{name: "bad report ID", resp: badReportID, wantErr: errHammerheadMalformed},
		{name: "payload length too large", resp: badLength, wantErr: errHammerheadMalformed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := parseHammerheadResponse(tt.resp, req)
			if tt.wantErr != nil {
				if !errors.Is(err, tt.wantErr) {
					t.Fatalf("err = %v, want %v", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !bytes.Equal(data, tt.wantData) {
				t.Fatalf("data = % x, want % x", data, tt.wantData)
			}
		})
	}
}

func TestParseHammerheadPayloads(t *testing.T) {
	t.Run("connection", func(t *testing.T) {
		link, err := parseHammerheadConnection([]byte{0x01, 0x03, 0x00})
		if err != nil || link != hammerheadLinkBoth {
			t.Fatalf("link = %d, err = %v; want both", link, err)
		}
		for _, bad := range [][]byte{{0x01, 0x03}, {0x02, 0x03, 0x00}, {0x01, 0x04, 0x00}, {0x01, 0x00, 0x09}} {
			if _, err := parseHammerheadConnection(bad); !errors.Is(err, errHammerheadMalformed) {
				t.Errorf("parseHammerheadConnection(% x) err = %v, want malformed", bad, err)
			}
		}
	})

	t.Run("battery", func(t *testing.T) {
		left, right, err := parseHammerheadBattery([]byte{80, 100})
		if err != nil || left == nil || *left != 80 || right == nil || *right != 100 {
			t.Fatalf("got %v/%v err %v", left, right, err)
		}
		left, right, err = parseHammerheadBattery([]byte{0, 0xFF})
		if err != nil || left != nil || right != nil {
			t.Fatalf("0 and 0xFF should be unknown, got %v/%v err %v", left, right, err)
		}
		if _, _, err := parseHammerheadBattery([]byte{50}); !errors.Is(err, errHammerheadMalformed) {
			t.Fatalf("short payload err = %v, want malformed", err)
		}
	})

	t.Run("anc", func(t *testing.T) {
		cases := map[byte]protocol.ANCMode{
			hammerheadANCOff:     protocol.ANCOff,
			hammerheadANCActive:  protocol.ANCActive,
			hammerheadANCAmbient: protocol.ANCTransparency,
		}
		for raw, want := range cases {
			got, err := parseHammerheadANC([]byte{0x01, raw, 0x0a})
			if err != nil || got != want {
				t.Errorf("state 0x%02X = %v err %v, want %v", raw, got, err, want)
			}
		}
		for _, bad := range [][]byte{{0x01, 0x02, 0x0a}, {0x02, 0x00, 0x0a}, {0x01, 0x00}} {
			if _, err := parseHammerheadANC(bad); !errors.Is(err, errHammerheadMalformed) {
				t.Errorf("parseHammerheadANC(% x) err = %v, want malformed", bad, err)
			}
		}
	})
}

func TestHammerhead_FindDevice_UsesControlInterface(t *testing.T) {
	fs := &MockFileSystem{
		dirContents: map[string][]os.FileInfo{
			"/sys/class/hidraw": {
				MockFileInfo{name: "hidraw2"},
				MockFileInfo{name: "hidraw3"},
				MockFileInfo{name: "hidraw5"},
			},
		},
		files: map[string][]byte{
			"/sys/class/hidraw/hidraw2/device/uevent":              []byte("HID_ID=0003:00001532:00000A61\n"),
			"/sys/class/hidraw/hidraw2/device/../bInterfaceNumber": []byte("01\n"),
			"/sys/class/hidraw/hidraw3/device/uevent":              []byte("HID_ID=0003:00001532:00000A61\n"),
			"/sys/class/hidraw/hidraw3/device/../bInterfaceNumber": []byte("03\n"),
			"/sys/class/hidraw/hidraw5/device/uevent":              []byte("HID_ID=0003:00001532:000000BF\n"),
		},
	}

	path, err := FindHammerheadControlPath(fs)
	if err != nil {
		t.Fatalf("FindHammerheadControlPath: %v", err)
	}
	if path != "/dev/hidraw3" {
		t.Fatalf("path = %q, want /dev/hidraw3", path)
	}
}

func TestHammerhead_FindDevice_NoControlInterface(t *testing.T) {
	fs := &MockFileSystem{
		dirContents: map[string][]os.FileInfo{
			"/sys/class/hidraw": {MockFileInfo{name: "hidraw2"}},
		},
		files: map[string][]byte{
			"/sys/class/hidraw/hidraw2/device/uevent":              []byte("HID_ID=0003:00001532:00000A61\n"),
			"/sys/class/hidraw/hidraw2/device/../bInterfaceNumber": []byte("01\n"),
		},
	}

	if _, err := FindHammerheadControlPath(fs); !errors.Is(err, ErrHammerheadNotFound) {
		t.Fatalf("err = %v, want ErrHammerheadNotFound", err)
	}
}

func TestHammerhead_PollOnce_BothEarbuds(t *testing.T) {
	tr := dongleWith(map[[2]byte][]byte{
		keyConnection: {0x01, hammerheadLinkBoth, 0x00},
		keyBattery:    {80, 75},
		keyANC:        {0x01, hammerheadANCAmbient, 0x0a},
	})
	s := newHammerheadHarness(tr).Poll(context.Background())

	if !s.IsConnected {
		t.Fatal("expected connected")
	}
	if s.LeftBattery == nil || *s.LeftBattery != 80 || s.RightBattery == nil || *s.RightBattery != 75 {
		t.Fatalf("batteries = %v/%v, want 80/75", s.LeftBattery, s.RightBattery)
	}
	if s.ANCMode == nil || *s.ANCMode != protocol.ANCTransparency {
		t.Fatalf("ANC = %v, want Transparency", s.ANCMode)
	}
	if s.GetPrimaryBattery() != 75 {
		t.Fatalf("primary = %d, want 75", s.GetPrimaryBattery())
	}
	tr.mu.Lock()
	targets := []byte{tr.sets[0][2] >> 5, tr.sets[1][2] >> 5, tr.sets[2][2] >> 5}
	tr.mu.Unlock()
	if targets[0] != hammerheadTargetDongle || targets[1] != hammerheadTargetDongle || targets[2] != hammerheadTargetAudio {
		t.Fatalf("targets = %v, want [0 0 3]", targets)
	}
}

func TestHammerhead_PollOnce_OnlyLinkedEarbudReported(t *testing.T) {
	tr := dongleWith(map[[2]byte][]byte{
		keyConnection: {0x01, hammerheadLinkLeft, 0x00},
		keyBattery:    {64, 90},
		keyANC:        {0x01, hammerheadANCOff, 0x0a},
	})
	s := newHammerheadHarness(tr).Poll(context.Background())
	if s.LeftBattery == nil || *s.LeftBattery != 64 {
		t.Fatalf("LeftBattery = %v, want 64", s.LeftBattery)
	}
	if s.RightBattery != nil {
		t.Fatalf("RightBattery = %d, want nil for unlinked earbud", *s.RightBattery)
	}
}

func TestHammerhead_PollOnce_NoHyperSpeedLink(t *testing.T) {
	// Both earbuds on Bluetooth, none on the dongle.
	tr := dongleWith(map[[2]byte][]byte{
		keyConnection: {0x01, hammerheadLinkNone, hammerheadLinkBoth},
	})
	if newHammerheadHarness(tr).Poll(context.Background()).IsConnected {
		t.Fatal("expected disconnected with no HyperSpeed link")
	}
	if cmds := tr.sentCommands(); len(cmds) != 1 {
		t.Fatalf("sent %d commands, want only the connection query", len(cmds))
	}
}

func TestHammerhead_PollOnce_EarbudsAsleepIsBounded(t *testing.T) {
	tr := &fakeHammerheadDongle{}
	s := newHammerheadHarness(tr)
	if s.Poll(context.Background()).IsConnected {
		t.Fatal("expected disconnected when the dongle only returns empty buffers")
	}
	if !s.tr.isOpen {
		t.Fatal("no response means the earbuds are asleep; the dongle transport must stay open")
	}
	tr.mu.Lock()
	gets := tr.gets
	tr.mu.Unlock()
	if gets != hammerheadMaxEmptyReads {
		t.Fatalf("GET_FEATURE calls = %d, want %d", gets, hammerheadMaxEmptyReads)
	}
}

func TestHammerhead_PollOnce_BatteryUnsupportedKeepsANC(t *testing.T) {
	tr := &fakeHammerheadDongle{
		respond: func(req []byte) [][]byte {
			switch [2]byte{req[7], req[8]} {
			case keyConnection:
				return [][]byte{hammerheadReply(req, hammerheadStatusOK, 0x01, hammerheadLinkBoth, 0x00)}
			case keyBattery:
				return [][]byte{hammerheadReply(req, hammerheadStatusUnsupported)}
			case keyANC:
				return [][]byte{hammerheadReply(req, hammerheadStatusOK, 0x01, hammerheadANCActive, 0x0a)}
			}
			return nil
		},
	}
	s := newHammerheadHarness(tr).Poll(context.Background())
	if !s.IsConnected || s.LeftBattery != nil || s.RightBattery != nil {
		t.Fatalf("state = %+v, want connected with no battery", s)
	}
	if s.ANCMode == nil || *s.ANCMode != protocol.ANCActive {
		t.Fatalf("ANC = %v, want Active", s.ANCMode)
	}
}

func TestHammerhead_Exchange_SkipsPendingAndStaleReplies(t *testing.T) {
	tr := &fakeHammerheadDongle{
		respond: func(req []byte) [][]byte {
			stale := hammerheadReply(req, hammerheadStatusOK, 1, 2)
			stale[2] ^= 0x01
			stale[hammerheadChecksumByte] = hammerheadChecksum(stale)
			return [][]byte{
				make([]byte, hammerheadReportSize),
				stale,
				hammerheadReply(req, hammerheadStatusPending),
				hammerheadReply(req, hammerheadStatusOK, 55, 66),
			}
		},
	}
	data, err := newHammerheadHarness(tr).exchange(context.Background(), tr, hammerheadGetBattery)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if !bytes.Equal(data, []byte{55, 66}) {
		t.Fatalf("data = % x, want 37 42", data)
	}
}

func TestHammerhead_Exchange_EmptyReadCountResetsOnNonEmptyReply(t *testing.T) {
	tr := &fakeHammerheadDongle{
		respond: func(req []byte) [][]byte {
			var frames [][]byte
			for range hammerheadMaxEmptyReads - 1 {
				frames = append(frames, make([]byte, hammerheadReportSize))
			}
			frames = append(frames, hammerheadReply(req, hammerheadStatusPending))
			for range hammerheadMaxEmptyReads - 1 {
				frames = append(frames, make([]byte, hammerheadReportSize))
			}
			return append(frames, hammerheadReply(req, hammerheadStatusOK, 40, 41))
		},
	}
	data, err := newHammerheadHarness(tr).exchange(context.Background(), tr, hammerheadGetBattery)
	if err != nil {
		t.Fatalf("exchange: %v", err)
	}
	if !bytes.Equal(data, []byte{40, 41}) {
		t.Fatalf("data = % x, want 28 29", data)
	}
}

func TestHammerhead_Exchange_TransactionCounterWraps(t *testing.T) {
	tr := dongleWith(map[[2]byte][]byte{keyBattery: {50, 50}})
	s := newHammerheadHarness(tr)
	s.counter = 31

	if _, err := s.exchange(context.Background(), tr, hammerheadGetBattery); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	tr.mu.Lock()
	got := tr.sets[0][2] & 0x1F
	tr.mu.Unlock()
	if got != 1 {
		t.Fatalf("transaction = %d, want wrap to 1", got)
	}
}

func TestHammerhead_Exchange_SetFeatureError(t *testing.T) {
	sentinel := errors.New("broken pipe")
	tr := &fakeHammerheadDongle{setErr: sentinel}
	s := newHammerheadHarness(tr)

	_, err := s.exchange(context.Background(), tr, hammerheadGetBattery)
	if !errors.Is(err, sentinel) || !errors.Is(err, errHammerheadTransport) {
		t.Fatalf("err = %v, want wrapped sentinel and errHammerheadTransport", err)
	}
}

func TestHammerhead_Poll_TransportErrorDropsAndRediscovers(t *testing.T) {
	broken := &fakeHammerheadDongle{setErr: unix.ENODEV}
	fresh := dongleWith(map[[2]byte][]byte{
		keyConnection: {0x01, hammerheadLinkBoth, 0x00},
		keyBattery:    {60, 61},
		keyANC:        {0x01, hammerheadANCOff, 0x0a},
	})
	fs := &MockFileSystem{
		dirContents: map[string][]os.FileInfo{"/sys/class/hidraw": {MockFileInfo{name: "hidraw3"}}},
		files: map[string][]byte{
			"/sys/class/hidraw/hidraw3/device/uevent":              []byte("HID_ID=0003:00001532:00000A61\n"),
			"/sys/class/hidraw/hidraw3/device/../bInterfaceNumber": []byte("03\n"),
		},
	}
	s := newHammerheadSource(fs, func(string) (hidFeatureTransport, error) { return fresh, nil })
	s.initialWait, s.retryWait = 0, 0
	s.tr.set(broken)

	if s.Poll(context.Background()).IsConnected {
		t.Fatal("expected disconnected after ENODEV")
	}
	if s.tr.isOpen || broken.closed != 1 {
		t.Fatalf("broken transport should be closed and dropped (closed=%d)", broken.closed)
	}
	if state := s.Poll(context.Background()); !state.IsConnected {
		t.Fatal("expected reconnect on the next poll")
	}
}

func TestHammerhead_Poll_AbsentDongle(t *testing.T) {
	fs := &MockFileSystem{dirContents: map[string][]os.FileInfo{"/sys/class/hidraw": {}}}
	opened := false
	s := newHammerheadSource(fs, func(string) (hidFeatureTransport, error) {
		opened = true
		return &fakeHammerheadDongle{}, nil
	})
	if s.Poll(context.Background()).IsConnected || opened {
		t.Fatal("absent dongle must report disconnected without opening anything")
	}
}

func TestHammerhead_Exchange_StopInterruptsWait(t *testing.T) {
	tr := &fakeHammerheadDongle{}
	s := newHammerheadHarness(tr)
	s.initialWait = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := s.exchange(ctx, tr, hammerheadGetBattery); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestHammerhead_PolledDeviceLifecycle(t *testing.T) {
	tr := dongleWith(map[[2]byte][]byte{
		keyConnection: {0x01, hammerheadLinkBoth, 0x00},
		keyBattery:    {70, 71},
		keyANC:        {0x01, hammerheadANCOff, 0x0a},
	})
	src := newHammerheadHarness(tr)
	d := newPolledDevice(hammerheadDeviceID, hammerheadDeviceName, DeviceTypeRazerHammerhead, time.Hour, time.Second, src)

	changed := make(chan protocol.DeviceState, 4)
	d.SetOnStateChange(func(s protocol.DeviceState) { changed <- s })
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	select {
	case s := <-changed:
		if !s.IsConnected || s.DeviceID != hammerheadDeviceID || s.DeviceType != string(DeviceTypeRazerHammerhead) {
			t.Fatalf("first state = %+v", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first poll")
	}

	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	tr.mu.Lock()
	closed := tr.closed
	tr.mu.Unlock()
	if closed != 1 {
		t.Fatalf("transport closed %d times, want 1", closed)
	}
}

func TestFindRazerHIDDevices_ExcludesHammerhead(t *testing.T) {
	fs := &MockFileSystem{
		dirContents: map[string][]os.FileInfo{
			razerHIDSysfsDir: {
				MockFileInfo{name: "0003:1532:0A61.0004"},
				MockFileInfo{name: "0003:1532:00BF.0001"},
			},
		},
		files: map[string][]byte{
			"/sys/bus/hid/devices/0003:1532:0A61.0004/uevent": []byte("HID_ID=0003:00001532:00000A61\nHID_NAME=Razer Hammerhead V3 HyperSpeed\n"),
			"/sys/bus/hid/devices/0003:1532:00BF.0001/uevent": []byte("HID_ID=0003:00001532:000000BF\nHID_NAME=Razer DeathAdder V4 Pro\nHID_UNIQ=ABC\n"),
		},
	}

	devices, err := findRazerHIDDevices(fs)
	if err != nil {
		t.Fatalf("findRazerHIDDevices: %v", err)
	}
	if len(devices) != 1 || devices[0].Name != "Razer DeathAdder V4 Pro" {
		t.Fatalf("devices = %+v, want only the DeathAdder", devices)
	}

	onlyHammerhead := &MockFileSystem{
		dirContents: map[string][]os.FileInfo{
			razerHIDSysfsDir: {MockFileInfo{name: "0003:1532:0A61.0004"}},
		},
		files: map[string][]byte{
			"/sys/bus/hid/devices/0003:1532:0A61.0004/uevent": []byte("HID_ID=0003:00001532:00000A61\n"),
		},
	}
	if razerHIDPresent(onlyHammerhead) {
		t.Fatal("Hammerhead dongle must not count as OpenRazer-managed HID presence")
	}
}

func TestHammerheadDeviceStateString(t *testing.T) {
	anc := protocol.ANCActive
	left := 50
	s := protocol.DeviceState{DeviceType: protocol.DeviceTypeRazerHammerhead, LeftBattery: &left, ANCMode: &anc}
	if got, want := s.String(), "L:50% | R:-- | ANC:Active Noise Cancellation"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}
