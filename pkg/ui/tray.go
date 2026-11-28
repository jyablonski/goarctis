package ui

import (
	"fmt"
	"log"
	"strings"
	"sync"

	"github.com/getlantern/systray"
	"github.com/jyablonski/goarctis/assets"
	"github.com/jyablonski/goarctis/pkg/docker"
	"github.com/jyablonski/goarctis/pkg/protocol"
	"github.com/jyablonski/goarctis/pkg/system"
	"github.com/jyablonski/goarctis/pkg/version"
)

type TrayConfig struct {
	// HiddenDeviceTypes omits sections for disabled integrations, keyed by
	// protocol device type.
	HiddenDeviceTypes map[string]bool
	DisableSystem     bool
}

type TrayManager struct {
	mStatus *systray.MenuItem
	mQuit   *systray.MenuItem

	sections []*sectionMenu

	dockerMenu    *systray.MenuItem
	dockerStatus  *systray.MenuItem
	dockerStopAll *systray.MenuItem

	systemMenu   *systray.MenuItem
	systemCPU    *systray.MenuItem
	systemPeak   *systray.MenuItem
	systemTemp   *systray.MenuItem
	systemGPU    *systray.MenuItem
	systemMemory *systray.MenuItem

	config TrayConfig

	devices     map[string]protocol.DeviceState
	dockerState docker.DockerState
	systemState system.State
	hasDocker   bool
	hasSystem   bool
	renderCh    chan struct{}
	setTitle    func(string)
	setTooltip  func(string)
	mu          sync.RWMutex
}

type traySnapshot struct {
	devices     map[string]protocol.DeviceState
	dockerState docker.DockerState
	systemState system.State
	hasDocker   bool
	hasSystem   bool
}

func NewTrayManager() *TrayManager {
	return &TrayManager{
		devices:    make(map[string]protocol.DeviceState),
		setTitle:   setTrayTitle,
		setTooltip: systray.SetTooltip,
	}
}

func (t *TrayManager) Initialize(cfg TrayConfig) {
	t.config = cfg
	t.renderCh = make(chan struct{}, 1)

	systray.SetIcon(assets.TrayIconPNG)
	t.setTitle("")
	t.setTooltip("goarctis")

	t.mStatus = systray.AddMenuItem("Initializing...", "Connection status")
	t.mStatus.Disable()

	// Device sections stay hidden until their device reports a visible state.
	for _, spec := range deviceSections {
		if !cfg.HiddenDeviceTypes[spec.deviceType] {
			t.sections = append(t.sections, newSectionMenu(spec))
		}
	}

	if !cfg.DisableSystem {
		systray.AddSeparator()
		t.systemMenu = systray.AddMenuItem("🖥️ System", "System resource utilization")
		t.systemMenu.Disable()
		t.systemCPU = systray.AddMenuItem("  ⚙️ CPU: checking...", "CPU utilization")
		t.systemCPU.Disable()
		t.systemPeak = systray.AddMenuItem("  🔥 CPU Peak: --", "Recent CPU peak")
		t.systemPeak.Disable()
		t.systemPeak.Hide()
		t.systemTemp = systray.AddMenuItem("  🌡️ Temp: checking...", "Temperature sensors")
		t.systemTemp.Disable()
		t.systemTemp.Hide()
		t.systemGPU = systray.AddMenuItem("  🎮 GPU: checking...", "GPU temperature")
		t.systemGPU.Disable()
		t.systemGPU.Hide()
		t.systemMemory = systray.AddMenuItem("  🧠 Memory: checking...", "Memory utilization")
		t.systemMemory.Disable()
	}

	systray.AddSeparator()
	t.dockerMenu = systray.AddMenuItem("🐳 Docker", "Docker container status")
	t.dockerMenu.Disable()
	t.dockerStatus = systray.AddMenuItem("  Containers: checking...", "Running container count")
	t.dockerStatus.Disable()
	t.dockerStopAll = systray.AddMenuItem("  Stop All Containers", "Stop all running Docker containers")
	t.dockerStopAll.Hide()

	systray.AddSeparator()
	t.mQuit = systray.AddMenuItem("Quit", "Quit goarctis")

	go t.renderLoop()
}

