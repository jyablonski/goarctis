package device

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/jyablonski/goarctis/pkg/debuglog"
	"github.com/jyablonski/goarctis/pkg/protocol"
)

const (
	razerService      = "org.razer"
	razerManagerPath  = "/org/razer"
	razerManagerIface = "razer.devices"
	razerDaemonIface  = "razer.daemon"
	razerMiscIface    = "razer.device.misc"
	razerPowerIface   = "razer.device.power"

	razerPollInterval = 5 * time.Second
	// Large enough to cover a daemon restart, which runs inside a poll.
	razerPollTimeout      = 30 * time.Second
	razerCallTimeout      = 3 * time.Second
	razerSystemctlTimeout = 15 * time.Second
	razerStopSettle       = time.Second
	razerRestartSettle    = 2 * time.Second

	// Consecutive unhealthy polls (daemon unreachable, or listing nothing)
	// while Razer HID hardware is present before restarting the daemon. Covers
	// the few seconds OpenRazer legitimately lists nothing during a
	// wireless/wired swap.
	razerMissingPollsBeforeRestart = 3

	razerDeviceID   = "razer"
	razerDeviceName = "Razer (OpenRazer)"
)

var (
	errRazerDeviceMissing = errors.New("razer device not present in OpenRazer")
	// Only an empty device list indicates a wedged daemon; a non-empty list
	// without a match means the daemon is healthy and a restart cannot help.
	errOpenRazerListEmpty = fmt.Errorf("%w: OpenRazer lists no devices", errRazerDeviceMissing)
)

const (
	razerBatteryUnavailableWarning = "Battery unavailable: OpenRazer driver is not reporting battery data"
	razerDaemonUnavailableWarning  = "Battery unavailable: OpenRazer daemon is not responding"
)

// openRazerClient is the subset of the OpenRazer D-Bus API goarctis uses. It
// is a seam so device selection, rebinding, and daemon recovery are testable
// without a session bus.
type openRazerClient interface {
	Devices(ctx context.Context) ([]string, error)
	DeviceName(ctx context.Context, serial string) (string, error)
	Battery(ctx context.Context, serial string) (float64, error)
	IsCharging(ctx context.Context, serial string) (bool, error)
	StopDaemon(ctx context.Context) error
	Close() error
}

type dbusOpenRazerClient struct {
	conn *dbus.Conn
}

func connectOpenRazer() (openRazerClient, error) {
	// Private connection: dbus.SessionBus() returns a process-wide shared
	// singleton, and this client closes its connection on reconnect/Close.
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		return nil, fmt.Errorf("connect to session D-Bus: %w", err)
	}
	return &dbusOpenRazerClient{conn: conn}, nil
}

func razerDevicePath(serial string) dbus.ObjectPath {
	return dbus.ObjectPath("/org/razer/device/" + serial)
}

func (c *dbusOpenRazerClient) call(ctx context.Context, path dbus.ObjectPath, method string, out ...any) error {
	ctx, cancel := context.WithTimeout(ctx, razerCallTimeout)
	defer cancel()
	call := c.conn.Object(razerService, path).CallWithContext(ctx, method, 0)
	if len(out) == 0 {
		return call.Err
	}
	return call.Store(out...)
}

func (c *dbusOpenRazerClient) Devices(ctx context.Context) ([]string, error) {
	var devices []string
	err := c.call(ctx, razerManagerPath, razerManagerIface+".getDevices", &devices)
	return devices, err
}

func (c *dbusOpenRazerClient) DeviceName(ctx context.Context, serial string) (string, error) {
	var name string
	err := c.call(ctx, razerDevicePath(serial), razerMiscIface+".getDeviceName", &name)
	return name, err
}

func (c *dbusOpenRazerClient) Battery(ctx context.Context, serial string) (float64, error) {
	var battery float64
	err := c.call(ctx, razerDevicePath(serial), razerPowerIface+".getBattery", &battery)
	return battery, err
}

func (c *dbusOpenRazerClient) IsCharging(ctx context.Context, serial string) (bool, error) {
	var charging bool
	err := c.call(ctx, razerDevicePath(serial), razerPowerIface+".isCharging", &charging)
	return charging, err
}

func (c *dbusOpenRazerClient) StopDaemon(ctx context.Context) error {
	return c.call(ctx, razerManagerPath, razerDaemonIface+".stop")
}

