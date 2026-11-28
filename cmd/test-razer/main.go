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
	duration := flag.Duration("duration", 8*time.Second, "How long to keep polling and printing state changes")
	flag.Parse()

	log.SetFlags(log.Ltime | log.Lmicroseconds)
	debuglog.SetEnabled(true)
	fmt.Println("Testing Razer (OpenRazer) monitoring...")

	dev := device.NewRazerDevice()
	dev.SetOnStateChange(func(s protocol.DeviceState) {
		fmt.Printf("state: connected=%v %s\n", s.IsConnected, s.String())
	})
	if err := dev.Start(); err != nil {
		log.Fatalf("Error starting: %v", err)
	}

	time.Sleep(*duration)
	if err := dev.Close(); err != nil {
		log.Printf("Error closing: %v", err)
	}

	state := dev.GetState()
	fmt.Printf("final: connected=%v %s\n", state.IsConnected, state.String())
	if !state.IsConnected {
		fmt.Println("\nPossible reasons:")
		fmt.Println("  - OpenRazer daemon not running (systemctl --user status openrazer-daemon)")
		fmt.Println("  - No Razer devices with battery support connected")
	}
}
