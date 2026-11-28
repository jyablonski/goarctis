package device

import (
	"errors"
	"testing"
	"time"

	"github.com/jyablonski/goarctis/pkg/protocol"
)

func TestNewDeviceManager(t *testing.T) {
	dm := NewDeviceManager()
	if dm == nil {
		t.Fatal("NewDeviceManager returned nil")
	}
	if dm.devices == nil {
		t.Error("devices map should be initialized")
	}
	if len(dm.devices) != 0 {
		t.Errorf("Expected 0 devices, got %d", len(dm.devices))
	}
}

func TestDeviceManager_SetOnStateChange(t *testing.T) {
	dm := NewDeviceManager()
	callbackCalled := false
	var receivedID string
	var receivedState protocol.DeviceState

	dm.SetOnStateChange(func(deviceID string, state protocol.DeviceState) {
		callbackCalled = true
		receivedID = deviceID
		receivedState = state
	})

	handler := dm.makeStateChangeHandler("test-device")
	testState := protocol.DeviceState{
		DeviceID:   "test-device",
		DeviceType: "test",
	}
	handler(testState)

	if !callbackCalled {
		t.Error("Callback should have been called")
	}
	if receivedID != "test-device" {
		t.Errorf("Expected deviceID 'test-device', got '%s'", receivedID)
	}
	if receivedState.DeviceID != "test-device" {
		t.Errorf("Expected state DeviceID 'test-device', got '%s'", receivedState.DeviceID)
	}
}

func TestGetDevice(t *testing.T) {
	dm := NewDeviceManager()

	device := dm.GetDevice("nonexistent")
	if device != nil {
		t.Error("Expected nil for non-existent device")
	}
}

func TestGetAllDevices(t *testing.T) {
	dm := NewDeviceManager()

	devices := dm.GetAllDevices()
	if devices == nil {
		t.Error("GetAllDevices should not return nil")
	}
	if len(devices) != 0 {
		t.Errorf("Expected 0 devices, got %d", len(devices))
	}
}

func TestGetDeviceStates(t *testing.T) {
	dm := NewDeviceManager()

	states := dm.GetDeviceStates()
	if states == nil {
		t.Error("GetDeviceStates should not return nil")
	}
	if len(states) != 0 {
		t.Errorf("Expected 0 states, got %d", len(states))
	}
}

func TestStopAll(t *testing.T) {
	dm := NewDeviceManager()

	dm.StopAll()
}

func TestCloseAll(t *testing.T) {
	dm := NewDeviceManager()

	dm.CloseAll()
	if len(dm.devices) != 0 {
		t.Error("CloseAll should clear devices map")
	}
}

func TestStartAll_NoDevices(t *testing.T) {
	dm := NewDeviceManager()

	err := dm.StartAll()
	if err != nil {
		t.Errorf("StartAll with no devices should not error, got: %v", err)
	}
}

func TestRegisterDevices_AllDisabled(t *testing.T) {
	dm := NewDeviceManager()

	disabled := make(map[DeviceType]bool)
	for _, kind := range Kinds {
		disabled[kind.Type] = true
	}

	err := dm.RegisterDevices(DiscoveryConfig{Disabled: disabled})
	if !errors.Is(err, ErrNoSupportedDevices) {
		t.Errorf("RegisterDevices error = %v, want ErrNoSupportedDevices", err)
	}
	if len(dm.devices) != 0 {
		t.Errorf("Expected 0 devices when all disabled, got %d", len(dm.devices))
	}
}

func TestRegisterDevices_RegistersEnabledKindsWithoutHardware(t *testing.T) {
	dm := NewDeviceManager()
	dm.kinds = []Kind{
		{Name: "a", Type: "type_a", New: func() BatteryDevice { return &mockHIDDevice{id: "a"} }},
		{Name: "b", Type: "type_b", New: func() BatteryDevice { return &mockHIDDevice{id: "b"} }},
	}

	if err := dm.RegisterDevices(DiscoveryConfig{Disabled: map[DeviceType]bool{"type_b": true}}); err != nil {
		t.Fatalf("RegisterDevices: %v", err)
	}
	if len(dm.devices) != 1 || dm.GetDevice("a") == nil {
		t.Fatalf("devices = %v, want only a", dm.devices)
	}
}