func (c *dbusOpenRazerClient) Close() error {
	return c.conn.Close()
}

func runCommand(ctx context.Context, name string, args ...string) error {
	return exec.CommandContext(ctx, name, args...).Run()
}

// NewRazerDevice monitors the first battery-reporting OpenRazer device and
// follows it across wireless/wired mode swaps. It keeps polling while
// OpenRazer or the hardware is absent, so devices plugged in later appear.
func NewRazerDevice() *PolledDevice {
	return newPolledDevice(razerDeviceID, razerDeviceName, DeviceTypeRazer,
		razerPollInterval, razerPollTimeout, newRazerSource(RealFileSystem{}, connectOpenRazer, runCommand))
}

type razerSource struct {
	fs         FileSystem
	connect    func() (openRazerClient, error)
	runCommand func(ctx context.Context, name string, args ...string) error
	client     openRazerClient

	// The bound OpenRazer device. name is OpenRazer's (mode-suffixed) name,
	// used to rebind when the serial changes across a mode swap.
	serial string
	name   string
	// nameKnown is false only after a failed lookup (e.g. right after a mode
	// swap), so an empty OpenRazer name isn't re-queried every poll.
	nameKnown bool

	unhealthyPolls   int
	restartAttempted bool
	stopSettle       time.Duration
	restartSettle    time.Duration
	presence         presenceLog
}

func newRazerSource(fs FileSystem, connect func() (openRazerClient, error), run func(ctx context.Context, name string, args ...string) error) *razerSource {
	return &razerSource{
		fs:            fs,
		connect:       connect,
		runCommand:    run,
		stopSettle:    razerStopSettle,
		restartSettle: razerRestartSettle,
		presence:      presenceLog{name: "🖱️ Razer"},
	}
}

func (r *razerSource) Poll(ctx context.Context) protocol.DeviceState {
	// The sysfs scan only matters when OpenRazer looks unhealthy, so it runs
	// lazily (at most once per poll) instead of on every healthy poll.
	hidPresent := sync.OnceValue(func() bool { return razerHIDPresent(r.fs) })
	state, daemonHealthy := r.poll(ctx, hidPresent)

	if daemonHealthy || !hidPresent() {
		r.unhealthyPolls = 0
		r.restartAttempted = false
		return state
	}

	// The OpenRazer daemon's udev hotplug thread can die on a sysfs race
	// during USB replug, leaving it serving an empty device list (or not
	// answering) while Razer hardware is plugged in. Restarting is the only
	// recovery; do it at most once per unhealthy episode.
	r.unhealthyPolls++
	if shouldRestartRazerDaemon(r.unhealthyPolls, r.restartAttempted, hidPresent()) {
		r.restartAttempted = true
		r.restartDaemon(ctx)
	}
	return state
}

func (r *razerSource) Close() error {
	return r.dropClient()
}

func (r *razerSource) dropClient() error {
	if r.client == nil {
		return nil
	}
	err := r.client.Close()
	r.client = nil
	return err
}

// poll returns the current state and whether the daemon looked healthy.
func (r *razerSource) poll(ctx context.Context, hidPresent func() bool) (protocol.DeviceState, bool) {
	if r.client == nil {
		client, err := r.connect()
		if err != nil {
			return r.unavailable(hidPresent, razerDaemonUnavailableWarning, err), false
		}
		r.client = client
	}

	serials, err := r.client.Devices(ctx)
	if err != nil {
		_ = r.dropClient()
		return r.unavailable(hidPresent, razerDaemonUnavailableWarning, fmt.Errorf("list OpenRazer devices: %w", err)), false
	}
	if len(serials) == 0 {
		return r.unavailable(hidPresent, razerBatteryUnavailableWarning, errOpenRazerListEmpty), false
	}

	serial, battery, err := r.selectBatteryDevice(ctx, serials)
	switch {
	case err == nil:
	case isDaemonUnreachable(err):
		_ = r.dropClient()
		return r.unavailable(hidPresent, razerDaemonUnavailableWarning, err), false
	case errors.Is(err, errRazerDeviceMissing):
		// Daemon is fine; it just has no battery-capable device right now.
		r.presence.missing(err)
		return protocol.DeviceState{}, true
	default:
		r.presence.missing(err)
		return protocol.DeviceState{IsConnected: true, Warning: razerBatteryUnavailableWarning}, true
	}

	charging, err := r.client.IsCharging(ctx, serial)
	if err != nil {
		// isCharging is unreliable across OpenRazer drivers; an error almost
		// always means wireless / not charging.
		debuglog.Printf("🖱️ Razer: isCharging failed for %s: %v", serial, err)
		charging = false
	}

	if !r.nameKnown {
		r.lookupName(ctx, serial)
	}
	r.presence.found(fmt.Sprintf("%s (%s)", r.displayName(), serial))

	level := int(battery)
	debuglog.Printf("🖱️ %s: battery %d%% (charging: %v)", r.displayName(), level, charging)
	return protocol.DeviceState{IsConnected: true, Battery: &level, IsCharging: &charging}, true
}

