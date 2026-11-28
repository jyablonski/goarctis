package ui

import (
	"fmt"

	"github.com/getlantern/systray"
	"github.com/jyablonski/goarctis/pkg/protocol"
)

// deviceSection describes one device type's tray presence. Adding a device
// means adding an entry here; the tray builds and renders sections
// generically from this table.
type deviceSection struct {
	deviceType string
	header     string
	tooltip    string
	// One tooltip per line slot. systray can only hide items, not remove
	// them, so every section pre-allocates a fixed set of lines.
	lineTooltips []string
	visible      func(protocol.DeviceState) bool
	// lines returns one title per slot; "" hides that slot.
	lines     func(protocol.DeviceState) []string
	trayTitle func(protocol.DeviceState) string
	// tooltipText returns this device's part of the tray tooltip, or "".
	tooltipText func(protocol.DeviceState) string
}

// deviceSections is in menu order.
var deviceSections = []deviceSection{
	{
		deviceType:   protocol.DeviceTypeSteelSeriesGameBuds,
		header:       "🎧 GameBuds",
		tooltip:      "SteelSeries Arctis GameBuds",
		lineTooltips: []string{"Left earbud battery", "Right earbud battery", "Charging case battery", "Noise cancellation mode"},
		// The dongle can exist before the earbuds send anything; require real
		// earbud data so an empty "Left: -- / Right: --" section never shows.
		visible: isVisibleGameBudsState,
		lines: func(s protocol.DeviceState) []string {
			// The case is a separate USB device that only reports while
			// plugged in, so its line only shows with a reading.
			caseLine := ""
			if s.DockBattery != nil {
				caseLine = fmt.Sprintf("  %s Case: %d%%", getBatteryIcon(*s.DockBattery), *s.DockBattery)
			}
			return []string{
				"  " + formatGameBudsBattery(s.LeftBattery, s.LeftStatus, "Left"),
				"  " + formatGameBudsBattery(s.RightBattery, s.RightStatus, "Right"),
				caseLine,
				formatANCMenuTitle(s.ANCMode),
			}
		},
		trayTitle: func(s protocol.DeviceState) string {
			if !isVisibleGameBudsState(s) {
				return ""
			}
			return formatTrayBattery("🎧", gameBudsTrayBattery(s), false)
		},
		tooltipText: func(s protocol.DeviceState) string {
			if !isVisibleGameBudsState(s) {
				return ""
			}
			return "GameBuds: " + s.String()
		},
	},
	{
		deviceType:   protocol.DeviceTypeRazer,
		header:       "🖱️ Razer Device",
		tooltip:      "Razer Device",
		lineTooltips: []string{"Battery level", "Charging status", "Razer battery warning"},
		visible:      isConnected,
		lines: func(s protocol.DeviceState) []string {
			if s.Warning != "" {
				return []string{"", "", "  ⚠️ " + s.Warning}
			}
			chargingText := "  Mode: --"
			if s.IsCharging != nil {
				if *s.IsCharging {
					chargingText = "  ⚡ Mode: Charging"
				} else {
					chargingText = "  📡 Mode: Wireless"
				}
			}
			return []string{formatBatteryMenuTitle(s.Battery), chargingText, ""}
		},
		trayTitle: func(s protocol.DeviceState) string {
			if !s.IsConnected || s.Warning != "" || s.Battery == nil {
				return ""
			}
			return formatTrayBattery("🖱️", *s.Battery, false)
		},
		tooltipText: func(s protocol.DeviceState) string {
			if !s.IsConnected || s.Warning != "" {
				return ""
			}
			return "Razer: " + s.String()
		},
	},
	{
		deviceType:   protocol.DeviceTypeHyperXCloudAlpha,
		header:       "🎧 HyperX Cloud Alpha Wireless",
		tooltip:      "HyperX Cloud Alpha Wireless",
		lineTooltips: []string{"Battery level"},
		visible:      isConnected,
		lines: func(s protocol.DeviceState) []string {
			return []string{formatHyperXBatteryMenuTitle(s)}
		},
		trayTitle: func(s protocol.DeviceState) string {
			if !s.IsConnected {
				return ""
			}
			battery := -1
			if s.Battery != nil {
				battery = *s.Battery
			}
			return formatTrayBattery("🎧", battery, s.IsCharging != nil && *s.IsCharging)
		},
		tooltipText: func(s protocol.DeviceState) string {
			if !s.IsConnected {
				return ""
			}
			return "HyperX: " + s.String()
		},
	},
	{
		deviceType:   protocol.DeviceTypeRazerHammerhead,
		header:       "🎧 Hammerhead V3",
		tooltip:      "Razer Hammerhead V3 HyperSpeed",
		lineTooltips: []string{"Left earbud battery", "Right earbud battery", "Noise cancellation mode"},
		// Hidden until the earbuds answer on the HyperSpeed link; a dongle
		// alone reports disconnected.
		visible: isConnected,
		lines: func(s protocol.DeviceState) []string {
			return []string{
				formatEarbudBatteryMenuTitle("Left", s.LeftBattery),
				formatEarbudBatteryMenuTitle("Right", s.RightBattery),
				formatANCMenuTitle(s.ANCMode),
			}
		},
		trayTitle: func(s protocol.DeviceState) string {
			if !s.IsConnected {
				return ""
			}
			return formatTrayBattery("🎧", s.GetPrimaryBattery(), false)
		},
		tooltipText: func(s protocol.DeviceState) string {
			if !s.IsConnected {
				return ""
			}
			return "Hammerhead: " + s.String()
		},
	},
}

