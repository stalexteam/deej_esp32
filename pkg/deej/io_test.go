package deej

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jacobsa/go-serial/serial"
	eventsource "github.com/stalexteam/eventsource_go"
	"go.uber.org/zap"
)

type fakeNotifier struct{}

func (fakeNotifier) Notify(string, string) {}

// idlePort returns nothing for a while before each chunk, like a serial port that times out
type idlePort struct {
	chunks []string
	idle   int
	delay  time.Duration
	err    error // returned by empty reads
}

func (p *idlePort) Read(b []byte) (int, error) {
	if p.idle > 0 {
		p.idle--
		time.Sleep(p.delay)
		return 0, p.err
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
	t.Run("windows", func(t *testing.T) { testSerialSurvivesSilence(t, nil) })
	t.Run("linux", func(t *testing.T) { testSerialSurvivesSilence(t, io.EOF) })
}

func testSerialSurvivesSilence(t *testing.T, emptyReadErr error) {
	f := &fakeFinder{}
	d := newIOTestDeej(t, f)
	d.sessions.initialize()
	defer d.sessions.release()

	port := &idlePort{
		chunks: []string{`{"id":"sensor-pot0",`, "\"value\":42}\n"},
		idle:   150,
		delay:  2 * time.Millisecond,
		err:    emptyReadErr,
	}
	if err := d.serial.run(context.Background(), port); err == nil || err.Error() != "unplugged" {
		t.Fatalf("unexpected error: %v", err)
	}
	eventually(t, "position", f.volumeIs(0.42))
}

func TestSerialDetectsDeadPort(t *testing.T) {
	d := newIOTestDeej(t, &fakeFinder{})
	for _, emptyReadErr := range []error{nil, io.EOF} {
		port := &idlePort{idle: 1 << 30, err: emptyReadErr}
		if err := d.serial.run(context.Background(), port); !errors.Is(err, io.ErrNoProgress) {
			t.Fatalf("unexpected error: %v", err)
		}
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

type fakeSerialPort struct{ idlePort }

func (*fakeSerialPort) Write(p []byte) (int, error) { return len(p), nil }
func (*fakeSerialPort) Close() error                { return nil }

func TestReturnsToSerialFromSSE(t *testing.T) {
	previousOpen, previousDelay := openSerialPort, serialReturnDelay
	defer func() { openSerialPort, serialReturnDelay = previousOpen, previousDelay }()

	var plugged atomic.Bool
	serialReturnDelay = 20 * time.Millisecond
	openSerialPort = func(serial.OpenOptions) (io.ReadWriteCloser, error) {
		if !plugged.Load() {
			return nil, os.ErrNotExist
		}
		return &fakeSerialPort{idlePort{
			chunks: []string{"{\"id\":\"sensor-pot0\",\"value\":90}\n", ""},
			idle:   1,
			delay:  2 * time.Millisecond,
		}}, nil
	}

	server := httptest.NewServer(sseHandler(25))
	defer server.Close()

	f := &fakeFinder{}
	d := newIOTestDeej(t, f)
	d.sessions.initialize()
	defer d.sessions.release()

	d.config.ConnectionInfo.SERIAL_Port = "COM1"
	d.config.ConnectionInfo.SERIAL_BaudRate = 115200
	d.config.ConnectionInfo.SSE_URL = server.URL

	finished := make(chan struct{})
	go func() {
		d.connectIO(d.ioGeneration.Add(1))
		close(finished)
	}()
	eventually(t, "fallback to SSE", f.volumeIs(0.25))

	plugged.Store(true)
	if !waitForDone(finished, 5*time.Second) {
		t.Fatal("didn't return to serial")
	}
	if !d.sse.WaitForStop(2 * time.Second) {
		t.Fatal("SSE is still running")
	}

	d.stopped.Store(true)
	d.stopIO()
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

func TestStalledRelayClientDoesNotBlockSliders(t *testing.T) {
	d := newIOTestDeej(t, &fakeFinder{})

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	listener.Close()

	d.config.ConnectionInfo.SSE_RELAY_PORT = port
	if err := d.sseServer.Start(); err != nil {
		t.Fatal(err)
	}
	defer d.sseServer.Stop()

	// a client that never reads anything
	var conn net.Conn
	eventually(t, "relay to listen", func() bool {
		conn, err = net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		return err == nil
	})
	defer conn.Close()
	_ = conn.(*net.TCPConn).SetReadBuffer(1024)
	fmt.Fprintf(conn, "GET /events HTTP/1.1\r\nHost: x\r\nAccept: text/event-stream\r\n\r\n")
	eventually(t, "client to connect", func() bool { return d.sseServer.manager.Count() == 1 })

	payload := map[string]interface{}{"value": strings.Repeat("x", 100_000)}
	start := time.Now()
	for i := 0; i < 1000; i++ {
		d.sseServer.NotifyStateChange("sensor-pot0", payload)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("notifying took %v", elapsed)
	}
}

// net/http panics when writing to a client whose handler has already returned
func TestRelayClientDisconnectingDuringBroadcast(t *testing.T) {
	d := newIOTestDeej(t, &fakeFinder{})

	recorder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writer := newClientResponseWriter(w)
		encoder := eventsource.NewEncoderWithRequest(writer, r)
		d.sseServer.manager.Register(encoder, &eventsource.ConnectionInfo{Request: r})
		writer.finish()
	}))
	defer recorder.Close()

	response, err := http.Get(recorder.URL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()

	d.sseServer.broadcast(eventsource.Event{Type: "state", Data: []byte(strings.Repeat("x", 100_000))})
	if n := d.sseServer.manager.Count(); n != 0 {
		t.Fatalf("disconnected client is still registered (%d)", n)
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