func (t *TrayManager) SetStatus(status string) {
	t.mStatus.SetTitle(status)
}

func (t *TrayManager) UpdateDeviceState(deviceID string, state protocol.DeviceState) {
	t.mu.Lock()
	t.devices[deviceID] = state
	t.mu.Unlock()

	log.Printf("State updated for %s: %s", deviceID, state)
	t.requestRender()
}

func addDisabledHiddenMenuItem(title, tooltip string) *systray.MenuItem {
	item := systray.AddMenuItem(title, tooltip)
	item.Disable()
	item.Hide()
	return item
}

func showMenuItems(items ...*systray.MenuItem) {
	for _, item := range items {
		if item != nil {
			item.Show()
		}
	}
}

func hideMenuItems(items ...*systray.MenuItem) {
	for _, item := range items {
		if item != nil {
			item.Hide()
		}
	}
}

func (t *TrayManager) requestRender() {
	if t.renderCh == nil {
		return
	}
	select {
	case t.renderCh <- struct{}{}:
	default:
	}
}

func (t *TrayManager) renderLoop() {
	for range t.renderCh {
		t.render(t.snapshot())
	}
}

func (t *TrayManager) snapshot() traySnapshot {
	t.mu.RLock()
	defer t.mu.RUnlock()

	devices := make(map[string]protocol.DeviceState, len(t.devices))
	for id, state := range t.devices {
		devices[id] = state
	}
	return traySnapshot{
		devices:     devices,
		dockerState: t.dockerState,
		systemState: t.systemState,
		hasDocker:   t.hasDocker,
		hasSystem:   t.hasSystem,
	}
}

func (t *TrayManager) render(snapshot traySnapshot) {
	t.renderDevices(snapshot.devices)
	if snapshot.hasDocker {
		t.renderDocker(snapshot.dockerState)
	}
	if snapshot.hasSystem {
		t.renderSystem(snapshot.systemState)
	}
	t.renderTrayIcon(snapshot)
}

func (t *TrayManager) renderDevices(devices map[string]protocol.DeviceState) {
	for _, section := range t.sections {
		section.render(deviceMenuStateForType(devices, section.spec.deviceType))
	}
	if t.mStatus != nil && len(devices) > 0 {
		t.mStatus.SetTitle(formatConnectedStatus(devices))
	}
}

func deviceMenuStateForType(devices map[string]protocol.DeviceState, deviceType string) protocol.DeviceState {
	var fallback protocol.DeviceState
	for _, state := range devices {
		if state.DeviceType != deviceType {
			continue
		}
		if fallback.DeviceType == "" {
			fallback = state
		}
		if isVisibleDeviceMenuState(state) {
			return state
		}
	}
	if fallback.DeviceType != "" {
		return fallback
	}
	return protocol.DeviceState{DeviceType: deviceType}
}

func (t *TrayManager) renderTrayIcon(snapshot traySnapshot) {
	titleParts := buildTrayTitleParts(snapshot.devices, snapshot.dockerState, snapshot.systemState)
	tooltipParts := buildTrayTooltipParts(snapshot.devices, snapshot.dockerState, snapshot.systemState)

	t.setTitle(strings.Join(titleParts, " "))
	if len(tooltipParts) == 0 {
		t.setTooltip(fmt.Sprintf("No devices connected (v%s)", version.Version))
	} else {
		tooltip := strings.Join(tooltipParts, " | ")
		tooltip += fmt.Sprintf(" (v%s)", version.Version)
		t.setTooltip(tooltip)
	}
}

