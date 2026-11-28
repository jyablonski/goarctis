package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/getlantern/systray"
	"github.com/jyablonski/goarctis/pkg/debuglog"
	"github.com/jyablonski/goarctis/pkg/device"
	"github.com/jyablonski/goarctis/pkg/docker"
	"github.com/jyablonski/goarctis/pkg/protocol"
	"github.com/jyablonski/goarctis/pkg/selfupdate"
	"github.com/jyablonski/goarctis/pkg/system"
	"github.com/jyablonski/goarctis/pkg/ui"
	"github.com/jyablonski/goarctis/pkg/version"
)

var (
	deviceManager   *device.DeviceManager
	trayManager     *ui.TrayManager
	dockerMonitor   *docker.Monitor
	systemMonitor   *system.Monitor
	disabledDevices map[device.DeviceType]bool
	disableSystem   bool
	gpuGuardConfig  system.GovernorConfig
)

func main() {
	showVersion := flag.Bool("version", false, "Print version and exit")
	doSelfUpdate := flag.Bool("self-update", false, "Update goarctis to the latest release and restart the service")
	disable := flag.String("disable", "", "Comma-separated sources to disable: "+strings.Join(disableNames(), ", "))
	debug := flag.Bool("debug", false, "Log every device report and poll (verbose)")
	// Deprecated per-source flags, kept so existing service units keep working.
	legacyDisable := make(map[string]*bool)
	for _, name := range disableNames() {
		legacyDisable[name] = flag.Bool("disable-"+name, false, "Deprecated: use -disable="+name)
	}
	gpuThermalGuard := flag.Bool("gpu-thermal-guard", false, "Auto-reduce NVIDIA GPU power limit above a temperature threshold (needs root)")
	flag.Parse()

	names, err := parseDisableList(*disable, legacyDisable)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	disabledDevices = make(map[device.DeviceType]bool)
	for _, name := range names {
		if name == "system" {
			disableSystem = true
			continue
		}
		kind, _ := device.KindByName(name)
		disabledDevices[kind.Type] = true
	}
	debuglog.SetEnabled(*debug)

	gpuGuardConfig = system.DefaultGovernorConfig(*gpuThermalGuard)

	if *showVersion {
		fmt.Printf("goarctis version %s\n", version.Version)
		os.Exit(0)
	}

	if *doSelfUpdate {
		if err := selfupdate.Run(); err != nil {
			fmt.Fprintf(os.Stderr, "self-update failed: %v\n", err)
			os.Exit(1)
		}
		os.Exit(0)
	}

	log.SetFlags(log.Ldate | log.Ltime | log.Lshortfile)
	log.Printf("Starting goarctis version %s...", version.Version)

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	go func() {
		<-sigChan
		log.Println("Received interrupt signal, cleaning up...")
		cleanup()
		os.Exit(0)
	}()

	systray.Run(onReady, onExit)
}

func onReady() {
	trayManager = ui.NewTrayManager()
	hiddenTypes := make(map[string]bool, len(disabledDevices))
	for deviceType := range disabledDevices {
		hiddenTypes[string(deviceType)] = true
	}
	trayManager.Initialize(ui.TrayConfig{
		HiddenDeviceTypes: hiddenTypes,
		DisableSystem:     disableSystem,
	})

	deviceManager = device.NewDeviceManager()
	deviceManager.SetOnStateChange(onStateChange)

	if err := deviceManager.RegisterDevices(device.DiscoveryConfig{Disabled: disabledDevices}); err != nil {
		log.Printf("Device monitoring off: %v", err)
		trayManager.SetStatus("Device monitoring disabled")
	} else {
		trayManager.SetStatus("Searching for devices...")
		if err := deviceManager.StartAll(); err != nil {
			log.Printf("Failed to start some devices: %v", err)
		}
	}

	dockerMonitor = docker.NewMonitor(10 * time.Second)
	dockerMonitor.SetOnChange(func(state docker.DockerState) {
		trayManager.UpdateDockerState(state)
	})
	dockerMonitor.Start()

	if !disableSystem {
		systemMonitor = system.NewMonitorWithConfig(system.DefaultPollInterval, gpuGuardConfig)
		systemMonitor.SetOnChange(func(state system.State) {
			trayManager.UpdateSystemState(state)
		})
		systemMonitor.Start()
	}

	go func() {
		runner := &docker.ExecCommandRunner{}
		for range trayManager.DockerStopAllChannel() {
			log.Println("Stopping all Docker containers...")
			stopped, err := docker.StopAllContainers(runner)
			if err != nil {
				log.Printf("Error stopping containers: %v", err)
			} else {
				log.Printf("Stopped %d container(s)", stopped)
			}
		}
	}()

	go func() {
		<-trayManager.QuitChannel()
		log.Println("Quit clicked")
		systray.Quit()
	}()
}

func onStateChange(deviceID string, state protocol.DeviceState) {
	trayManager.UpdateDeviceState(deviceID, state)
}

func cleanup() {
	log.Println("Cleaning up...")

	if dockerMonitor != nil {
		log.Println("Stopping Docker monitor")
		dockerMonitor.Stop()
	}

	if systemMonitor != nil {
		log.Println("Stopping system monitor")
		systemMonitor.Stop()
	}

	if deviceManager != nil {
		log.Println("Closing all devices")
		deviceManager.CloseAll()
	}

	log.Println("Cleanup complete")
}

func onExit() {
	log.Println("onExit called")
	cleanup()
}

func disableNames() []string {
	names := make([]string, 0, len(device.Kinds)+1)
	for _, kind := range device.Kinds {
		names = append(names, kind.Name)
	}
	return append(names, "system")
}

// parseDisableList merges -disable=a,b with the deprecated -disable-<name>
// booleans and rejects unknown names.
func parseDisableList(list string, legacy map[string]*bool) ([]string, error) {
	valid := disableNames()
	seen := make(map[string]bool)
	var names []string
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}

	for _, raw := range strings.Split(list, ",") {
		name := strings.ToLower(strings.TrimSpace(raw))
		if name == "" {
			continue
		}
		if !slices.Contains(valid, name) {
			return nil, fmt.Errorf("unknown -disable value %q (valid: %s)", name, strings.Join(valid, ", "))
		}
		add(name)
	}
	for _, name := range valid {
		if flagValue, ok := legacy[name]; ok && *flagValue {
			add(name)
		}
	}
	return names, nil
}
