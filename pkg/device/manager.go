package device

import (
	"errors"
	"fmt"
	"log"
	"sync"

	"github.com/jyablonski/goarctis/pkg/protocol"
)

var (
	ErrNoSupportedDevices = errors.New("all device integrations are disabled")
	ErrStartAllDevices    = errors.New("failed to start any devices")
)

type DeviceManager struct {
	devices  map[string]BatteryDevice
	kinds    []Kind
	mu       sync.RWMutex
	onChange func(string, protocol.DeviceState)
}

type DiscoveryConfig struct {
	Disabled map[DeviceType]bool
}

func NewDeviceManager() *DeviceManager {
	return &DeviceManager{
		devices: make(map[string]BatteryDevice),
		kinds:   Kinds,
	}
}

func (dm *DeviceManager) SetOnStateChange(callback func(string, protocol.DeviceState)) {
	dm.mu.Lock()
	dm.onChange = callback
	dm.mu.Unlock()
}

// RegisterDevices creates every enabled integration. Devices are registered
// whether or not their hardware is present: each one re-discovers its
// hardware on every poll, so dongles plugged in later are picked up and the
// tray hides devices that are absent.
func (dm *DeviceManager) RegisterDevices(cfg DiscoveryConfig) error {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	for _, kind := range dm.kinds {
		if cfg.Disabled[kind.Type] {
			log.Printf("%s monitoring disabled", kind.Name)
			continue
		}
		dev := kind.New()
		dev.SetOnStateChange(dm.makeStateChangeHandler(dev.GetID()))
		dm.devices[dev.GetID()] = dev
	}

	if len(dm.devices) == 0 {
		return ErrNoSupportedDevices
	}
	return nil
}

func (dm *DeviceManager) makeStateChangeHandler(deviceID string) func(protocol.DeviceState) {
	return func(state protocol.DeviceState) {
		dm.mu.RLock()
		onChange := dm.onChange
		dm.mu.RUnlock()
		if onChange != nil {
			onChange(deviceID, state)
		}
	}
}

func (dm *DeviceManager) StartAll() error {
	dm.mu.RLock()
	defer dm.mu.RUnlock()

	var errs []error
	for deviceID, device := range dm.devices {
		if err := device.Start(); err != nil {
			log.Printf("Failed to start device %s: %v", deviceID, err)
			errs = append(errs, fmt.Errorf("device %s: %w", deviceID, err))
		}
	}

	if len(errs) > 0 && len(errs) == len(dm.devices) {
		return fmt.Errorf("%w: %w", ErrStartAllDevices, errors.Join(errs...))
	}

	return nil
}

func (dm *DeviceManager) StopAll() {
	dm.mu.RLock()
	defer dm.mu.RUnlock()

	for _, device := range dm.devices {
		if err := device.Stop(); err != nil {
			log.Printf("Error stopping device: %v", err)
		}
	}
}

// CloseAll closes devices outside dm.mu: Close waits for each poll loop to
// exit, and a loop mid-publish needs dm.mu (via makeStateChangeHandler).
func (dm *DeviceManager) CloseAll() {
	dm.mu.Lock()
	devices := dm.devices
	dm.devices = make(map[string]BatteryDevice)
	dm.mu.Unlock()

	for _, device := range devices {
		if err := device.Close(); err != nil {
			log.Printf("Error closing device: %v", err)
		}
	}
}

func (dm *DeviceManager) GetDevice(deviceID string) BatteryDevice {
	dm.mu.RLock()
	defer dm.mu.RUnlock()
	return dm.devices[deviceID]
}

func (dm *DeviceManager) GetAllDevices() map[string]BatteryDevice {
	dm.mu.RLock()
	defer dm.mu.RUnlock()

	result := make(map[string]BatteryDevice)
	for k, v := range dm.devices {
		result[k] = v
	}
	return result
}

func (dm *DeviceManager) GetDeviceStates() map[string]protocol.DeviceState {
	dm.mu.RLock()
	defer dm.mu.RUnlock()

	states := make(map[string]protocol.DeviceState)
	for deviceID, device := range dm.devices {
		states[deviceID] = device.GetState()
	}
	return states
}
