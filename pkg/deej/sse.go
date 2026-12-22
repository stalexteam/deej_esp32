package deej

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	// go get github.com/stalexteam/eventsource_go
	// or
	// go get github.com/stalexteam/eventsource_go@058ea8a0213a
	eventsource "github.com/stalexteam/eventsource_go"
	"go.uber.org/zap"
)

const (
	// SSE idle timeout - esphome sends ping every 10 seconds, so 12 seconds timeout is safe
	sseIdleTimeout = 12 * time.Second

	// How long to wait for a new connection to deliver its first event.
	// The library only limits establishing the TCP connection, not waiting for a response
	sseConnectTimeout = 20 * time.Second

	// Delay between reconnection attempts
	sseRetryDelay = 2 * time.Second
)

// SseIO provides a deej-aware abstraction layer to managing Server-Sent Events I/O
type SseIO struct {
	deej   *Deej
	logger *zap.SugaredLogger

	mu     sync.Mutex         // Protects cancel and done
	cancel context.CancelFunc // Stops the current connection (and its retry loop). nil when not running
	done   chan struct{}      // Closed once the current connection is fully stopped
}

// sseConnection is a single established connection
type sseConnection struct {
	es     *eventsource.EventSource
	cancel context.CancelFunc
}

func (c *sseConnection) close() {
	c.cancel()
	c.es.Close()
}

// NewSseIO creates an SseIO instance that uses the provided deej instance's connection info
func NewSseIO(deej *Deej, logger *zap.SugaredLogger) (*SseIO, error) {
	logger = logger.Named("sse")

	sio := &SseIO{
		deej:   deej,
		logger: logger,
	}

	logger.Debug("Created SSE i/o instance")

	// Config reload is handled by deej.go setupOnConfigReload()

	return sio, nil
}

// Start attempts to connect to the SSE endpoint. If that succeeds, the connection
// is maintained in the background (reconnecting if needed) until Stop is called
func (sio *SseIO) Start() error {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	sio.mu.Lock()
	if sio.cancel != nil {
		sio.mu.Unlock()
		cancel()
		return errors.New("sse: already running")
	}
	sio.cancel = cancel
	sio.done = done
	sio.mu.Unlock()

	finish := func() {
		cancel()

		sio.mu.Lock()
		sio.cancel = nil
		sio.mu.Unlock()

		close(done)
	}

	conn, err := sio.connect(ctx)
	if err != nil {
		finish()
		return fmt.Errorf("sse initial connect error: %w", err)
	}

	go func() {
		defer finish()

		for {
			err := sio.run(conn)
			conn.close()

			if ctx.Err() != nil {
				sio.logger.Info("SSE connection closed")
				return
			}

			sio.logger.Warnw("SSE connection lost", "error", err)

			for {
				if !sleepContext(ctx, sseRetryDelay) {
					return
				}

				if conn, err = sio.connect(ctx); err == nil {
					break
				}

				if ctx.Err() != nil {
					return
				}

				sio.logger.Warnw("SSE reconnect failed", "error", err)
			}
		}
	}()

	return nil
}

func (sio *SseIO) connect(ctx context.Context) (*sseConnection, error) {
	url := sio.deej.config.ConnectionInfo.SSE_URL
	if strings.TrimSpace(url) == "" {
		return nil, errors.New("sse: empty ConnectionInfo.SSE_URL")
	}

	connCtx, cancel := context.WithCancel(ctx)

	req, err := http.NewRequestWithContext(connCtx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("create HTTP request: %w", err)
	}

	es := eventsource.New(req)
	es.SetIdleTimeout(sseIdleTimeout)

	es.OnDisconnect = func(url string, err error) {
		sio.logger.Infow("Device disconnected", "url", url, "error", err)
	}

	es.OnError = func(url string, err error) {
		sio.logger.Infow("Device seems offline or not responding", "url", url, "error", err)
	}

	conn := &sseConnection{es: es, cancel: cancel}

	sio.logger.Debugw("Attempting SSE connection", "url", url)

	// Read the first event to verify the connection
	timeout := time.AfterFunc(sseConnectTimeout, cancel)
	err = sio.readEvent(es)
	timeout.Stop()

	if err == nil {
		err = connCtx.Err() // timed out right after reading
	}

	if err != nil {
		conn.close()
		return nil, fmt.Errorf("SSE connection error: %w", err)
	}

	sio.logger.Infow("Connected to SSE endpoint", "url", url)

	return conn, nil
}

// run handles incoming events until the connection is lost or stopped
func (sio *SseIO) run(conn *sseConnection) error {
	for {
		if err := sio.readEvent(conn.es); err != nil {
			return err
		}
	}
}

// readEvent waits for a single event and handles it
func (sio *SseIO) readEvent(es *eventsource.EventSource) error {
	ev, err := es.Read()

	// ErrEmptyLine is not a real error - it's a normal part of SSE protocol (keep-alive pings)
	if errors.Is(err, eventsource.ErrEmptyLine) {
		return nil
	}
	if err != nil {
		return err
	}

	if ev.Type != "state" {
		if sio.deej.Verbose() {
			sio.logger.Debugw("Non-state event received", "type", ev.Type, "id", ev.ID)
		}
		return nil
	}

	sio.deej.handleStateEvent(sio.logger, ev.Data)

	return nil
}

// Stop signals the current connection or connection attempt (if any) to shut down.
// It doesn't wait for that to happen
func (sio *SseIO) Stop() {
	sio.mu.Lock()
	defer sio.mu.Unlock()

	if sio.cancel != nil {
		sio.logger.Debug("Shutting down SSE connection")
		sio.cancel()
	}
}

// WaitForStop waits for the connection to be fully stopped (for use during interface switching)
func (sio *SseIO) WaitForStop(timeout time.Duration) bool {
	sio.mu.Lock()
	done := sio.done
	sio.mu.Unlock()

	return waitForDone(done, timeout)
}