func buildTrayTitleParts(devices map[string]protocol.DeviceState, dockerState docker.DockerState, systemState system.State) []string {
	var parts []string
	for _, deviceType := range trayTitleOrder {
		if title := deviceTrayTitleForType(devices, deviceType); title != "" {
			parts = append(parts, title)
		}
	}

	if count := dockerState.RunningCount(); count > 0 {
		parts = append(parts, fmt.Sprintf("🐳%d", count))
	}

	if systemState.Available {
		if title := formatSystemTemperatureTitle(systemState); title != "" {
			parts = append(parts, title)
		}
		if systemState.CPUSpiking && systemState.CPUPercent != nil {
			parts = append(parts, formatSystemCPUTitle(*systemState.CPUPercent))
		}
		if systemState.MemoryPercent != nil {
			parts = append(parts, formatSystemMemoryTitle(*systemState.MemoryPercent))
		}
	}
	return parts
}

func deviceTrayTitleForType(devices map[string]protocol.DeviceState, deviceType string) string {
	for _, state := range devices {
		if state.DeviceType != deviceType {
			continue
		}
		if title := deviceTrayTitle(state); title != "" {
			return title
		}
	}
	return ""
}

func buildTrayTooltipParts(devices map[string]protocol.DeviceState, dockerState docker.DockerState, systemState system.State) []string {
	var parts []string
	for _, state := range devices {
		if tooltip := deviceTrayTooltip(state); tooltip != "" {
			parts = append(parts, tooltip)
		}
	}

	if count := dockerState.RunningCount(); count > 0 {
		parts = append(parts, fmt.Sprintf("Docker: %d container(s)", count))
	}

	if systemState.Available {
		if tooltip := formatSystemTooltip(systemState); tooltip != "" {
			parts = append(parts, tooltip)
		}
	}
	return parts
}

func (t *TrayManager) UpdateDockerState(state docker.DockerState) {
	t.mu.Lock()
	t.dockerState = state
	t.hasDocker = true
	t.mu.Unlock()

	log.Printf("Docker state updated: available=%v, containers=%d", state.Available, state.RunningCount())
	t.requestRender()
}

func (t *TrayManager) renderDocker(state docker.DockerState) {
	if t.dockerMenu == nil {
		return
	}

	if !state.Available {
		t.dockerMenu.SetTitle("🐳 Docker (unavailable)")
		t.dockerStatus.SetTitle("  Docker not running")
		t.dockerStopAll.Hide()
		return
	}

	count := state.RunningCount()
	if count == 0 {
		t.dockerMenu.SetTitle("🐳 Docker")
		t.dockerStatus.SetTitle("  No containers running")
		t.dockerStopAll.Hide()
	} else {
		t.dockerMenu.SetTitle(fmt.Sprintf("🐳 Docker (%d running)", count))
		names := make([]string, 0, len(state.Containers))
		for _, c := range state.Containers {
			names = append(names, c.Name)
		}
		t.dockerStatus.SetTitle(fmt.Sprintf("  Running: %s", joinNames(names, 3)))
		t.dockerStopAll.Show()
		t.dockerStopAll.Enable()
	}
}

func (t *TrayManager) UpdateSystemState(state system.State) {
	t.mu.Lock()
	t.systemState = state
	t.hasSystem = true
	t.mu.Unlock()

	log.Printf("System state updated: cpu=%s, memory=%s, max_temp=%s, gpu_temp=%s",
		formatOptionalPercent(state.CPUPercent),
		formatOptionalPercent(state.MemoryPercent),
		formatOptionalTemp(state.MaxSystemTempC),
		formatOptionalTemp(state.MaxGPUTempC))
	t.requestRender()
}

func (t *TrayManager) renderSystem(state system.State) {
	if t.systemMenu == nil {
		return
	}

	if !state.Available {
		t.systemMenu.SetTitle("🖥️ System (unavailable)")
		t.systemCPU.SetTitle("  ⚙️ CPU: unavailable")
		t.systemMemory.SetTitle("  🧠 Memory: unavailable")
		t.systemPeak.Hide()
		t.systemTemp.Hide()
		t.systemGPU.Hide()
		return
	}

	t.systemMenu.SetTitle("🖥️ System")
	t.systemCPU.SetTitle(formatSystemCPUMenuTitle(state))
	t.systemMemory.SetTitle(formatSystemMemoryMenuTitle(state))

	if state.CPUPeakPercent == nil {
		t.systemPeak.Hide()
	} else {
		t.systemPeak.SetTitle(formatSystemPeakMenuTitle(state))
		t.systemPeak.Show()
		t.systemPeak.Enable()
	}

	if state.MaxCPUTempC == nil && state.MaxGPUTempC == nil && state.MaxSystemTempC == nil {
		t.systemTemp.Hide()
	} else {
		t.systemTemp.SetTitle(formatSystemTempMenuTitle(state))
		t.systemTemp.Show()
		t.systemTemp.Enable()
	}

	if len(state.GPUs) == 0 {
		t.systemGPU.Hide()
	} else {
		t.systemGPU.SetTitle(formatSystemGPUMenuTitle(state.GPUs))
		t.systemGPU.Show()
		t.systemGPU.Enable()
	}
}

