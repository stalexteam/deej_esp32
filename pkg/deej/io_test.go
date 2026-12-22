package deej

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.uber.org/zap"
)

type fakeNotifier struct{}

func (fakeNotifier) Notify(string, string) {}

// idlePort returns nothing for a while before each chunk, like a serial port that times out
type idlePort struct {
	chunks []string
	idle   int
	delay  time.Duration
}

func (p *idlePort) Read(b []byte) (int, error) {
	if p.idle > 0 {
		p.idle--
		time.Sleep(p.delay)
		return 0, nil
	}
	if len(p.chunks) == 0 {
		return 0, errors.New("unplugged")
	}
	n := copy(b, p.chunks[0])
	p.chunks = p.chunks[1:]
	p.idle = 150
	return n, nil
}

func newIOTestDeej(t *testing.T, f *fakeFinder) *Deej {
	d := newTestDeej(t, f)
	d.notifier = fakeNotifier{}
	d.stopChannel = make(chan bool, 1)
	d.serial, _ = NewSerialIO(d, d.logger)
	d.sse, _ = NewSseIO(d, d.logger)
	d.sseServer, _ = NewSseServer(d, d.logger)
	return d
}

func TestSerialSurvivesSilence(t *testing.T) {
	f := &fakeFinder{}
	d := newIOTestDeej(t, f)
	d.sessions.initialize()
	defer d.sessions.release()

	port := &idlePort{
		chunks: []string{`{"id":"sensor-pot0",`, "\"value\":42}\n"},
		idle:   150,
		delay:  2 * time.Millisecond,
	}
	if err := d.serial.run(context.Background(), port); err == nil || err.Error() != "unplugged" {
		t.Fatalf("unexpected error: %v", err)
	}
	eventually(t, "position", f.volumeIs(0.42))
}

func TestSerialDetectsDeadPort(t *testing.T) {
	d := newIOTestDeej(t, &fakeFinder{})
	if err := d.serial.run(context.Background(), &idlePort{idle: 1 << 30}); !errors.Is(err, io.ErrNoProgress) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func sseHandler(value int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for {
			if _, err := fmt.Fprintf(w, "event: state\ndata: {\"id\":\"sensor-pot0\",\"value\":%d}\n\n", value); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
}

// the network might not be up yet when starting along with the system
func TestConnectsOnceEndpointAppearsAndFollowsConfig(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := listener.Addr().String()
	listener.Close()

	f := &fakeFinder{}
	d := newIOTestDeej(t, f)
	d.sessions.initialize()
	defer d.sessions.release()

	d.config.ConnectionInfo.SSE_URL = "http://" + address + "/events"
	go d.connectIO(d.ioGeneration.Add(1))
	time.Sleep(300 * time.Millisecond)

	if listener, err = net.Listen("tcp", address); err != nil {
		t.Skip("port was taken: ", err)
	}
	server := &http.Server{Handler: sseHandler(25)}
	go server.Serve(listener)
	defer server.Close()
	eventually(t, "connection to late endpoint", f.volumeIs(0.25))

	if d.stopped.Load() {
		t.Fatal("deej should keep running")
	}

	other := httptest.NewServer(sseHandler(75))
	defer other.Close()
	d.config.ConnectionInfo.SSE_URL = other.URL
	d.reloadIO()
	eventually(t, "connection to new endpoint", f.volumeIs(0.75))

	d.stopped.Store(true)
	d.stopIO()
	if !d.sse.WaitForStop(0) {
		t.Fatal("sse didn't stop")
	}
}

func TestStopInterruptsUnresponsiveSSE(t *testing.T) {
	block := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-block }))
	defer server.Close()
	defer close(block)

	d := newIOTestDeej(t, &fakeFinder{})
	d.config.ConnectionInfo.SSE_URL = server.URL

	result := make(chan error, 1)
	go func() { result <- d.sse.Start() }()
	time.Sleep(100 * time.Millisecond)
	d.sse.Stop()

	select {
	case err := <-result:
		if err == nil {
			t.Fatal("expected an error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start wasn't interrupted")
	}
}

func TestSignalStopIsNotLost(t *testing.T) {
	d := &Deej{logger: zap.NewNop().Sugar(), stopChannel: make(chan bool, 1)}
	d.signalStop() // nobody's waiting for it yet

	select {
	case <-d.stopChannel:
	case <-time.After(time.Second):
		t.Fatal("stop signal was lost")
	}
}