func (r *razerSource) displayName() string {
	if r.name != "" {
		return r.name
	}
	return "Razer device"
}

func (r *razerSource) unavailable(hidPresent func() bool, warning string, cause error) protocol.DeviceState {
	r.presence.missing(cause)
	if !hidPresent() {
		return protocol.DeviceState{}
	}
	return protocol.DeviceState{IsConnected: true, Warning: warning}
}

// selectBatteryDevice reads battery from the bound device, rebinding when its
// serial disappears (wireless/wired swap) and otherwise binding the first
// device that reports battery. Devices without a battery API (keyboards,
// docks) are skipped. If a device exists but its battery read fails, it is
// bound and the error returned so the tray shows a warning.
func (r *razerSource) selectBatteryDevice(ctx context.Context, serials []string) (string, float64, error) {
	order, names := r.candidateOrder(ctx, serials)

	var failedSerial string
	var failedErr error
	for _, serial := range order {
		battery, err := r.client.Battery(ctx, serial)
		if err == nil {
			r.bind(ctx, serial, names)
			return serial, battery, nil
		}
		if isDaemonUnreachable(err) {
			return "", 0, fmt.Errorf("read battery for %s: %w", serial, err)
		}
		if isUnsupportedBatteryMethod(err) {
			continue
		}
		if failedSerial == "" {
			failedSerial, failedErr = serial, err
		}
	}

	if failedSerial != "" {
		r.bind(ctx, failedSerial, names)
		return failedSerial, 0, fmt.Errorf("read battery for %s: %w", failedSerial, failedErr)
	}
	return "", 0, errRazerDeviceMissing
}

// candidateOrder puts the bound device (or its mode-swapped replacement)
// first, followed by every other listed device. Names fetched to find the
// replacement are returned so bind can reuse them.
func (r *razerSource) candidateOrder(ctx context.Context, serials []string) ([]string, map[string]string) {
	if r.serial == "" || slices.Contains(serials, r.serial) {
		return moveToFront(serials, r.serial), nil
	}

	names := make(map[string]string, len(serials))
	candidates := make([]razerDeviceCandidate, 0, len(serials))
	for _, serial := range serials {
		name, err := r.client.DeviceName(ctx, serial)
		if err != nil {
			debuglog.Printf("🖱️ Razer: could not read name of %s: %v", serial, err)
		} else {
			names[serial] = name
		}
		candidates = append(candidates, razerDeviceCandidate{serial: serial, name: name})
	}
	if match, ok := selectRazerDevice(candidates, r.serial, r.name); ok {
		return moveToFront(serials, match.serial), names
	}
	return serials, names
}

func (r *razerSource) bind(ctx context.Context, serial string, names map[string]string) {
	if serial == r.serial {
		return
	}
	if r.serial != "" {
		log.Printf("🖱️ Razer: rebound from %s to %s", r.serial, serial)
	}
	r.serial = serial
	if name, ok := names[serial]; ok {
		r.name, r.nameKnown = name, true
		return
	}
	r.lookupName(ctx, serial)
}

func (r *razerSource) lookupName(ctx context.Context, serial string) {
	name, err := r.client.DeviceName(ctx, serial)
	r.name, r.nameKnown = name, err == nil
}