func (t *TrayManager) DockerStopAllChannel() <-chan struct{} {
	return t.dockerStopAll.ClickedCh
}

func joinNames(names []string, max int) string {
	if len(names) <= max {
		return strings.Join(names, ", ")
	}
	return fmt.Sprintf("%s +%d more", strings.Join(names[:max], ", "), len(names)-max)
}

func isVisibleGameBudsState(state protocol.DeviceState) bool {
	return state.IsConnected && (state.LeftBattery != nil || state.RightBattery != nil ||
		state.LeftStatus != nil || state.RightStatus != nil || state.ANCMode != nil ||
		state.DockBattery != nil)
}

func gameBudsTrayBattery(state protocol.DeviceState) int {
	validBatteries := make([]int, 0, 2)
	allBatteries := make([]int, 0, 2)

	collectEarbudBattery(&validBatteries, &allBatteries, state.LeftBattery, state.LeftStatus)
	collectEarbudBattery(&validBatteries, &allBatteries, state.RightBattery, state.RightStatus)

	if len(validBatteries) > 0 {
		return lowestBattery(validBatteries)
	}
	return lowestBattery(allBatteries)
}

func collectEarbudBattery(validBatteries, allBatteries *[]int, battery *int, status *protocol.EarbudStatus) {
	if battery == nil || *battery <= 0 {
		return
	}

	*allBatteries = append(*allBatteries, *battery)
	if status != nil && *status != protocol.StatusInCase {
		*validBatteries = append(*validBatteries, *battery)
	}
}

func lowestBattery(batteries []int) int {
	if len(batteries) == 0 {
		return -1
	}

	lowest := batteries[0]
	for _, battery := range batteries[1:] {
		if battery < lowest {
			lowest = battery
		}
	}
	return lowest
}

func formatBatteryMenuTitle(battery *int) string {
	if battery == nil {
		return "  Battery: --"
	}
	return fmt.Sprintf("  %s Battery: %d%%", getBatteryIcon(*battery), *battery)
}

func formatHyperXBatteryMenuTitle(state protocol.DeviceState) string {
	if state.IsCharging != nil && *state.IsCharging && state.Battery == nil {
		return "  ⚡ Battery: Charging"
	}
	return formatBatteryMenuTitle(state.Battery)
}

func formatEarbudBatteryMenuTitle(side string, battery *int) string {
	if battery == nil {
		return fmt.Sprintf("  🎧 %s: --", side)
	}
	return fmt.Sprintf("  %s %s: %d%%", getBatteryIcon(*battery), side, *battery)
}

func formatANCMenuTitle(mode *protocol.ANCMode) string {
	if mode == nil {
		return "  ANC: Unknown"
	}
	return fmt.Sprintf("  %s ANC: %s", getANCIcon(*mode), mode.String())
}

func formatTrayBattery(icon string, battery int, charging bool) string {
	switch {
	case battery >= 0:
		if icon == "" {
			return fmt.Sprintf("%d%%", battery)
		}
		return fmt.Sprintf("%s%d%%", icon, battery)
	case charging:
		return icon + "⚡"
	default:
		return ""
	}
}

func formatSystemCPUMenuTitle(state system.State) string {
	if state.CPUPercent == nil {
		return "  ⚙️ CPU: --"
	}
	icon := "⚙️"
	if state.CPUSpiking {
		icon = "🔥"
	}
	return fmt.Sprintf("  %s CPU: %d%%", icon, *state.CPUPercent)
}

