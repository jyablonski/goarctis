package device

import "github.com/jyablonski/goarctis/pkg/protocol"

type DeviceType string

const (
	DeviceTypeSteelSeriesGameBuds DeviceType = protocol.DeviceTypeSteelSeriesGameBuds
	DeviceTypeRazer               DeviceType = protocol.DeviceTypeRazer
	DeviceTypeHyperXCloudAlpha    DeviceType = protocol.DeviceTypeHyperXCloudAlpha
	DeviceTypeRazerHammerhead     DeviceType = protocol.DeviceTypeRazerHammerhead
)

type BatteryDevice interface {
	GetID() string

	GetName() string

	GetType() DeviceType

	GetState() protocol.DeviceState

	IsConnected() bool

	Start() error

	Stop() error

	Close() error

	SetOnStateChange(callback func(protocol.DeviceState))
}

// Kind is one device integration. Name is what -disable accepts.
type Kind struct {
	Name string
	Type DeviceType
	New  func() BatteryDevice
}

// Kinds lists every integration in registration order.
var Kinds = []Kind{
	{Name: "gamebuds", Type: DeviceTypeSteelSeriesGameBuds, New: func() BatteryDevice { return NewGameBudsDevice() }},
	{Name: "hyperx", Type: DeviceTypeHyperXCloudAlpha, New: func() BatteryDevice { return NewHyperXDevice() }},
	{Name: "hammerhead", Type: DeviceTypeRazerHammerhead, New: func() BatteryDevice { return NewHammerheadDevice() }},
	{Name: "razer", Type: DeviceTypeRazer, New: func() BatteryDevice { return NewRazerDevice() }},
}

func KindByName(name string) (Kind, bool) {
	for _, kind := range Kinds {
		if kind.Name == name {
			return kind, true
		}
	}
	return Kind{}, false
}