func TestKindsHaveUniqueNamesAndTypes(t *testing.T) {
	names := map[string]bool{}
	types := map[DeviceType]bool{}
	for _, kind := range Kinds {
		if names[kind.Name] || types[kind.Type] {
			t.Fatalf("duplicate kind %+v", kind)
		}
		names[kind.Name], types[kind.Type] = true, true
		if got, ok := KindByName(kind.Name); !ok || got.Type != kind.Type {
			t.Fatalf("KindByName(%q) = %+v, %v", kind.Name, got, ok)
		}
		if dev := kind.New(); dev.GetType() != kind.Type {
			t.Fatalf("%s constructs type %q, want %q", kind.Name, dev.GetType(), kind.Type)
		}
	}
	if _, ok := KindByName("nope"); ok {
		t.Fatal("KindByName accepted an unknown name")
	}
}

func TestDeviceManager_GetDeviceStates_WithDevices(t *testing.T) {
	dm := NewDeviceManager()

	mockDevice := &mockHIDDevice{
		id:   "test-device",
		name: "Test Device",
		state: protocol.DeviceState{
			DeviceID:    "test-device",
			DeviceType:  "test",
			IsConnected: true,
		},
	}

	dm.mu.Lock()
	dm.devices["test-device"] = mockDevice
	dm.mu.Unlock()

	states := dm.GetDeviceStates()
	if len(states) != 1 {
		t.Errorf("Expected 1 state, got %d", len(states))
	}
	if states["test-device"].DeviceID != "test-device" {
		t.Errorf("Expected DeviceID 'test-device', got '%s'", states["test-device"].DeviceID)
	}
}

type mockHIDDevice struct {
	id        string
	name      string
	state     protocol.DeviceState
	connected bool
}

func (m *mockHIDDevice) GetID() string {
	return m.id
}

func (m *mockHIDDevice) GetName() string {
	return m.name
}

func (m *mockHIDDevice) GetType() DeviceType {
	return DeviceTypeSteelSeriesGameBuds
}

func (m *mockHIDDevice) GetState() protocol.DeviceState {
	return m.state
}

func (m *mockHIDDevice) IsConnected() bool {
	return m.connected
}

func (m *mockHIDDevice) Start() error {
	return nil
}

func (m *mockHIDDevice) Stop() error {
	return nil
}

func (m *mockHIDDevice) Close() error {
	return nil
}

func (m *mockHIDDevice) SetOnStateChange(callback func(protocol.DeviceState)) {
}

// publishOnCloseDevice simulates a poll loop that is mid-publish when Close
// waits for it.
type publishOnCloseDevice struct {
	mockHIDDevice
	onChange func(protocol.DeviceState)
}

func (p *publishOnCloseDevice) SetOnStateChange(cb func(protocol.DeviceState)) { p.onChange = cb }

func (p *publishOnCloseDevice) Close() error {
	p.onChange(protocol.DeviceState{DeviceID: p.id})
	return nil
}

func TestCloseAll_DeviceMayPublishWhileClosing(t *testing.T) {
	dm := NewDeviceManager()
	dm.SetOnStateChange(func(string, protocol.DeviceState) {})
	dev := &publishOnCloseDevice{mockHIDDevice: mockHIDDevice{id: "dev"}}
	dev.SetOnStateChange(dm.makeStateChangeHandler("dev"))
	dm.devices["dev"] = dev

	done := make(chan struct{})
	go func() {
		dm.CloseAll()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("CloseAll deadlocked on a device publishing during Close")
	}
	if len(dm.GetAllDevices()) != 0 {
		t.Fatal("CloseAll should clear devices")
	}
}