func formatSystemPeakMenuTitle(state system.State) string {
	if state.CPUPeakPercent == nil {
		return "  🔥 CPU Peak: --"
	}
	return fmt.Sprintf("  🔥 CPU Peak: %d%% last 60s", *state.CPUPeakPercent)
}

func formatSystemMemoryMenuTitle(state system.State) string {
	if state.MemoryPercent == nil {
		return "  🧠 Memory: --"
	}
	if state.MemoryTotalBytes == 0 {
		return fmt.Sprintf("  🧠 Memory: %d%%", *state.MemoryPercent)
	}
	return fmt.Sprintf("  🧠 Memory: %d%% (%s / %s)",
		*state.MemoryPercent,
		formatBytes(state.MemoryUsedBytes),
		formatBytes(state.MemoryTotalBytes),
	)
}

func formatSystemTempMenuTitle(state system.State) string {
	var parts []string
	if state.MaxCPUTempC != nil {
		parts = append(parts, fmt.Sprintf("CPU %s", formatTempC(*state.MaxCPUTempC)))
	}
	if state.MaxGPUTempC != nil {
		parts = append(parts, fmt.Sprintf("GPU %s", formatTempC(*state.MaxGPUTempC)))
	}
	if state.MaxSystemTempC != nil {
		parts = append(parts, fmt.Sprintf("Max %s", formatTempC(*state.MaxSystemTempC)))
	}
	if len(parts) == 0 {
		return "  🌡️ Temp: --"
	}
	return "  🌡️ Temp: " + strings.Join(parts, " / ")
}

func formatSystemGPUMenuTitle(gpus []system.GPUStats) string {
	if len(gpus) == 0 {
		return "  🎮 GPU: --"
	}
	parts := make([]string, 0, len(gpus))
	for _, gpu := range gpus {
		parts = append(parts, formatGPUCompact(gpu))
	}
	return "  🎮 GPU: " + joinNames(parts, 2)
}

func formatGPUCompact(gpu system.GPUStats) string {
	name := gpu.Name
	if name == "" {
		name = fmt.Sprintf("GPU %d", gpu.Index)
	}

	var details []string
	if gpu.TemperatureC != nil {
		details = append(details, formatTempC(*gpu.TemperatureC))
	}
	if gpu.UtilizationPct != nil {
		details = append(details, fmt.Sprintf("%d%%", *gpu.UtilizationPct))
	}
	if gpu.MemoryUsedBytes != nil && gpu.MemoryTotalBytes != nil {
		details = append(details, fmt.Sprintf("%s/%s VRAM",
			formatBytes(*gpu.MemoryUsedBytes),
			formatBytes(*gpu.MemoryTotalBytes)))
	}
	if gpu.PowerDrawW != nil {
		details = append(details, fmt.Sprintf("%.0fW", *gpu.PowerDrawW))
	}
	if gpu.FanSpeedPct != nil {
		details = append(details, fmt.Sprintf("fan %d%%", *gpu.FanSpeedPct))
	}
	if gpu.GraphicsClockMHz != nil && gpu.MemoryClockMHz != nil {
		details = append(details, fmt.Sprintf("%d/%d MHz", *gpu.GraphicsClockMHz, *gpu.MemoryClockMHz))
	}
	if gpu.PState != "" {
		details = append(details, gpu.PState)
	}
	if len(details) == 0 {
		details = append(details, "--")
	}

	return fmt.Sprintf("%s %s", name, strings.Join(details, " "))
}

func formatSystemCPUTitle(percent int) string {
	return fmt.Sprintf("🔥%d%%", percent)
}

func formatSystemMemoryTitle(percent int) string {
	return fmt.Sprintf("🧠%d%%", percent)
}

func formatSystemTemperatureTitle(state system.State) string {
	switch {
	case state.HotGPUTempC != nil:
		return fmt.Sprintf("🎮%s", formatTempC(*state.HotGPUTempC))
	case state.HotCPUTempC != nil:
		return fmt.Sprintf("🌡️%s", formatTempC(*state.HotCPUTempC))
	case state.HotSystemTempC != nil:
		return fmt.Sprintf("🌡️%s", formatTempC(*state.HotSystemTempC))
	default:
		return ""
	}
}