// trayTitleOrder is the left-to-right order of battery readouts in the panel.
var trayTitleOrder = []string{
	protocol.DeviceTypeSteelSeriesGameBuds,
	protocol.DeviceTypeHyperXCloudAlpha,
	protocol.DeviceTypeRazerHammerhead,
	protocol.DeviceTypeRazer,
}

func sectionFor(deviceType string) (deviceSection, bool) {
	for _, section := range deviceSections {
		if section.deviceType == deviceType {
			return section, true
		}
	}
	return deviceSection{}, false
}

func isConnected(s protocol.DeviceState) bool {
	return s.IsConnected
}

// sectionMenu holds the pre-allocated menu items for one deviceSection.
type sectionMenu struct {
	spec   deviceSection
	header *systray.MenuItem
	lines  []*systray.MenuItem
}

func newSectionMenu(spec deviceSection) *sectionMenu {
	systray.AddSeparator()
	m := &sectionMenu{spec: spec, header: addDisabledHiddenMenuItem(spec.header, spec.tooltip)}
	for _, tooltip := range spec.lineTooltips {
		m.lines = append(m.lines, addDisabledHiddenMenuItem("  --", tooltip))
	}
	return m
}

func (m *sectionMenu) render(state protocol.DeviceState) {
	if !m.spec.visible(state) {
		m.header.Hide()
		hideMenuItems(m.lines...)
		return
	}

	m.header.Show()
	m.header.Enable()
	titles := m.spec.lines(state)
	for i, item := range m.lines {
		if i >= len(titles) || titles[i] == "" {
			item.Hide()
			continue
		}
		item.SetTitle(titles[i])
		item.Show()
		item.Enable()
	}
}

func deviceTrayTitle(state protocol.DeviceState) string {
	section, ok := sectionFor(state.DeviceType)
	if !ok {
		return ""
	}
	return section.trayTitle(state)
}

func deviceTrayTooltip(state protocol.DeviceState) string {
	section, ok := sectionFor(state.DeviceType)
	if !ok {
		return ""
	}
	return section.tooltipText(state)
}

func isVisibleDeviceMenuState(state protocol.DeviceState) bool {
	section, ok := sectionFor(state.DeviceType)
	return ok && section.visible(state)
}

func formatConnectedStatus(devices map[string]protocol.DeviceState) string {
	count := 0
	for _, state := range devices {
		if isVisibleDeviceMenuState(state) {
			count++
		}
	}
	if count == 0 {
		return "No devices connected"
	}
	return fmt.Sprintf("Connected: %d device(s)", count)
}
