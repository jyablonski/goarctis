# AGENTS.md

Guidance for coding agents working in this repository.

## Project Overview

`goarctis` is a Linux system tray app for monitoring wireless peripheral battery state and Docker container counts. It currently supports:

- SteelSeries Arctis GameBuds via hidraw input/feature reports.
- HyperX Cloud Alpha Wireless via hidraw request/response polling.
- Razer devices via OpenRazer D-Bus.
- Razer Hammerhead V3 HyperSpeed via hidraw feature reports (no OpenRazer support).
- Docker container counts via the Docker CLI.

The app is Linux-focused. Hardware behavior is often empirical, so preserve comments that document protocol quirks, device timing, permissions, or Linux hidraw behavior.

## Main Packages

- `cmd/goarctis`: application entry point, flags, systray wiring, shutdown.
- `cmd/test-razer`: runs the Razer poller briefly with debug logging.
- `cmd/test-hammerhead`: Hammerhead discovery/poll probe that logs raw frames.
- `pkg/device`: device integrations. `poller.go` holds the shared `PolledDevice` lifecycle; each device is a `pollSource`; `interface.go` lists every integration in `Kinds`.
- `pkg/protocol`: shared device state and GameBuds HID report parsing.
- `pkg/ui`: systray menu rendering. Per-device sections (header, lines, visibility, title, tooltip) are table-driven in `device_sections.go`.
- `pkg/debuglog`: `-debug`-gated verbose logging shared by `device` and `protocol`.
- `pkg/docker`: Docker polling and stop-all action.
- `pkg/selfupdate`: GitHub release self-update flow.
- `pkg/version`: build-time version injection.

## Common Commands

- `make build`: build `bin/goarctis` with ldflags version injection.
- `make build-test`: build `bin/goarctis-test` for local manual testing.
- `make run`: run the app locally.
- `make test`: run package tests with coverage through `gotestsum`.
- `go test ./...`: acceptable fallback and CI sanity check.
- `make quality`: run the Go Quality CI checks locally (gofmt -s, golangci-lint, deadcode) with CI-pinned tool and Go versions. Run before handing off changes; `go vet` alone misses errcheck/unused.
- `make install-hooks`: install the pre-commit hook, which runs `make quality` on commits touching Go files.
- `make test-razer`: run the Razer discovery utility.
- `make test-hammerhead`: run the Hammerhead probe (`ARGS="-duration 60s"`).
- `make deps`: download and tidy modules.

Building or running the tray app requires Linux GTK/AppIndicator development libraries. Some tests use injected fakes and should not require physical devices.

## Coding Guidelines

- Keep changes scoped to the device, protocol, UI, or support package involved.
- Prefer existing helpers and interfaces over new abstractions.
- Use `protocol.DeviceState.Equal` for state-change comparisons; do not compare `DeviceState` structs directly because optional fields are pointers.
- Avoid duplicating VID/PID hidraw scanning. Use `findHIDRawDevices`.
- Keep tray section visibility rules centralized in `pkg/ui/device_sections.go`.
- New devices: implement `pollSource` (`Poll(ctx)` + `Close()`), construct with `newPolledDevice`, add a `Kinds` entry, and add a `deviceSections` entry plus `trayTitleOrder`. Don't hand-roll state/callback/ticker lifecycles.
- Sources own their transport: open lazily in `Poll`, drop it on I/O errors (unplug), and return a disconnected state while absent. Devices are registered at startup whether or not hardware is present; hot-plug depends on this.
- Use `presenceLog` for found/lost messages and `debuglog.Printf` for per-poll or per-report detail, so the journal stays quiet while a device is absent.
- Keep comments sparse. Retain comments that explain hardware quirks, protocol assumptions, Linux behavior, concurrency decisions, or safety constraints. Remove comments that only narrate obvious code.
- Do not replace structured parsing or syscall/D-Bus behavior with ad hoc string tricks unless the surrounding code already uses that pattern.
- Do not introduce non-ASCII text unless the file already uses it or the UI text intentionally needs icons.
- Keep callbacks outside mutex critical sections; copy the callback and state while locked, then invoke it after unlocking.
- Make `Start`, `Stop`, and `Close` lifecycle methods idempotent and ensure every ticker, goroutine, transport, file, and D-Bus connection has a shutdown path.
- Bound external I/O with timeouts or interruptible reads; do not add polling or shutdown paths that can block indefinitely. Honor the `ctx` passed to `Poll` (use `sleepCtx`, `CallWithContext`, `exec.CommandContext`).
- Put shell commands, HTTP calls, D-Bus operations, and hardware transports behind narrow seams when adding behavior so tests can use fakes.
- Validate protocol/report lengths and sentinel values before indexing or converting bytes; return contextual errors for malformed input.
- Wrap errors with the operation and preserve sentinel identity for `errors.Is`/`errors.As`; isolate unavoidable vendor error-string matching in helpers.
- When changing stateful or concurrent code, run the focused package tests and `go test -race` in addition to `go test ./...`.

