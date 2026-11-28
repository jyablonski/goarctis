package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"

	"github.com/godbus/dbus/v5"
	"github.com/jyablonski/goarctis/pkg/protocol"
)

func TestIsConnectionClosed(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "connection closed by user",
			err:      errors.New("dbus: connection closed by user"),
			expected: true,
		},
		{
			name:     "connection closed",
			err:      errors.New("dbus: connection closed"),
			expected: true,
		},
		{
			name:     "wrapped connection closed",
			err:      errors.New("failed to get battery: dbus: connection closed by user"),
			expected: true,
		},
		{
			name:     "EOF",
			err:      errors.New("EOF"),
			expected: true,
		},
		{
			name:     "use of closed network connection",
			err:      errors.New("use of closed network connection"),
			expected: true,
		},
		{
			name:     "other error",
			err:      errors.New("some other error"),
			expected: false,
		},
		{
			name:     "nil error",
			err:      nil,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isConnectionClosed(tt.err)
			if result != tt.expected {
				t.Errorf("isConnectionClosed() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestIsUnsupportedBatteryMethod(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		expected bool
	}{
		{
			name:     "unknown method",
			err:      errors.New("org.freedesktop.DBus.Error.UnknownMethod: no such method getBattery"),
			expected: true,
		},
		{
			name:     "no such interface",
			err:      errors.New("No such interface 'razer.device.power'"),
			expected: true,
		},
		{
			name:     "driver failure",
			err:      errors.New("failed to read battery from driver"),
			expected: false,
		},
		{
			name:     "nil",
			err:      nil,
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := isUnsupportedBatteryMethod(tt.err)
			if result != tt.expected {
				t.Errorf("isUnsupportedBatteryMethod() = %v, want %v", result, tt.expected)
			}
		})
	}
}

func TestSelectRazerDevice(t *testing.T) {
	tests := []struct {
		name          string
		candidates    []razerDeviceCandidate
		currentSerial string
		currentName   string
		wantSerial    string
		wantFound     bool
	}{
		{
			name:          "keeps the current OpenRazer serial when available",
			candidates:    []razerDeviceCandidate{{serial: "wired-serial", name: "Razer DeathAdder V4 Pro"}},
			currentSerial: "wired-serial",
			currentName:   "Razer DeathAdder V4 Pro",
			wantSerial:    "wired-serial",
			wantFound:     true,
		},
		{
			name:          "matches a replacement wired interface by device name",
			candidates:    []razerDeviceCandidate{{serial: "wired-serial", name: "Razer DeathAdder V4 Pro"}},
			currentSerial: "missing-serial",
			currentName:   "Razer DeathAdder V4 Pro",
			wantSerial:    "wired-serial",
			wantFound:     true,
		},
		{
			name: "matches wired mode after receiver reported a placeholder serial",
			candidates: []razerDeviceCandidate{
				{serial: "632539H34906077", name: "Razer DeathAdder V4 Pro (Wired)"},
			},
			currentSerial: "UNKNOWN_153200BF_0000",
			currentName:   "Razer DeathAdder V4 Pro (Wireless)",
			wantSerial:    "632539H34906077",
			wantFound:     true,
		},
		{
			name: "matches receiver mode after switching back from wired",
			candidates: []razerDeviceCandidate{
				{serial: "UNKNOWN_153200BF_0000", name: "Razer DeathAdder V4 Pro (Wireless)"},
			},
			currentSerial: "632539H34906077",
			currentName:   "Razer DeathAdder V4 Pro (Wireless)",
			wantSerial:    "UNKNOWN_153200BF_0000",
			wantFound:     true,
		},
		{
			name: "does not match a different model",
			candidates: []razerDeviceCandidate{
				{serial: "other-serial", name: "Razer Viper V3 Pro (Wired)"},
			},
			currentSerial: "UNKNOWN_153200BF_0000",
			currentName:   "Razer DeathAdder V4 Pro (Wireless)",
			wantFound:     false,
		},
		{
			name: "does not guess between duplicate models across modes",
			candidates: []razerDeviceCandidate{
				{serial: "wired-serial", name: "Razer DeathAdder V4 Pro (Wired)"},
				{serial: "other-serial", name: "Razer DeathAdder V4 Pro (Wireless)"},
			},
			currentSerial: "missing-serial",
			currentName:   "Razer DeathAdder V4 Pro (Wireless)",
			wantFound:     false,
		},
		{
			name: "does not guess between duplicate device names",
			candidates: []razerDeviceCandidate{
				{serial: "wired-serial", name: "Razer DeathAdder V4 Pro"},
				{serial: "other-serial", name: "Razer DeathAdder V4 Pro"},
			},
			currentSerial: "missing-serial",
			currentName:   "Razer DeathAdder V4 Pro",
			wantFound:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, found := selectRazerDevice(tt.candidates, tt.currentSerial, tt.currentName)
			if found != tt.wantFound {
				t.Fatalf("found = %v, want %v", found, tt.wantFound)
			}
			if found && got.serial != tt.wantSerial {
				t.Fatalf("serial = %q, want %q", got.serial, tt.wantSerial)
			}
		})
	}
}

