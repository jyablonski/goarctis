package main

import (
	"flag"
	"fmt"
	"log"
	"time"

	"github.com/jyablonski/goarctis/pkg/debuglog"
	"github.com/jyablonski/goarctis/pkg/device"
	"github.com/jyablonski/goarctis/pkg/protocol"
)

func main() {
	duration := flag.Duration("duration", 12*time.Second, "How long to keep polling and printing state changes")
	debug := flag.Bool("debug", true, "Log every request/response frame as hex")
	flag.Parse()

	log.SetFlags(log.Ltime | log.Lmicroseconds)
	debuglog.SetEnabled(*debug)
	fmt.Println("Testing Razer Hammerhead V3 HyperSpeed discovery...")

	path, err := device.FindHammerheadControlPath(device.RealFileSystem{})
	if err != nil {
		fmt.Printf("Dongle not found yet (%v); polling anyway in case it is plugged in.\n", err)
		fmt.Println("  - Expect 1532:0a61 in lsusb")
		fmt.Println("  - Control interface must be interface 03")
	} else {
		fmt.Printf("Control interface: %s\n", path)
	}

	dev := device.NewHammerheadDevice()
	dev.SetOnStateChange(func(s protocol.DeviceState) {
		fmt.Printf("state: connected=%v %s\n", s.IsConnected, s.String())
	})
	if err := dev.Start(); err != nil {
		log.Fatalf("Error starting: %v", err)
	}

	fmt.Printf("Polling every 5s for %v (Ctrl-C to abort)...\n", *duration)
	time.Sleep(*duration)

	if err := dev.Close(); err != nil {
		log.Printf("Error closing: %v", err)
	}
	state := dev.GetState()
	fmt.Printf("final: connected=%v %s\n", state.IsConnected, state.String())
}
