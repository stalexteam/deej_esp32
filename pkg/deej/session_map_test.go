package deej

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
)

type fakeSession struct {
	baseSession

	finder   *fakeFinder
	delay    time.Duration
	released atomic.Bool
	muted    atomic.Bool
	volume   atomic.Value
	setErr   error
}

func (s *fakeSession) use() {
	if s.released.Load() {
		s.finder.usedAfterRelease.Add(1)
	}
}

func (s *fakeSession) GetVolume() float32 { s.use(); return 0 }
func (s *fakeSession) SetVolume(v float32) error {
	time.Sleep(s.delay)
	s.use()
	if s.setErr != nil {
		return s.setErr
	}
	s.volume.Store(v)
	return nil
}
func (s *fakeSession) GetMute() bool                { s.use(); return s.muted.Load() }
func (s *fakeSession) SetMute(v bool, _ bool) error { s.use(); s.muted.Store(v); return nil }
func (s *fakeSession) ProcessPath() string          { return "" }
func (s *fakeSession) Release()                     { s.released.Store(true) }

// fakeFinder provides a single "master" session, which keeps its mute state when it's re-acquired
type fakeFinder struct {
	delay            time.Duration
	failures         atomic.Int32 // fail this many times before succeeding
	staleSessions    atomic.Int32 // return this many broken sessions before a working one
	calls            atomic.Int32
	releases         atomic.Int32
	usedAfterRelease atomic.Int32
	current          atomic.Pointer[fakeSession]
}

func (f *fakeFinder) GetAllSessions() ([]Session, error) {
	f.calls.Add(1)
	if f.failures.Add(-1) >= 0 {
		return nil, errors.New("audio service isn't ready")
	}

	s := &fakeSession{finder: f, delay: f.delay}
	s.name = masterSessionName
	s.master = true
	if f.staleSessions.Add(-1) >= 0 {
		s.setErr = errors.New("stale")
	}
	if previous := f.current.Load(); previous != nil {
		s.muted.Store(previous.muted.Load())
	}
	f.current.Store(s)

	return []Session{s}, nil
}

func (f *fakeFinder) GetAllDevices() ([]AudioDeviceInfo, error) { return nil, nil }
func (f *fakeFinder) Release() error                            { f.releases.Add(1); return nil }

func newTestDeej(t *testing.T, finder SessionFinder) *Deej {
	t.Helper()

	logger := zap.NewNop().Sugar()
	d := &Deej{
		logger:          logger,
		sensorStates:    map[string]map[string]interface{}{},
		switchStates:    map[string]map[string]interface{}{},
		switchStateByID: map[int]bool{},
	}
	d.config, _ = NewConfig(logger, nil)
	d.config.SliderMapping = newSliderMap()
	d.config.SliderMapping.set(0, []string{masterSessionName})
	d.config.SwitchesMapping = newSwitchMap()
	d.config.SwitchesMapping.set(0, []string{masterSessionName})
	d.sessions, _ = newSessionMap(d, logger, finder)

	return d
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()

	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		if condition() {
			return
		}
	}
	t.Fatalf("timed out waiting for: %s", what)
}

func (f *fakeFinder) volumeIs(v float32) func() bool {
	return func() bool {
		s := f.current.Load()
		return s != nil && s.volume.Load() == v
	}
}

func TestLastSliderPositionIsApplied(t *testing.T) {
	f := &fakeFinder{delay: 5 * time.Millisecond}
	d := newTestDeej(t, f)
	d.sessions.initialize()
	defer d.sessions.release()

	for round := 0; round < 20; round++ {
		target := round%2*50 + 10
		for i := target - 10; i <= target; i++ {
			d.handleStateEvent(d.logger, []byte(`{"id":"sensor-pot0","value":`+itoa(i)+`}`))
			time.Sleep(time.Millisecond)
		}
		eventually(t, "final position", f.volumeIs(float32(target)/100))
	}
}

func itoa(i int) string { return string([]byte{byte('0' + i/10), byte('0' + i%10)}) }

func TestSliderMoveSurvivesSessionRefresh(t *testing.T) {
	f := &fakeFinder{}
	f.staleSessions.Store(1)
	d := newTestDeej(t, f)
	d.sessions.initialize()
	defer d.sessions.release()

	d.sessions.queueSliderMove(SliderMoveEvent{0, 0.3})
	eventually(t, "position applied to the new session", f.volumeIs(0.3))
}

func TestStartupFailureIsRetried(t *testing.T) {
	f := &fakeFinder{}
	f.failures.Store(1)
	d := newTestDeej(t, f)
	d.sessions.initialize()
	defer d.sessions.release()

	d.sessions.queueSliderMove(SliderMoveEvent{0, 0.7})
	eventually(t, "position applied after recovery", f.volumeIs(0.7))
}

// a refresh right before handling a switch event already accounts for it
func TestSwitchUnmutesAfterRefresh(t *testing.T) {
	f := &fakeFinder{}
	d := newTestDeej(t, f)

	// drive the map directly, without its worker
	m := d.sessions
	m.refreshSessions(true)

	send := func(state string) {
		d.handleStateEvent(d.logger, []byte(`{"id":"binary_sensor-sw0","value":`+state+`}`))
		m.processPending()
	}

	send("false")
	m.lastSessionRefresh = time.Time{} // as if nothing happened for a while
	send("true")
	if !f.current.Load().muted.Load() {
		t.Fatal("session should be muted")
	}
	send("false")
	if f.current.Load().muted.Load() {
		t.Fatal("session is stuck muted")
	}
}

func TestSessionsAreNotUsedAfterRelease(t *testing.T) {
	f := &fakeFinder{delay: time.Millisecond}
	d := newTestDeej(t, f)
	d.sessions.initialize()

	var wg sync.WaitGroup
	end := time.Now().Add(time.Second)
	for _, queue := range []func(){
		func() { d.sessions.queueSliderMove(SliderMoveEvent{0, 0.5}) },
		func() { d.sessions.queueSwitch(SwitchEvent{SwitchID: 0, State: true}) },
		func() { d.sessions.queueRefresh() },
	} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for time.Now().Before(end) {
				queue()
				time.Sleep(time.Millisecond)
			}
		}()
	}
	wg.Wait()

	if err := d.sessions.release(); err != nil {
		t.Fatal(err)
	}
	if n := f.usedAfterRelease.Load(); n != 0 {
		t.Fatalf("%d uses after release", n)
	}
	if f.releases.Load() != 1 || !f.current.Load().released.Load() {
		t.Fatal("finder and sessions should be released")
	}
}

func TestClosedConfigChannelDoesNotRefresh(t *testing.T) {
	f := &fakeFinder{}
	d := newTestDeej(t, f)
	d.sessions.initialize()
	defer d.sessions.release()

	eventually(t, "first refresh", func() bool { return f.calls.Load() == 1 })
	d.config.closeReloadChannels()
	time.Sleep(200 * time.Millisecond)
	if n := f.calls.Load(); n != 1 {
		t.Fatalf("expected no more refreshes, got %d", n-1)
	}
}
