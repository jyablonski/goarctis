package device

import (
	"fmt"
	"path/filepath"
	"strings"
)

const (
	razerHIDSysfsDir = "/sys/bus/hid/devices"
	razerVendorID    = "00001532"
)

// Razer products handled by a dedicated non-OpenRazer integration. They must
// not surface as "battery unavailable" warnings or count as OpenRazer-managed
// HID presence.
var razerHIDExcludedProductIDs = []string{
	fmt.Sprintf("%08X", hammerheadProductID),
}

type razerHIDDevice struct {
	ID   string
	Name string
}

// findRazerHIDDevices lists Razer HID devices in sysfs. It tells "OpenRazer is
// broken" apart from "no Razer hardware", which decides between a tray
// warning and hiding the section, and gates daemon restarts.
func findRazerHIDDevices(fs FileSystem) ([]razerHIDDevice, error) {
	entries, err := fs.ReadDir(razerHIDSysfsDir)
	if err != nil {
		return nil, err
	}

	var devices []razerHIDDevice
	seen := make(map[string]struct{})
	for _, entry := range entries {
		deviceDir := filepath.Join(razerHIDSysfsDir, entry.Name())
		uevent, err := fs.ReadFile(filepath.Join(deviceDir, "uevent"))
		if err != nil {
			continue
		}
		upperUevent := strings.ToUpper(string(uevent))
		if !strings.Contains(upperUevent, ":"+razerVendorID+":") || isExcludedRazerHID(upperUevent) {
			continue
		}

		name := parseUeventValue(uevent, "HID_NAME")
		if name == "" {
			name = readTrimmedFile(fs, filepath.Join(deviceDir, "name"))
		}
		uniqueID := parseUeventValue(uevent, "HID_UNIQ")
		if uniqueID == "" {
			uniqueID = parseUeventValue(uevent, "HID_ID")
		}
		if uniqueID == "" {
			uniqueID = entry.Name()
		}
		id := "razer-hid-" + sanitizeDeviceID(uniqueID)
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		devices = append(devices, razerHIDDevice{ID: id, Name: name})
	}

	return devices, nil
}

func isExcludedRazerHID(upperUevent string) bool {
	for _, productID := range razerHIDExcludedProductIDs {
		if strings.Contains(upperUevent, ":"+razerVendorID+":"+productID) {
			return true
		}
	}
	return false
}

func parseUeventValue(data []byte, key string) string {
	prefix := key + "="
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(line, prefix))
		}
	}
	return ""
}

func sanitizeDeviceID(id string) string {
	replacer := strings.NewReplacer(":", "-", ".", "-", " ", "-")
	return replacer.Replace(strings.TrimSpace(id))
}

func readTrimmedFile(fs FileSystem, path string) string {
	data, err := fs.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
