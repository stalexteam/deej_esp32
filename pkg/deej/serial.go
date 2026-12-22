package deej

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/jacobsa/go-serial/serial"
	"go.uber.org/zap"
)

// SerialIO provides a deej-aware abstraction layer to managing serial I/O
type SerialIO struct {
	deej   *Deej
	logger *zap.SugaredLogger

	mu     sync.Mutex         // Protects cancel and done
	cancel context.CancelFunc // Stops the current connection (and its retry loop). nil when not running
	done   chan struct{}      // Closed once the current connection is fully stopped
}

const (
	// Delay between serial reconnection attempts
	serialRetryDelay = 2 * time.Second

	// Longest line we're willing to receive. Anything longer than that is garbage (i.e. wrong baud rate)
	serialMaxLineLength = 64 * 1024

	// Empty reads normally take as long as the read timeout. If this many of them
	// return immediately in a row, the port is considered dead
	serialMaxInstantReads  = 100
	serialInstantReadLimit = time.Millisecond
)

var ansiRegexp = regexp.MustCompile(`\x1b\[[0-9;]*m`)
var jsonLogRegexp = regexp.MustCompile(`\[[A-Z]\]\[json:\d+\]:\s*(\{.*\})`)

func stripANSI(s string) string {
	return ansiRegexp.ReplaceAllString(s, "")
}

// serialInterCharacterTimeout returns the InterCharacterTimeout for the serial connection.
// Reads return as soon as there's any data, so this determines how often an idle read returns empty-handed
func serialInterCharacterTimeout() uint {

	// on Windows, the library divides this by 100 to get a timeout in milliseconds. so this is actually 100 ms
	if runtime.GOOS == "windows" {
		return 10000
	}

	return 50
}

// replaced in tests
var openSerialPort = serial.Open

// NewSerialIO creates a SerialIO instance that uses the provided deej
// instance's connection info to establish communications with the arduino chip
func NewSerialIO(deej *Deej, logger *zap.SugaredLogger) (*SerialIO, error) {
	logger = logger.Named("serial")

	sio := &SerialIO{
		deej:   deej,
		logger: logger,
	}

	logger.Debug("Created serial i/o instance")

	// Config reload is handled by deej.go setupOnConfigReload()

	return sio, nil
}

// Start attempts to connect to our arduino chip. If that succeeds, the connection
// is maintained in the background (reconnecting if needed) until Stop is called
func (sio *SerialIO) Start() error {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	sio.mu.Lock()
	if sio.cancel != nil {
		sio.mu.Unlock()
		cancel()
		return errors.New("serial: already running")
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

	conn, err := sio.connect()
	if err != nil {
		finish()
		return fmt.Errorf("serial initial connect error: %w", err)
	}

	go func() {
		defer finish()

		for {
			err := sio.run(ctx, conn)

			if closeErr := conn.Close(); closeErr != nil {
				sio.logger.Warnw("Failed to close serial connection", "error", closeErr)
			} else {
				sio.logger.Info("Serial connection closed")
			}

			if ctx.Err() != nil {
				return
			}

			sio.logger.Warnw("Serial connection lost", "error", err)

			for {
				if !sleepContext(ctx, serialRetryDelay) {
					return
				}

				if conn, err = sio.connect(); err == nil {
					break
				}

				sio.logger.Warnw("Serial reconnect failed", "error", err)
			}
		}
	}()

	return nil
}

func (sio *SerialIO) connect() (io.ReadWriteCloser, error) {
	options := serial.OpenOptions{
		PortName:              sio.deej.config.ConnectionInfo.SERIAL_Port,
		BaudRate:              uint(sio.deej.config.ConnectionInfo.SERIAL_BaudRate),
		DataBits:              8,
		StopBits:              1,
		MinimumReadSize:       0,
		InterCharacterTimeout: serialInterCharacterTimeout(),
	}

	sio.logger.Debugw("Attempting serial connection", "port", options.PortName, "baud", options.BaudRate)

	conn, err := openSerialPort(options)
	if err != nil {
		return nil, fmt.Errorf("open serial port %s: %w", options.PortName, err)
	}

	sio.logger.Infow("Connected to serial port", "port", options.PortName)

	return conn, nil
}

// run handles incoming lines until the connection is lost or stopped
func (sio *SerialIO) run(ctx context.Context, conn io.Reader) error {
	reader := bufio.NewReaderSize(&serialReader{ctx: ctx, conn: conn}, serialMaxLineLength)

	for {
		line, err := reader.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			sio.logger.Warnw("Discarding serial data without line breaks, is the baud rate correct?", "length", len(line))
			continue
		}
		if err != nil {
			return err
		}

		if sio.deej.Verbose() {
			sio.logger.Debugw("Read new line", "line", string(line))
		}

		sio.handleLine(sio.logger, string(line))
	}
}

// serialReader waits for data for as long as needed, instead of returning nothing whenever a read times out.
// otherwise, bufio.Reader treats a device that's been silent for a moment as a broken connection
type serialReader struct {
	ctx  context.Context
	conn io.Reader
}

func (r *serialReader) Read(p []byte) (int, error) {
	instantReads := 0

	for {
		if err := r.ctx.Err(); err != nil {
			return 0, err
		}

		start := time.Now()

		n, err := r.conn.Read(p)
		if n == 0 && err == io.EOF {
			err = nil // this is how a read that timed out looks like on Linux
		}
		if n > 0 || err != nil {
			return n, err
		}

		if time.Since(start) >= serialInstantReadLimit {
			instantReads = 0
			continue
		}

		if instantReads++; instantReads >= serialMaxInstantReads {
			return 0, io.ErrNoProgress
		}
	}
}

// Stop signals the current connection (if any) to shut down. It doesn't wait for that to happen
func (sio *SerialIO) Stop() {
	sio.mu.Lock()
	defer sio.mu.Unlock()

	if sio.cancel != nil {
		sio.logger.Debug("Shutting down serial connection")
		sio.cancel()
	}
}

// WaitForStop waits for the connection to be fully stopped (for use during interface switching)
func (sio *SerialIO) WaitForStop(timeout time.Duration) bool {
	sio.mu.Lock()
	done := sio.done
	sio.mu.Unlock()

	return waitForDone(done, timeout)
}

func (sio *SerialIO) handleLine(logger *zap.SugaredLogger, line string) {
	// Remove ANSI escape sequences
	clean := stripANSI(line)

	// Trim whitespace and newlines
	trimmed := strings.TrimSpace(clean)

	// Check if line is a pure JSON string (starts with { and ends with })
	if len(trimmed) > 0 && trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}' {
		// Try to parse as pure JSON
		if sio.deej.Verbose() {
			logger.Debugw("Pure JSON line detected", "json", trimmed)
		}
		sio.deej.handleStateEvent(logger, []byte(trimmed))
		return
	}

	// Extract JSON from log tag format
	m := jsonLogRegexp.FindStringSubmatch(clean)
	if m == nil {
		return // Not our format
	}

	jsonPayload := m[1]

	if sio.deej.Verbose() {
		logger.Debugw("JSON payload received from log format", "json", jsonPayload)
	}

	// Use the common handleStateEvent from deej.go
	sio.deej.handleStateEvent(logger, []byte(jsonPayload))
}
