package device

import (
	"context"
	"fmt"
	"io"
	"log"
	"sync"
	"time"

	"github.com/jyablonski/goarctis/pkg/debuglog"
	"github.com/jyablonski/goarctis/pkg/protocol"
)

// pollSource is the device-specific half of a PolledDevice. Poll and Close
// are only ever called from the poll goroutine (Close after it exits), so
// sources need no locking for their own fields.
//
// Sources own their transport: open it lazily inside Poll and drop it on I/O
// errors, so an unplugged device is rediscovered on a later poll. This is
// what makes every device hot-pluggable.
type pollSource interface {
	Poll(ctx context.Context) protocol.DeviceState
	Close() error
}

// asyncSource is implemented by sources that also receive state between polls
// (e.g. GameBuds input reports). They call notify (from any goroutine) when
// state changes, and the device re-reads Current. Publishing a re-read
// instead of a snapshot is what keeps an older poll result from landing
// after a newer report.
type asyncSource interface {
	setNotifier(notify func())
	Current() protocol.DeviceState
}

// PolledDevice runs a pollSource on a fixed interval and implements
// BatteryDevice: state storage, change callbacks, and an idempotent
// Start/Stop/Close lifecycle.
type PolledDevice struct {
	id          string
	name        string
	deviceType  DeviceType
	interval    time.Duration
	pollTimeout time.Duration
	source      pollSource

	mu    sync.Mutex
	state protocol.DeviceState
	// publishMu orders publishes from the poll loop and async notifications.
	// It is held across the callback (unlike mu), so a callback must never
	// publish to this same device.
	publishMu sync.Mutex
	onChange  func(protocol.DeviceState)
	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	started   bool
	closed    bool
}

func newPolledDevice(id, name string, deviceType DeviceType, interval, pollTimeout time.Duration, source pollSource) *PolledDevice {
	ctx, cancel := context.WithCancel(context.Background())
	d := &PolledDevice{
		id:          id,
		name:        name,
		deviceType:  deviceType,
		interval:    interval,
		pollTimeout: pollTimeout,
		source:      source,
		state:       protocol.DeviceState{DeviceID: id, DeviceType: string(deviceType)},
		ctx:         ctx,
		cancel:      cancel,
	}
	if async, ok := source.(asyncSource); ok {
		async.setNotifier(func() { d.publishLatest(async.Current) })
	}
	return d
}

func (d *PolledDevice) GetID() string { return d.id }

func (d *PolledDevice) GetName() string { return d.name }

func (d *PolledDevice) GetType() DeviceType { return d.deviceType }

func (d *PolledDevice) GetState() protocol.DeviceState {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state
}

func (d *PolledDevice) IsConnected() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.state.IsConnected
}

func (d *PolledDevice) SetOnStateChange(callback func(protocol.DeviceState)) {
	d.mu.Lock()
	d.onChange = callback
	d.mu.Unlock()
}

// Start launches the poll loop. It is a no-op if already started or after
// Stop/Close; a stopped device cannot be restarted.
func (d *PolledDevice) Start() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.started || d.ctx.Err() != nil {
		return nil
	}
	d.started = true
	d.done = make(chan struct{})
	go d.loop(d.done)
	return nil
}

func (d *PolledDevice) Stop() error {
	d.cancel()
	return nil
}

// Close stops the loop and waits for it to exit before closing the source, so
// an in-flight poll never touches a closed (or reused) file descriptor.
func (d *PolledDevice) Close() error {
	d.cancel()

	d.mu.Lock()
	done := d.done
	alreadyClosed := d.closed
	d.closed = true
	d.mu.Unlock()

	if done != nil {
		<-done
	}
	if alreadyClosed {
		return nil
	}
	return d.source.Close()
}

func (d *PolledDevice) loop(done chan struct{}) {
	defer close(done)

	// Poll immediately so the tray populates without waiting a full interval.
	d.pollOnce()

	ticker := time.NewTicker(d.interval)
	defer ticker.Stop()

	for {
		select {
		case <-d.ctx.Done():
			return
		case <-ticker.C:
			d.pollOnce()
		}
	}
}

func (d *PolledDevice) pollOnce() {
	ctx, cancel := context.WithTimeout(d.ctx, d.pollTimeout)
	state := d.source.Poll(ctx)
	cancel()
	// A poll interrupted by shutdown returns a partial state; don't publish it.
	if d.ctx.Err() != nil {
		return
	}
	if async, ok := d.source.(asyncSource); ok {
		d.publishLatest(async.Current)
		return
	}
	d.publishLatest(func() protocol.DeviceState { return state })
}

func (d *PolledDevice) publishLatest(read func() protocol.DeviceState) {
	d.publishMu.Lock()
	defer d.publishMu.Unlock()

	state := read()
	state.DeviceID = d.id
	state.DeviceType = string(d.deviceType)

	d.mu.Lock()
	changed := !d.state.Equal(state)
	d.state = state
	onChange := d.onChange
	d.mu.Unlock()

	if changed && onChange != nil {
		onChange(state)
	}
}

// reopenable is a hardware handle opened on demand and dropped after I/O
// errors, so the next poll rediscovers unplugged (or replugged) hardware.
type reopenable[T io.Closer] struct {
	presence presenceLog
	// open finds and opens the device, returning a description for logs.
	open   func() (T, string, error)
	handle T
	isOpen bool
}

// get returns the open handle, finding and opening the device if needed. It
// returns false while the device is absent.
func (r *reopenable[T]) get() (T, bool) {
	if r.isOpen {
		return r.handle, true
	}
	handle, detail, err := r.open()
	if err != nil {
		r.presence.missing(err)
		var zero T
		return zero, false
	}
	r.set(handle)
	r.presence.found(detail)
	return handle, true
}

func (r *reopenable[T]) set(handle T) {
	r.handle, r.isOpen = handle, true
}

// drop closes the handle after a transport failure (typically ENODEV after
// unplug).
func (r *reopenable[T]) drop(cause error) {
	if r.isOpen {
		if err := r.handle.Close(); err != nil {
			debuglog.Printf("%s: close after failure: %v", r.presence.name, err)
		}
		r.reset()
	}
	r.presence.missing(cause)
}

func (r *reopenable[T]) Close() error {
	if !r.isOpen {
		return nil
	}
	err := r.handle.Close()
	r.reset()
	return err
}

func (r *reopenable[T]) reset() {
	var zero T
	r.handle, r.isOpen = zero, false
}

// presenceLog logs hardware appearing and disappearing once per transition
// instead of on every poll while a device is absent.
type presenceLog struct {
	name    string
	known   bool
	present bool
}

func (p *presenceLog) found(detail string) {
	if p.known && p.present {
		return
	}
	p.known, p.present = true, true
	_ = log.Output(2, fmt.Sprintf("%s: found %s", p.name, detail))
}

func (p *presenceLog) missing(err error) {
	if p.known && !p.present {
		return
	}
	wasPresent := p.known && p.present
	p.known, p.present = true, false
	if wasPresent {
		_ = log.Output(2, fmt.Sprintf("%s: lost device: %v", p.name, err))
		return
	}
	_ = log.Output(2, fmt.Sprintf("%s: not available (%v); will keep checking", p.name, err))
}

// sleepCtx waits for d or until ctx is done. Returns false if interrupted.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
