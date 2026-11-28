// Package debuglog gates verbose per-report and per-poll logging behind the
// -debug flag so the journal only carries state changes and errors by default.
package debuglog

import (
	"fmt"
	"log"
	"sync/atomic"
)

var enabled atomic.Bool

func SetEnabled(on bool) {
	enabled.Store(on)
}

// Printf logs with the caller's file:line, not this helper's.
func Printf(format string, args ...any) {
	if enabled.Load() {
		_ = log.Output(2, fmt.Sprintf(format, args...))
	}
}