func (r *razerSource) restartDaemon(ctx context.Context) {
	log.Printf("🖱️ Razer: OpenRazer is unhealthy while Razer hardware is present; restarting openrazer-daemon")

	if r.client != nil {
		if err := r.client.StopDaemon(ctx); err != nil {
			debuglog.Printf("🖱️ Razer: could not stop daemon via D-Bus: %v", err)
		}
		sleepCtx(ctx, r.stopSettle)
	}
	_ = r.dropClient()

	cmdCtx, cancel := context.WithTimeout(ctx, razerSystemctlTimeout)
	defer cancel()
	if err := r.runCommand(cmdCtx, "systemctl", "--user", "restart", "openrazer-daemon.service"); err != nil {
		log.Printf("🖱️ Razer: failed to restart OpenRazer daemon: %v", err)
		return
	}
	sleepCtx(ctx, r.restartSettle)
}

func moveToFront(serials []string, first string) []string {
	if first == "" {
		return serials
	}
	ordered := make([]string, 0, len(serials))
	ordered = append(ordered, first)
	for _, serial := range serials {
		if serial != first {
			ordered = append(ordered, serial)
		}
	}
	return ordered
}

// shouldRestartRazerDaemon limits recovery to one daemon restart per unhealthy
// episode so a genuinely unplugged device cannot cause a restart loop.
func shouldRestartRazerDaemon(unhealthyPolls int, alreadyAttempted, hidPresent bool) bool {
	return !alreadyAttempted && hidPresent && unhealthyPolls >= razerMissingPollsBeforeRestart
}

func razerHIDPresent(fs FileSystem) bool {
	devices, err := findRazerHIDDevices(fs)
	if err != nil {
		return false
	}
	return len(devices) > 0
}

// isDaemonUnreachable reports errors that mean the D-Bus connection or daemon
// is gone (as opposed to a per-device failure), so the client must reconnect.
func isDaemonUnreachable(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || isConnectionClosed(err) || isServiceUnknown(err)
}

func isConnectionClosed(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	return errStr == "EOF" ||
		strings.Contains(errStr, "connection closed by user") ||
		strings.Contains(errStr, "dbus: connection closed") ||
		strings.Contains(errStr, "use of closed network connection")
}

// godbus returns method-reply errors as dbus.Error values but constructs
// *dbus.Error elsewhere, so match both.
func isServiceUnknown(err error) bool {
	var name string
	var value dbus.Error
	var ptr *dbus.Error
	switch {
	case errors.As(err, &value):
		name = value.Name
	case errors.As(err, &ptr):
		name = ptr.Name
	default:
		return false
	}
	return name == "org.freedesktop.DBus.Error.ServiceUnknown" || name == "org.freedesktop.DBus.Error.NoReply"
}

func isUnsupportedBatteryMethod(err error) bool {
	if err == nil {
		return false
	}
	errStr := strings.ToLower(err.Error())
	return strings.Contains(errStr, "unknownmethod") ||
		strings.Contains(errStr, "unknown method") ||
		strings.Contains(errStr, "no such interface") ||
		strings.Contains(errStr, "does not exist")
}

type razerDeviceCandidate struct {
	serial string
	name   string
}

func selectRazerDevice(candidates []razerDeviceCandidate, currentSerial, currentName string) (razerDeviceCandidate, bool) {
	for _, candidate := range candidates {
		if candidate.serial == currentSerial {
			return candidate, true
		}
	}

	// Serials don't survive a mode swap: the wireless receiver can report a
	// placeholder like UNKNOWN_153200BF_0000 while the wired interface reports
	// the real serial. OpenRazer also names each mode separately, e.g.
	// "Razer DeathAdder V4 Pro (Wireless)" vs "(Wired)", so match on the
	// model name with the connection-mode suffix removed.
	currentModel := razerModelName(currentName)
	var match razerDeviceCandidate
	matchCount := 0
	for _, candidate := range candidates {
		if currentModel != "" && razerModelName(candidate.name) == currentModel {
			match = candidate
			matchCount++
		}
	}
	return match, matchCount == 1
}

var razerConnectionModeSuffixes = []string{"(Wired)", "(Wireless)", "(Receiver)", "(Bluetooth)"}

func razerModelName(name string) string {
	name = strings.TrimSpace(name)
	for _, suffix := range razerConnectionModeSuffixes {
		if trimmed, ok := strings.CutSuffix(name, suffix); ok {
			return strings.TrimSpace(trimmed)
		}
	}
	return name
}