func TestRazerModelName(t *testing.T) {
	tests := map[string]string{
		"Razer DeathAdder V4 Pro (Wired)":     "Razer DeathAdder V4 Pro",
		"Razer DeathAdder V4 Pro (Wireless)":  "Razer DeathAdder V4 Pro",
		"Razer Basilisk Ultimate (Receiver)":  "Razer Basilisk Ultimate",
		"Razer DeathAdder V4 Pro":             "Razer DeathAdder V4 Pro",
		"Razer BlackWidow Chroma (Alternate)": "Razer BlackWidow Chroma (Alternate)",
		"":                                    "",
	}
	for input, want := range tests {
		if got := razerModelName(input); got != want {
			t.Errorf("razerModelName(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestOpenRazerListEmptyIsMissingDevice(t *testing.T) {
	// pollLoop counts every missing poll but only restarts the daemon when the
	// list is empty, so the empty-list error must still read as missing.
	if !errors.Is(errOpenRazerListEmpty, errRazerDeviceMissing) {
		t.Fatal("errOpenRazerListEmpty must wrap errRazerDeviceMissing")
	}
	if errors.Is(errRazerDeviceMissing, errOpenRazerListEmpty) {
		t.Fatal("a non-empty list without a match must not trigger a daemon restart")
	}
}

func TestShouldRestartRazerDaemon(t *testing.T) {
	tests := []struct {
		name             string
		missingPolls     int
		alreadyAttempted bool
		hidPresent       bool
		want             bool
	}{
		{
			name:         "restarts after threshold when hardware is present",
			missingPolls: razerMissingPollsBeforeRestart,
			hidPresent:   true,
			want:         true,
		},
		{
			name:         "waits for the missing poll threshold",
			missingPolls: razerMissingPollsBeforeRestart - 1,
			hidPresent:   true,
			want:         false,
		},
		{
			name:         "does not restart when hardware is unplugged",
			missingPolls: razerMissingPollsBeforeRestart,
			hidPresent:   false,
			want:         false,
		},
		{
			name:             "restarts only once per absence episode",
			missingPolls:     razerMissingPollsBeforeRestart + 5,
			alreadyAttempted: true,
			hidPresent:       true,
			want:             false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := shouldRestartRazerDaemon(tt.missingPolls, tt.alreadyAttempted, tt.hidPresent)
			if got != tt.want {
				t.Fatalf("shouldRestartRazerDaemon() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestRazerHIDPresent(t *testing.T) {
	fs := &MockFileSystem{
		dirContents: map[string][]os.FileInfo{
			razerHIDSysfsDir: {
				MockFileInfo{name: "0003:00001532:000000BF.0001"},
			},
		},
		files: map[string][]byte{
			"/sys/bus/hid/devices/0003:00001532:000000BF.0001/uevent": []byte("HID_ID=0003:00001532:000000BF\nHID_NAME=Razer Test Mouse\nHID_UNIQ=ABC123\n"),
		},
	}
	if !razerHIDPresent(fs) {
		t.Fatal("razerHIDPresent() = false with a Razer HID device in sysfs")
	}

	empty := &MockFileSystem{
		dirContents: map[string][]os.FileInfo{razerHIDSysfsDir: {}},
	}
	if razerHIDPresent(empty) {
		t.Fatal("razerHIDPresent() = true with no Razer HID devices")
	}
}

func TestFindRazerHIDDevices(t *testing.T) {
	fs := &MockFileSystem{
		dirContents: map[string][]os.FileInfo{
			razerHIDSysfsDir: {
				MockFileInfo{name: "0003:00001532:000000AA.0001"},
				MockFileInfo{name: "0003:00001532:000000AA.0002"},
				MockFileInfo{name: "0003:00001038:0000230A.0002"},
			},
		},
		files: map[string][]byte{
			"/sys/bus/hid/devices/0003:00001532:000000AA.0001/uevent": []byte("HID_ID=0003:00001532:000000AA\nHID_NAME=Razer Test Mouse\nHID_UNIQ=ABC123\n"),
			"/sys/bus/hid/devices/0003:00001532:000000AA.0002/uevent": []byte("HID_ID=0003:00001532:000000AA\nHID_NAME=Razer Test Mouse\nHID_UNIQ=ABC123\n"),
			"/sys/bus/hid/devices/0003:00001038:0000230A.0002/uevent": []byte("HID_ID=0003:00001038:0000230A\n"),
			"/sys/bus/hid/devices/0003:00001038:0000230A.0002/name":   []byte("SteelSeries Arctis GameBuds\n"),
		},
	}

	devices, err := findRazerHIDDevices(fs)
	if err != nil {
		t.Fatalf("findRazerHIDDevices returned error: %v", err)
	}
	if len(devices) != 1 {
		t.Fatalf("len(devices) = %d, want 1", len(devices))
	}
	if devices[0].Name != "Razer Test Mouse" {
		t.Fatalf("Name = %q, want Razer Test Mouse", devices[0].Name)
	}
	if devices[0].ID != "razer-hid-ABC123" {
		t.Fatalf("ID = %q, want razer-hid-ABC123", devices[0].ID)
	}
}

func TestParseUeventValue(t *testing.T) {
	data := []byte("HID_ID=0003:00001532:000000BF\nHID_NAME=Razer DeathAdder V4 Pro\n")
	if got := parseUeventValue(data, "HID_NAME"); got != "Razer DeathAdder V4 Pro" {
		t.Fatalf("parseUeventValue() = %q", got)
	}
}

func TestDeviceType_String(t *testing.T) {
	if DeviceTypeSteelSeriesGameBuds != "steelseries_gamebuds" {
		t.Errorf("DeviceTypeSteelSeriesGameBuds = %q, want 'steelseries_gamebuds'", DeviceTypeSteelSeriesGameBuds)
	}
	if DeviceTypeRazer != "razer" {
		t.Errorf("DeviceTypeRazer = %q, want 'razer'", DeviceTypeRazer)
	}
	if DeviceTypeHyperXCloudAlpha != "hyperx_cloud_alpha_wireless" {
		t.Errorf("DeviceTypeHyperXCloudAlpha = %q, want 'hyperx_cloud_alpha_wireless'", DeviceTypeHyperXCloudAlpha)
	}
}

// fakeOpenRazer is a scriptable OpenRazer daemon.
type fakeOpenRazer struct {
	devices    []string
	devicesErr error
	names      map[string]string
	battery    map[string]float64
	batteryErr map[string]error
	charging   map[string]bool
	stopCalls  int
	closed     bool
	nameCalls  int
	nameErr    error
}

func (f *fakeOpenRazer) Devices(context.Context) ([]string, error) { return f.devices, f.devicesErr }

func (f *fakeOpenRazer) DeviceName(_ context.Context, serial string) (string, error) {
	f.nameCalls++
	if f.nameErr != nil {
		return "", f.nameErr
	}
	return f.names[serial], nil
}

func (f *fakeOpenRazer) Battery(_ context.Context, serial string) (float64, error) {
	if err := f.batteryErr[serial]; err != nil {
		return 0, err
	}
	return f.battery[serial], nil
}

func (f *fakeOpenRazer) IsCharging(_ context.Context, serial string) (bool, error) {
	return f.charging[serial], nil
}

func (f *fakeOpenRazer) StopDaemon(context.Context) error {
	f.stopCalls++
	return nil
}

func (f *fakeOpenRazer) Close() error {
	f.closed = true
	return nil
}

type razerHarness struct {
	src      *razerSource
	client   *fakeOpenRazer
	connects int
	connErr  error
	commands [][]string
}

func newRazerHarness(client *fakeOpenRazer, hidPresent bool) *razerHarness {
	h := &razerHarness{client: client}
	fs := &MockFileSystem{dirContents: map[string][]os.FileInfo{razerHIDSysfsDir: {}}, files: map[string][]byte{}}
	if hidPresent {
		fs.dirContents[razerHIDSysfsDir] = []os.FileInfo{MockFileInfo{name: "0003:1532:00BF.0001"}}
		fs.files["/sys/bus/hid/devices/0003:1532:00BF.0001/uevent"] = []byte("HID_ID=0003:00001532:000000BF\nHID_NAME=Razer DeathAdder V4 Pro\n")
	}
	h.src = newRazerSource(fs, func() (openRazerClient, error) {
		h.connects++
		if h.connErr != nil {
			return nil, h.connErr
		}
		return h.client, nil
	}, func(_ context.Context, name string, args ...string) error {
		h.commands = append(h.commands, append([]string{name}, args...))
		return nil
	})
	h.src.stopSettle, h.src.restartSettle = 0, 0
	return h
}

func (h *razerHarness) poll() protocol.DeviceState {
	return h.src.Poll(context.Background())
}

func TestRazerSource_BindsFirstBatteryDevice(t *testing.T) {
	client := &fakeOpenRazer{
		devices:    []string{"KBD1", "MOUSE1"},
		names:      map[string]string{"KBD1": "Razer BlackWidow", "MOUSE1": "Razer DeathAdder V4 Pro (Wireless)"},
		batteryErr: map[string]error{"KBD1": errors.New("org.freedesktop.DBus.Error.UnknownMethod: no getBattery")},
		battery:    map[string]float64{"MOUSE1": 72},
		charging:   map[string]bool{"MOUSE1": true},
	}
	h := newRazerHarness(client, true)

	state := h.poll()
	if !state.IsConnected || state.Battery == nil || *state.Battery != 72 || state.IsCharging == nil || !*state.IsCharging {
		t.Fatalf("state = %+v, want connected 72%% charging", state)
	}
	if h.src.serial != "MOUSE1" || h.src.name != "Razer DeathAdder V4 Pro (Wireless)" {
		t.Fatalf("bound %q / %q", h.src.serial, h.src.name)
	}
}

func TestRazerSource_RebindsAcrossModeSwap(t *testing.T) {
	client := &fakeOpenRazer{
		devices: []string{"632539H34906077"},
		names:   map[string]string{"632539H34906077": "Razer DeathAdder V4 Pro (Wired)"},
		battery: map[string]float64{"632539H34906077": 50},
	}
	h := newRazerHarness(client, true)
	h.poll()

	// Switching to the receiver replaces the serial with a placeholder and
	// the mode suffix in the name; a second Razer device is also listed.
	client.devices = []string{"KBD1", "UNKNOWN_153200BF_0000"}
	client.names["KBD1"] = "Razer BlackWidow"
	client.names["UNKNOWN_153200BF_0000"] = "Razer DeathAdder V4 Pro (Wireless)"
	client.battery["KBD1"] = 99
	client.battery["UNKNOWN_153200BF_0000"] = 49

	state := h.poll()
	if state.Battery == nil || *state.Battery != 49 {
		t.Fatalf("Battery = %v, want 49 from the rebound mouse", state.Battery)
	}
	if h.src.serial != "UNKNOWN_153200BF_0000" {
		t.Fatalf("bound serial = %q", h.src.serial)
	}
}

func TestRazerSource_BatteryErrorShowsWarning(t *testing.T) {
	client := &fakeOpenRazer{
		devices:    []string{"MOUSE1"},
		batteryErr: map[string]error{"MOUSE1": errors.New("driver returned garbage")},
	}
	state := newRazerHarness(client, true).poll()
	if !state.IsConnected || state.Warning != razerBatteryUnavailableWarning || state.Battery != nil {
		t.Fatalf("state = %+v, want connected warning", state)
	}
}

func TestRazerSource_NoBatteryDevicesHidesSection(t *testing.T) {
	client := &fakeOpenRazer{
		devices:    []string{"KBD1"},
		batteryErr: map[string]error{"KBD1": errors.New("UnknownMethod")},
	}
	h := newRazerHarness(client, true)
	for range razerMissingPollsBeforeRestart + 1 {
		if state := h.poll(); state.IsConnected {
			t.Fatalf("state = %+v, want hidden", state)
		}
	}
	if len(h.commands) != 0 {
		t.Fatal("a healthy daemon without battery devices must not be restarted")
	}
}

func TestRazerSource_DaemonUnavailable(t *testing.T) {
	t.Run("hardware present shows daemon warning", func(t *testing.T) {
		h := newRazerHarness(nil, true)
		h.connErr = errors.New("no session bus")
		state := h.poll()
		if !state.IsConnected || state.Warning != razerDaemonUnavailableWarning {
			t.Fatalf("state = %+v, want daemon warning", state)
		}
	})
	t.Run("no hardware stays hidden", func(t *testing.T) {
		h := newRazerHarness(nil, false)
		h.connErr = errors.New("no session bus")
		if state := h.poll(); state.IsConnected {
			t.Fatalf("state = %+v, want hidden", state)
		}
	})
}

func TestRazerSource_RestartsWedgedDaemonOncePerEpisode(t *testing.T) {
	client := &fakeOpenRazer{devices: nil}
	h := newRazerHarness(client, true)

	for range razerMissingPollsBeforeRestart - 1 {
		h.poll()
	}
	if len(h.commands) != 0 {
		t.Fatal("restarted too early")
	}
	h.poll()
	want := []string{"systemctl", "--user", "restart", "openrazer-daemon.service"}
	if len(h.commands) != 1 || !slices.Equal(h.commands[0], want) {
		t.Fatalf("commands = %v, want one %v", h.commands, want)
	}
	if client.stopCalls != 1 || !client.closed {
		t.Fatalf("restart should stop the daemon via D-Bus and drop the client (stop=%d closed=%v)", client.stopCalls, client.closed)
	}

	for range razerMissingPollsBeforeRestart * 2 {
		h.poll()
	}
	if len(h.commands) != 1 {
		t.Fatalf("restarted %d times in one episode, want 1", len(h.commands))
	}

	// Recovery ends the episode; a later wedge may restart again.
	client.devices = []string{"MOUSE1"}
	client.battery = map[string]float64{"MOUSE1": 80}
	if state := h.poll(); state.Battery == nil {
		t.Fatal("expected recovery after the daemon lists the mouse")
	}
	client.devices = nil
	for range razerMissingPollsBeforeRestart {
		h.poll()
	}
	if len(h.commands) != 2 {
		t.Fatalf("commands = %d, want a second restart in a new episode", len(h.commands))
	}
}

func TestRazerSource_EmptyListWithoutHardwareNeverRestarts(t *testing.T) {
	h := newRazerHarness(&fakeOpenRazer{}, false)
	for range razerMissingPollsBeforeRestart * 2 {
		if state := h.poll(); state.IsConnected {
			t.Fatal("expected hidden section")
		}
	}
	if len(h.commands) != 0 {
		t.Fatal("must not restart OpenRazer when no Razer hardware is plugged in")
	}
}

func TestRazerSource_ConnectionClosedReconnects(t *testing.T) {
	client := &fakeOpenRazer{
		devices:    []string{"MOUSE1"},
		batteryErr: map[string]error{"MOUSE1": errors.New("dbus: connection closed by user")},
	}
	h := newRazerHarness(client, true)
	if state := h.poll(); state.Warning != razerDaemonUnavailableWarning {
		t.Fatalf("state = %+v, want daemon warning", state)
	}
	if h.src.client != nil {
		t.Fatal("closed connection should be dropped")
	}

	client.batteryErr = nil
	client.battery = map[string]float64{"MOUSE1": 60}
	if state := h.poll(); state.Battery == nil || *state.Battery != 60 {
		t.Fatalf("state = %+v, want reconnected 60%%", state)
	}
	if h.connects != 2 {
		t.Fatalf("connects = %d, want 2", h.connects)
	}
}

func TestRazerSource_HotPlug(t *testing.T) {
	client := &fakeOpenRazer{}
	h := newRazerHarness(client, false)
	if state := h.poll(); state.IsConnected {
		t.Fatal("expected hidden with nothing plugged in")
	}

	client.devices = []string{"MOUSE1"}
	client.battery = map[string]float64{"MOUSE1": 90}
	if state := h.poll(); !state.IsConnected || state.Battery == nil || *state.Battery != 90 {
		t.Fatalf("state = %+v, want the newly plugged mouse", state)
	}
}

func TestIsDaemonUnreachable(t *testing.T) {
	cases := map[string]struct {
		err  error
		want bool
	}{
		"deadline":        {context.DeadlineExceeded, true},
		"closed":          {errors.New("dbus: connection closed by user"), true},
		"service unknown": {dbus.Error{Name: "org.freedesktop.DBus.Error.ServiceUnknown"}, true},
		"no reply ptr":    {fmt.Errorf("call: %w", &dbus.Error{Name: "org.freedesktop.DBus.Error.NoReply"}), true},
		"device error":    {errors.New("driver returned garbage"), false},
	}
	for name, tc := range cases {
		if got := isDaemonUnreachable(tc.err); got != tc.want {
			t.Errorf("%s: isDaemonUnreachable = %v, want %v", name, got, tc.want)
		}
	}
}

func TestMoveToFront(t *testing.T) {
	if got := moveToFront([]string{"a", "b", "c"}, "c"); !slices.Equal(got, []string{"c", "a", "b"}) {
		t.Fatalf("moveToFront = %v", got)
	}
	if got := moveToFront([]string{"a"}, ""); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("moveToFront empty = %v", got)
	}
}

// countingFS counts sysfs directory scans.
type countingFS struct {
	*MockFileSystem
	readDirs int
}

func (c *countingFS) ReadDir(name string) ([]os.FileInfo, error) {
	c.readDirs++
	return c.MockFileSystem.ReadDir(name)
}

func TestRazerSource_HealthyPollSkipsSysfsScan(t *testing.T) {
	client := &fakeOpenRazer{devices: []string{"MOUSE1"}, battery: map[string]float64{"MOUSE1": 70}}
	h := newRazerHarness(client, true)
	fs := &countingFS{MockFileSystem: h.src.fs.(*MockFileSystem)}
	h.src.fs = fs

	h.poll()
	if fs.readDirs != 0 {
		t.Fatalf("healthy poll scanned sysfs %d times, want 0", fs.readDirs)
	}

	client.devices = nil
	h.poll()
	if fs.readDirs != 1 {
		t.Fatalf("unhealthy poll scanned sysfs %d times, want exactly 1", fs.readDirs)
	}
}

func TestRazerSource_NameLookups(t *testing.T) {
	t.Run("empty name is not re-queried every poll", func(t *testing.T) {
		client := &fakeOpenRazer{devices: []string{"MOUSE1"}, battery: map[string]float64{"MOUSE1": 70}}
		h := newRazerHarness(client, true)
		for range 5 {
			h.poll()
		}
		if client.nameCalls != 1 {
			t.Fatalf("DeviceName called %d times, want 1", client.nameCalls)
		}
	})
	t.Run("failed lookup is retried until it succeeds", func(t *testing.T) {
		client := &fakeOpenRazer{
			devices: []string{"MOUSE1"},
			battery: map[string]float64{"MOUSE1": 70},
			names:   map[string]string{"MOUSE1": "Razer DeathAdder V4 Pro (Wired)"},
			nameErr: errors.New("not ready"),
		}
		h := newRazerHarness(client, true)
		h.poll()
		client.nameErr = nil
		h.poll()
		h.poll()
		if h.src.name != "Razer DeathAdder V4 Pro (Wired)" || client.nameCalls != 3 {
			t.Fatalf("name = %q after %d calls", h.src.name, client.nameCalls)
		}
	})
	t.Run("rebind reuses names fetched for matching", func(t *testing.T) {
		client := &fakeOpenRazer{
			devices: []string{"WIRED"},
			names:   map[string]string{"WIRED": "Razer DeathAdder V4 Pro (Wired)", "RX": "Razer DeathAdder V4 Pro (Wireless)"},
			battery: map[string]float64{"WIRED": 50, "RX": 49},
		}
		h := newRazerHarness(client, true)
		h.poll()
		client.devices = []string{"RX"}
		client.nameCalls = 0
		h.poll()
		if h.src.serial != "RX" || client.nameCalls != 1 {
			t.Fatalf("serial=%q nameCalls=%d, want RX with one lookup", h.src.serial, client.nameCalls)
		}
	})
}