func formatSystemTooltip(state system.State) string {
	var parts []string
	if state.CPUPercent != nil {
		cpu := fmt.Sprintf("CPU: %d%%", *state.CPUPercent)
		if state.CPUSpiking {
			cpu += " spiking"
		}
		parts = append(parts, cpu)
	}
	if state.MemoryPercent != nil {
		parts = append(parts, fmt.Sprintf("Memory: %d%%", *state.MemoryPercent))
	}
	if state.MaxCPUTempC != nil {
		parts = append(parts, fmt.Sprintf("CPU temp: %s", formatTempC(*state.MaxCPUTempC)))
	}
	if state.MaxGPUTempC != nil {
		parts = append(parts, fmt.Sprintf("GPU temp: %s", formatTempC(*state.MaxGPUTempC)))
	}
	if state.MaxSystemTempC != nil {
		parts = append(parts, fmt.Sprintf("Max temp: %s", formatTempC(*state.MaxSystemTempC)))
	}
	if len(parts) == 0 {
		return ""
	}
	return "System: " + strings.Join(parts, ", ")
}

func formatTempC(temp float64) string {
	return fmt.Sprintf("%.0f°C", temp)
}

func formatBytes(bytes uint64) string {
	const gib = 1024 * 1024 * 1024
	return fmt.Sprintf("%.1f GiB", float64(bytes)/gib)
}

func formatOptionalPercent(percent *int) string {
	if percent == nil {
		return "--"
	}
	return fmt.Sprintf("%d%%", *percent)
}

func formatOptionalTemp(temp *float64) string {
	if temp == nil {
		return "--"
	}
	return formatTempC(*temp)
}

func formatGameBudsBattery(battery *int, status *protocol.EarbudStatus, side string) string {
	if battery == nil && status == nil {
		return fmt.Sprintf("🎧 %s: --", side)
	}

	batteryVal := 0
	if battery != nil {
		batteryVal = *battery
	}

	if status == nil {
		if batteryVal > 0 {
			return fmt.Sprintf("%s %s: %d%%", getBatteryIcon(batteryVal), side, batteryVal)
		}
		return fmt.Sprintf("🎧 %s: --", side)
	}

	statusVal := *status
	switch statusVal {
	case protocol.StatusInCase:
		if batteryVal > 0 {
			return fmt.Sprintf("🔋 %s: %d%% - Charging", side, batteryVal)
		}
		return fmt.Sprintf("📦 %s: In Case", side)
	case protocol.StatusOut:
		if batteryVal > 0 {
			return fmt.Sprintf("%s %s: %d%% - Out", getBatteryIcon(batteryVal), side, batteryVal)
		}
		return fmt.Sprintf("🎧 %s: Out", side)
	case protocol.StatusWorn:
		if batteryVal > 0 {
			return fmt.Sprintf("%s %s: %d%% - Wearing", getBatteryIcon(batteryVal), side, batteryVal)
		}
		return fmt.Sprintf("👂 %s: Wearing", side)
	default:
		if batteryVal > 0 {
			return fmt.Sprintf("%s %s: %d%%", getBatteryIcon(batteryVal), side, batteryVal)
		}
		return fmt.Sprintf("🎧 %s: --", side)
	}
}

func (t *TrayManager) QuitChannel() <-chan struct{} {
	return t.mQuit.ClickedCh
}

func getBatteryIcon(level int) string {
	switch {
	case level >= 80:
		return "🔋"
	case level >= 50:
		return "🔋"
	case level >= 20:
		return "🪫"
	case level > 0:
		return "🪫"
	default:
		return "❓"
	}
}

func getANCIcon(mode protocol.ANCMode) string {
	switch mode {
	case protocol.ANCActive:
		return "🔇"
	case protocol.ANCTransparency:
		return "👂"
	case protocol.ANCOff:
		return "🔊"
	default:
		return "🎧"
	}
}
