package device

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jyablonski/goarctis/pkg/protocol"
)

type fakePollSource struct {
	mu        sync.Mutex
	states    []protocol.DeviceState
	polls     int
	closes    int
	inPoll    atomic.Bool
	block     chan struct{} // when set, Poll blocks until ctx is done
	closeErr  error
	sawCancel atomic.Bool
}

func (f *fakePollSource) Poll(ctx context.Context) protocol.DeviceState {
	f.inPoll.Store(true)
	defer f.inPoll.Store(false)
	if f.block != nil {
		close(f.block)
		<-ctx.Done()
		f.sawCancel.Store(true)
		return protocol.DeviceState{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.polls++
	if len(f.states) == 0 {
		return protocol.DeviceState{}
	}
	state := f.states[0]
	if len(f.states) > 1 {
		f.states = f.states[1:]
	}
	return state
}

func (f *fakePollSource) Close() error {
	if f.inPoll.Load() {
		panic("source closed while a poll was in flight")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	return f.closeErr
}

func connectedWithBattery(level int) protocol.DeviceState {
	return protocol.DeviceState{IsConnected: true, Battery: &level}
}

func TestPolledDevice_PublishesOnlyChanges(t *testing.T) {
	src := &fakePollSource{states: []protocol.DeviceState{connectedWithBattery(50), connectedWithBattery(50), connectedWithBattery(40)}}
	d := newPolledDevice("id", "name", "kind", time.Hour, time.Second, src)

	var got []protocol.DeviceState
	d.SetOnStateChange(func(s protocol.DeviceState) { got = append(got, s) })

	d.pollOnce()
	d.pollOnce()
	d.pollOnce()

	if len(got) != 2 {
		t.Fatalf("callbacks = %d, want 2 (unchanged poll must not fire)", len(got))
	}
	if got[0].DeviceID != "id" || got[0].DeviceType != "kind" {
		t.Fatalf("state not stamped with id/type: %+v", got[0])
	}
	if *got[1].Battery != 40 {
		t.Fatalf("second state battery = %d, want 40", *got[1].Battery)
	}
}

func TestPolledDevice_InitialStateIsDisconnected(t *testing.T) {
	d := newPolledDevice("id", "name", "kind", time.Hour, time.Second, &fakePollSource{})
	if d.IsConnected() {
		t.Fatal("new device must not report connected before polling")
	}
	if s := d.GetState(); s.DeviceID != "id" || s.DeviceType != "kind" {
		t.Fatalf("initial state = %+v", s)
	}
}

func TestPolledDevice_CloseCancelsInFlightPollBeforeClosingSource(t *testing.T) {
	src := &fakePollSource{block: make(chan struct{})}
	d := newPolledDevice("id", "name", "kind", time.Hour, time.Hour, src)
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	<-src.block

	done := make(chan error, 1)
	go func() { done <- d.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return; the poll context was not cancelled")
	}
	if !src.sawCancel.Load() {
		t.Fatal("in-flight poll did not observe cancellation")
	}
	if src.closes != 1 {
		t.Fatalf("source closed %d times, want 1", src.closes)
	}
}

func TestPolledDevice_LifecycleIsIdempotent(t *testing.T) {
	sentinel := errors.New("close failed")
	src := &fakePollSource{closeErr: sentinel}
	d := newPolledDevice("id", "name", "kind", time.Hour, time.Second, src)

	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if err := d.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := d.Close(); !errors.Is(err, sentinel) {
		t.Fatalf("Close err = %v, want source error", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if src.closes != 1 {
		t.Fatalf("source closed %d times, want 1", src.closes)
	}
	if err := d.Start(); err != nil {
		t.Fatalf("Start after Close: %v", err)
	}
	src.mu.Lock()
	polls := src.polls
	src.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	src.mu.Lock()
	defer src.mu.Unlock()
	if src.polls != polls {
		t.Fatal("a closed device must not restart polling")
	}
}

func TestPolledDevice_CloseWithoutStart(t *testing.T) {
	src := &fakePollSource{}
	d := newPolledDevice("id", "name", "kind", time.Hour, time.Second, src)
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if src.closes != 1 {
		t.Fatalf("source closed %d times, want 1", src.closes)
	}
}

func TestPolledDevice_PollsOnInterval(t *testing.T) {
	src := &fakePollSource{}
	d := newPolledDevice("id", "name", "kind", 5*time.Millisecond, time.Second, src)
	if err := d.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		src.mu.Lock()
		polls := src.polls
		src.mu.Unlock()
		if polls >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d polls ran", polls)
		}
		time.Sleep(time.Millisecond)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

type asyncFakeSource struct {
	fakePollSource
	notify  func()
	current atomic.Value // protocol.DeviceState
	// pollSnapshot is what Poll returns; it may be older than current.
	pollSnapshot protocol.DeviceState
}

func (a *asyncFakeSource) setNotifier(notify func()) { a.notify = notify }

func (a *asyncFakeSource) Current() protocol.DeviceState {
	s, _ := a.current.Load().(protocol.DeviceState)
	return s
}

func (a *asyncFakeSource) Poll(context.Context) protocol.DeviceState { return a.pollSnapshot }

func TestPolledDevice_AsyncSourceNotify(t *testing.T) {
	src := &asyncFakeSource{}
	d := newPolledDevice("id", "name", "kind", time.Hour, time.Second, src)
	var got protocol.DeviceState
	d.SetOnStateChange(func(s protocol.DeviceState) { got = s })

	src.current.Store(connectedWithBattery(33))
	src.notify()
	if got.Battery == nil || *got.Battery != 33 || got.DeviceID != "id" {
		t.Fatalf("async publish = %+v", got)
	}
}

func TestPolledDevice_AsyncPollNeverPublishesStaleSnapshot(t *testing.T) {
	// A report (40%) is parsed after Poll took its snapshot (50%); the poll
	// result must not overwrite the newer state.
	src := &asyncFakeSource{pollSnapshot: connectedWithBattery(50)}
	d := newPolledDevice("id", "name", "kind", time.Hour, time.Second, src)
	src.current.Store(connectedWithBattery(40))
	src.notify()

	d.pollOnce()
	if b := d.GetState().Battery; b == nil || *b != 40 {
		t.Fatalf("battery = %v after poll, want the newer 40", b)
	}
}

func TestSleepCtx(t *testing.T) {
	if !sleepCtx(context.Background(), 0) {
		t.Fatal("zero sleep should succeed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if sleepCtx(ctx, time.Hour) {
		t.Fatal("cancelled sleep should return false")
	}
}

func TestPresenceLogTransitions(t *testing.T) {
	p := presenceLog{name: "test"}
	p.missing(errors.New("absent"))
	if !p.known || p.present {
		t.Fatal("expected known absent")
	}
	p.found("here")
	if !p.present {
		t.Fatal("expected present")
	}
	p.missing(errors.New("gone"))
	if p.present {
		t.Fatal("expected absent after loss")
	}
}

type closeCounter struct{ closes int }

func (c *closeCounter) Close() error {
	c.closes++
	return nil
}

func TestReopenable(t *testing.T) {
	opens := 0
	var fail error
	r := reopenable[*closeCounter]{
		presence: presenceLog{name: "test"},
		open: func() (*closeCounter, string, error) {
			opens++
			if fail != nil {
				return nil, "", fail
			}
			return &closeCounter{}, "dev", nil
		},
	}

	fail = errors.New("absent")
	if _, ok := r.get(); ok || r.isOpen {
		t.Fatal("get should fail while the device is absent")
	}

	fail = nil
	first, ok := r.get()
	if !ok {
		t.Fatal("get should open once present")
	}
	if again, _ := r.get(); again != first || opens != 2 {
		t.Fatalf("get reopened an open handle (opens=%d)", opens)
	}

	r.drop(errors.New("ENODEV"))
	if r.isOpen || first.closes != 1 {
		t.Fatalf("drop should close and forget the handle (closes=%d)", first.closes)
	}
	second, _ := r.get()
	if second == first || opens != 3 {
		t.Fatal("get after drop should open a fresh handle")
	}

	if err := r.Close(); err != nil || second.closes != 1 {
		t.Fatalf("Close err=%v closes=%d", err, second.closes)
	}
	if err := r.Close(); err != nil || second.closes != 1 {
		t.Fatal("Close must be idempotent")
	}
}