## Device-Specific Notes

### GameBuds

- Implemented in `pkg/device/hidraw.go` and `pkg/protocol/handler.go`.
- One read goroutine per interface plus the poll share a `protocol.Handler`; it is mutex-protected and `GetState` returns deep copies. Each reconnect builds a fresh session and handler so no stale earbud state survives.
- The dongle may exist before earbuds send useful state. UI should avoid showing a stale/empty GameBuds section until real earbud data arrives.
- Some systems require opening hidraw nodes read-write for feature reports.
- Input reports may be event-driven rather than continuously polling.

### HyperX

- Implemented in `pkg/device/hyperx.go`.
- Uses a three-round HID protocol: online, charging, battery.
- Draining stale reports and retrying header mismatches are important; unsolicited input reports can arrive between request and response.
- A present dongle with headset powered off/out of range is treated as disconnected in the tray.

### Razer

- Implemented in `pkg/device/openrazer.go`.
- One polled device tracks the first battery-reporting OpenRazer device and rebinds across wireless/wired swaps by mode-suffix-stripped model name (serials change; receivers can report `UNKNOWN_...` placeholders).
- D-Bus is behind `openRazerClient`; tests use `fakeOpenRazer`. Every call has a timeout.
- The daemon is restarted at most once per unhealthy episode, only while Razer HID hardware is present in sysfs (`razer_hid.go`) and OpenRazer is unreachable or listing nothing for `razerMissingPollsBeforeRestart` polls.
- Treat `isCharging` failures as wireless/not charging unless evidence says otherwise.

### Hammerhead V3 HyperSpeed

- Implemented in `pkg/device/hammerhead.go`; dongle `1532:0A61`, control channel on hidraw interface 3 only.
- 64-byte feature reports (report ID 2) via `HIDIOCSFEATURE`/`HIDIOCGFEATURE`, not output writes. Replies must match transaction, class, and command ID; all-zero replies mean the earbuds are unreachable.
- Protocol derived from Razer's Synapse middleware and github.com/abdooay/hammerhead-control. Battery (`07/80`) is from static analysis; ANC and connection reads were confirmed on hardware by that project.
- Excluded from the Razer sysfs presence check (`razer_hid.go`, `razerHIDExcludedProductIDs`) so it never triggers OpenRazer warnings or daemon restarts.
- Dongle present with no HyperSpeed earbud link (asleep, docked, Bluetooth) is treated as disconnected.

### Docker

- Implemented in `pkg/docker/monitor.go`.
- Uses `docker ps --format` for structured container data.
- Keep command execution behind `CommandRunner` so tests can fake Docker.

## Testing Expectations

- Add tests for new protocol parsing, state transitions, or device discovery.
- Use injected filesystems/transports/runners rather than requiring hardware.
- For tray changes, test formatting and state selection helpers without requiring systray initialization.
- Run `go test ./...` before handing off changes. If the sandbox blocks Go's build cache, rerun with the normal cache when allowed.

## Release And Versioning

- `pkg/version.Version` is set by Makefile ldflags.
- `make release VERSION=vX.Y.Z` creates and pushes an annotated tag.
- Self-update expects GitHub release assets named `goarctis-GOOS-GOARCH`.
