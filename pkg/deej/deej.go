// Package deej provides a machine-side client that pairs with an ESP32
// mixer to form a tactile, physical volume control system.
package deej

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/stalexteam/deej_esp32/pkg/deej/util"
)

const (

	// when this is set to anything, deej won't use a tray icon
	envNoTray = "DEEJ_NO_TRAY_ICON"

	// Delay between stopping old interface and starting new one during config reload
	configReloadStopDelay = 50 * time.Millisecond

	// Timeout for waiting for interface to stop during switching
	interfaceStopTimeout = 2 * time.Second

	// Delay between attempts to establish the first connection
	firstConnectRetryDelay = 2 * time.Second

	// Notify the user after this many failed attempts to establish the first connection. When starting along
	// with the system, the first ones can fail simply because the serial port or the network isn't ready yet
	firstConnectNotifyAttempt = 3

	// Give up on a busy serial port after this many attempts
	busyPortMaxAttempts = 5
)

// Delay between attempts to return to the serial port after falling back to SSE
var serialReturnDelay = 5 * time.Second

// IOInterface defines the common interface for all I/O implementations (Serial, SSE, etc.)
type IOInterface interface {
	Start() error
	Stop()
	WaitForStop(timeout time.Duration) bool // Wait for connection to be fully stopped, returns false on timeout
}

// ioSettings are the parts of the config that determine how we connect to the mixer
type ioSettings struct {
	serialPort string
	serialBaud int
	sseURL     string
}

func (s ioSettings) serialConfigured() bool {
	return s.serialPort != "" && s.serialBaud != 0
}

func (s ioSettings) sseConfigured() bool {
	return s.sseURL != ""
}

var (
	potPattern = regexp.MustCompile(`^sensor-pot(\d+)$`)
	swPattern  = regexp.MustCompile(`^binary_sensor-sw(\d+)$`)
	btnStateID = "text_sensor-last_btn_state"
)

// Deej is the main entity managing access to all sub-components
type Deej struct {
	logger   *zap.SugaredLogger
	notifier Notifier
	config   *CanonicalConfig
	serial   *SerialIO
	sse      *SseIO
	sessions *sessionMap

	stopChannel chan bool
	version     string
	verbose     bool
	stopping    sync.Once   // Ensures signalStop is only called once
	stopped     atomic.Bool // Set to true once shutdown begins

	// Synchronization for I/O operations
	ioMutex      sync.Mutex    // Held while starting or switching I/O interfaces
	ioGeneration atomic.Uint64 // Incremented to make previous connectIO loops give up

	activeIOSettings atomic.Pointer[ioSettings] // settings used by the latest attempt to connect

	// State storage for SSE server
	stateMutex      sync.RWMutex                      // Protects state maps
	sensorStates    map[string]map[string]interface{} // id -> state data
	switchStates    map[string]map[string]interface{} // id -> state data
	switchStateByID map[int]bool                      // switch index -> state
	sseServer       *SseServer

	// Button handler
	buttonHandler *ButtonHandler
}

// NewDeej creates a Deej instance
func NewDeej(logger *zap.SugaredLogger, verbose bool) (*Deej, error) {
	logger = logger.Named("deej")

	notifier, err := NewToastNotifier(logger)
	if err != nil {
		logger.Errorw("Failed to create ToastNotifier", "error", err)
		return nil, fmt.Errorf("create new ToastNotifier: %w", err)
	}

	config, err := NewConfig(logger, notifier)
	if err != nil {
		logger.Errorw("Failed to create Config", "error", err)
		return nil, fmt.Errorf("create new Config: %w", err)
	}

	d := &Deej{
		logger:          logger,
		notifier:        notifier,
		config:          config,
		stopChannel:     make(chan bool, 1), // buffered, so that a signal sent before run() waits for it isn't lost
		verbose:         verbose,
		sensorStates:    make(map[string]map[string]interface{}),
		switchStates:    make(map[string]map[string]interface{}),
		switchStateByID: make(map[int]bool),
	}

	serial, err := NewSerialIO(d, logger)
	if err != nil {
		logger.Errorw("Failed to create SerialIO", "error", err)
		return nil, fmt.Errorf("create new SerialIO: %w", err)
	}
	d.serial = serial

	// Initialize SSE-based I/O (replacement for SerialIO)
	sse, err := NewSseIO(d, logger)
	if err != nil {
		logger.Errorw("Failed to create SseIO", "error", err)
		return nil, fmt.Errorf("create new SseIO: %w", err)
	}
	d.sse = sse

	// Initialize SSE server
	sseServer, err := NewSseServer(d, logger)
	if err != nil {
		logger.Errorw("Failed to create SseServer", "error", err)
		return nil, fmt.Errorf("create new SseServer: %w", err)
	}
	d.sseServer = sseServer

	sessionFinder, err := newSessionFinder(logger)
	if err != nil {
		logger.Errorw("Failed to create SessionFinder", "error", err)
		return nil, fmt.Errorf("create new SessionFinder: %w", err)
	}

	sessions, err := newSessionMap(d, logger, sessionFinder)
	if err != nil {
		logger.Errorw("Failed to create sessionMap", "error", err)
		return nil, fmt.Errorf("create new sessionMap: %w", err)
	}

	d.sessions = sessions

	// Initialize button handler
	buttonHandler, err := NewButtonHandler(d, logger)
	if err != nil {
		logger.Errorw("Failed to create ButtonHandler", "error", err)
		return nil, fmt.Errorf("create new ButtonHandler: %w", err)
	}
	d.buttonHandler = buttonHandler

	logger.Debug("Created deej instance")

	return d, nil
}

// Initialize sets up components and starts to run in the background
func (d *Deej) Initialize() error {
	d.logger.Debug("Initializing")

	// load the config for the first time
	if err := d.config.Load(); err != nil {
		d.logger.Errorw("Failed to load config during initialization", "error", err)
		return fmt.Errorf("load config during init: %w", err)
	}

	// Update button handler configuration
	if d.buttonHandler != nil && d.config.ButtonsMapping != nil {
		d.buttonHandler.UpdateConfig(d.config.ButtonsMapping)
	}

	// initialize the session map. sessions are acquired in the background,
	// because the audio service might not be ready yet when starting along with the system
	d.sessions.initialize()

	// decide whether to run with/without tray
	if _, noTraySet := os.LookupEnv(envNoTray); noTraySet {

		d.logger.Debugw("Running without tray icon", "reason", "envvar set")

		// run in main thread while waiting on ctrl+C
		d.setupInterruptHandler()
		d.run()

	} else {
		d.setupInterruptHandler()
		d.initializeTray(d.run)
	}

	return nil
}

// SetVersion causes deej to add a version string to its tray menu if called before Initialize
func (d *Deej) SetVersion(version string) {
	d.version = version
}

// Verbose returns a boolean indicating whether deej is running in verbose mode
func (d *Deej) Verbose() bool {
	return d.verbose
}

func (d *Deej) setupInterruptHandler() {
	interruptChannel := util.SetupCloseHandler()

	go func() {
		signal := <-interruptChannel
		d.logger.Debugw("Interrupted", "signal", signal)
		d.signalStop()
	}()
}

func (d *Deej) run() {
	d.logger.Info("Run loop starting")

	// watch the config file for changes
	go d.config.WatchConfigFileChanges()

	// setup config reload handler to switch between serial and SSE if needed
	d.setupOnConfigReload()

	// connect to the SERIAL/SSE endpoint for the first time
	go d.connectIO(d.ioGeneration.Add(1))

	// start SSE server if configured
	if d.config.ConnectionInfo.SSE_RELAY_PORT > 0 {
		if err := d.sseServer.Start(); err != nil {
			d.logger.Warnw("Failed to start SSE server", "error", err)
		} else {
			d.logger.Infow("SSE server started", "port", d.config.ConnectionInfo.SSE_RELAY_PORT)
		}
	}

	// wait until stopped (gracefully)
	<-d.stopChannel
	d.logger.Debug("Stop channel signaled, terminating")

	if err := d.stop(); err != nil {
		d.logger.Warnw("Failed to stop deej", "error", err)
		os.Exit(1)
	} else {
		// exit with 0
		os.Exit(0)
	}
}

func (d *Deej) signalStop() {
	d.stopping.Do(func() {
		d.logger.Debug("Signalling stop channel")

		d.stopped.Store(true)

		select {
		case d.stopChannel <- true:
		default:
			// Channel already has a signal, ignore
		}
	})
}

func (d *Deej) stop() error {
	d.logger.Info("Stopping")

	d.config.StopWatchingConfigFile()

	// Stop all I/O and wait for it to fully stop
	d.ioGeneration.Add(1)
	d.stopIO()

	// Cancel all running button actions
	if d.buttonHandler != nil {
		d.logger.Debug("Cancelling all running button actions on shutdown")
		d.buttonHandler.CancelAllActions(false)
	}

	// Stop SSE server if running
	if d.sseServer != nil {
		d.sseServer.Stop()
	}

	// release the session map
	if err := d.sessions.release(); err != nil {
		d.logger.Errorw("Failed to release session map", "error", err)
		return fmt.Errorf("release session map: %w", err)
	}

	d.stopTray()

	// attempt to sync on exit - this won't necessarily work but can't harm
	d.logger.Sync()

	return nil
}

// handleStateEvent processes state events from I/O interfaces (SSE or Serial)
// It extracts id and value from JSON data and dispatches appropriate events
func (d *Deej) handleStateEvent(logger *zap.SugaredLogger, data []byte) {
	var raw map[string]interface{}
	if err := json.Unmarshal(data, &raw); err != nil {
		if d.Verbose() {
			logger.Debugw("Failed to parse JSON event", "error", err, "data", string(data))
		}
		return
	}

	id, _ := raw["id"].(string)
	if id == "" {
		return
	}

	// Save state for SSE server
	d.stateMutex.Lock()
	// Check if this is a sensor (pot), switch, or button
	if strings.HasPrefix(id, "sensor-") || strings.HasPrefix(id, "binary_sensor-") || id == btnStateID {
		// Make a copy of the state data for storage
		stateCopy := make(map[string]interface{})
		for k, v := range raw {
			stateCopy[k] = v
		}
		// Determine if it's a sensor, switch, or button based on prefix/id
		if strings.HasPrefix(id, "binary_sensor-") {
			d.switchStates[id] = stateCopy
		} else if id == btnStateID {
			// Store button state in sensorStates for SSE server
			d.sensorStates[id] = stateCopy
		} else {
			d.sensorStates[id] = stateCopy
		}
	}
	d.stateMutex.Unlock()

	// Notify SSE server about state change
	if d.sseServer != nil {
		d.sseServer.NotifyStateChange(id, raw)
	}

	// ---- POTENTIOMETER
	if m := potPattern.FindStringSubmatch(id); len(m) == 2 {
		var val float64
		var ok bool

		// JSON numbers are always parsed as float64 when using map[string]interface{}
		// This handles both SSE format: {"id":"sensor-pot2","value":81} and Serial: {"id": "sensor-pot2", "value": 73}
		if v, okFloat := raw["value"].(float64); okFloat {
			val = v
			ok = true
		}

		if !ok {
			return
		}

		idx, _ := strconv.Atoi(m[1])

		// Check if there's an override value for this slider
		var n float32
		if overridePercent, hasOverride := d.config.SliderOverride[idx]; hasOverride {
			// Use override value instead of ESP32 value
			n = float32(overridePercent) / 100.0
			if d.Verbose() {
				logger.Debugw("Using slider override value", "slider", idx, "override", overridePercent)
			}
		} else {
			// Use value from ESP32
			n = float32(val) / 100.0
			if n < 0 {
				n = 0
			} else if n > 1 {
				n = 1
			}
		}

		if d.config.InvertSliders {
			n = 1 - n
		}

		d.sessions.queueSliderMove(SliderMoveEvent{
			SliderID:     idx,
			PercentValue: n,
		})
		return
	}

	// ---- SWITCH
	if m := swPattern.FindStringSubmatch(id); len(m) == 2 {
		var state bool
		if v, ok := raw["value"].(bool); ok {
			state = v
		} else if sStr, ok := raw["state"].(string); ok {
			state = strings.ToUpper(sStr) == "ON"
		} else {
			return
		}

		idx, err := strconv.Atoi(m[1])
		if err != nil {
			if d.Verbose() {
				logger.Debugw("Failed to parse switch index", "error", err, "id", id)
			}
			return
		}

		d.stateMutex.Lock()
		prevState, hasPrev := d.switchStateByID[idx]
		d.switchStateByID[idx] = state
		d.stateMutex.Unlock()

		d.sessions.queueSwitch(SwitchEvent{
			SwitchID:  idx,
			State:     state,
			PrevState: prevState,
			HasPrev:   hasPrev,
		})
		return
	}

	// ---- BUTTON
	if id == btnStateID {
		value, _ := raw["value"].(string)
		// Handle empty values (clearing from ESP32)
		if value == "" {
			// Remove state from sensorStates to prevent stale data in SSE server
			d.stateMutex.Lock()
			delete(d.sensorStates, id)
			d.stateMutex.Unlock()

			if d.Verbose() {
				logger.Debugw("Button state cleared", "id", id)
			}
			return
		}

		// Parse value format: "ID_Action" (e.g., "1_single", "2_double", "3_long")
		parts := strings.Split(value, "_")
		if len(parts) != 2 {
			if d.Verbose() {
				logger.Debugw("Invalid button value format", "value", value, "id", id)
			}
			return
		}

		buttonID, err := strconv.Atoi(parts[0])
		if err != nil {
			if d.Verbose() {
				logger.Debugw("Failed to parse button ID", "value", value, "error", err)
			}
			return
		}

		actionType := parts[1] // single, double, or long

		if d.Verbose() {
			logger.Debugw("Button pressed", "button", buttonID, "action", actionType)
		}

		// Handle button press
		if d.buttonHandler != nil {
			if err := d.buttonHandler.HandleButtonPress(buttonID, actionType); err != nil {
				logger.Warnw("Failed to handle button press", "button", buttonID, "action", actionType, "error", err)
			}
		}
		return
	}
}

// GetSwitchState returns the last known raw switch state.
func (d *Deej) GetSwitchState(switchID int) (bool, bool) {
	d.stateMutex.RLock()
	state, ok := d.switchStateByID[switchID]
	d.stateMutex.RUnlock()
	return state, ok
}

func (d *Deej) currentIOSettings() ioSettings {
	return ioSettings{
		serialPort: d.config.ConnectionInfo.SERIAL_Port,
		serialBaud: d.config.ConnectionInfo.SERIAL_BaudRate,
		sseURL:     d.config.ConnectionInfo.SSE_URL,
	}
}

// connectIO keeps trying to start the appropriate I/O interface until it succeeds,
// deej is stopped, or it's superseded by another call with a newer generation
func (d *Deej) connectIO(generation uint64) {
	busyAttempts := 0

	for attempt := 1; ; attempt++ {
		d.ioMutex.Lock()

		if d.stopped.Load() || d.ioGeneration.Load() != generation {
			d.ioMutex.Unlock()
			return
		}

		settings := d.currentIOSettings()
		serialErr, sseErr, connected := d.startIO(settings)
		d.ioMutex.Unlock()

		// failures caused by being stopped are of no interest to anyone
		if d.stopped.Load() || d.ioGeneration.Load() != generation {
			return
		}

		if !settings.serialConfigured() && !settings.sseConfigured() {
			d.logger.Warnw("No I/O interface configured", "error", "neither serial nor SSE configured")
			d.notifier.Notify("No I/O interface configured!", "Please set up either a serial port or an SSE URL in the configuration.")
			d.signalStop()
			return
		}

		if connected {
			if serialErr != nil {
				d.notifier.Notify(fmt.Sprintf("Can't connect to %s!", settings.serialPort), "Provided COM port seems wrongly configured; using SSE transport layer until it's available")
				d.returnToSerial(generation)
			}
			return
		}

		// If the port is busy, that's because something else is connected - notify and quit
		if errors.Is(serialErr, os.ErrPermission) {
			busyAttempts++

			if busyAttempts >= busyPortMaxAttempts {
				d.logger.Warnw("Serial port seems busy, notifying user and closing", "comPort", settings.serialPort)
				d.notifier.Notify(fmt.Sprintf("Can't connect to %s!", settings.serialPort), "This serial port is busy, make sure to close any serial monitor or other deej instance.")
				d.signalStop()
				return
			}
		}

		if attempt == firstConnectNotifyAttempt {
			if sseErr != nil {
				d.notifier.Notify(fmt.Sprintf("Can't connect to %s!", settings.sseURL), "Make sure the URL is correct and the ESPHome event stream is reachable. Will keep trying.")
			} else if !errors.Is(serialErr, os.ErrPermission) {
				d.notifier.Notify(fmt.Sprintf("Can't connect to %s!", settings.serialPort), "Check your configuration and make sure the device is connected. Will keep trying.")
			}
		}

		time.Sleep(firstConnectRetryDelay)
	}
}

// returnToSerial waits for the configured serial port to become available, and switches to it from SSE.
// gives up under the same conditions as connectIO
func (d *Deej) returnToSerial(generation uint64) {
	for {
		time.Sleep(serialReturnDelay)

		d.ioMutex.Lock()

		if d.stopped.Load() || d.ioGeneration.Load() != generation {
			d.ioMutex.Unlock()
			return
		}

		err := d.serial.Start()
		if err == nil {
			d.sse.Stop()
		}
		d.ioMutex.Unlock()

		if err == nil {
			d.logger.Info("Serial port is available, switched to it from SSE")
			return
		}
	}
}

// startIO makes a single attempt to start the appropriate I/O interface based on the given settings.
// must be called with ioMutex held
func (d *Deej) startIO(settings ioSettings) (serialErr error, sseErr error, connected bool) {
	d.activeIOSettings.Store(&settings)

	if settings.serialConfigured() {
		if serialErr = d.serial.Start(); serialErr == nil {
			return nil, nil, true // Serial started successfully, no need to try SSE
		}

		d.logger.Warnw("Failed to start serial connection", "error", serialErr)

		// no need to try SSE if serial is explicitly configured && busy
		if errors.Is(serialErr, os.ErrPermission) {
			return serialErr, nil, false
		}
	}

	// Fallback to SSE if serial is not configured or failed to start
	if settings.sseConfigured() {
		if sseErr = d.sse.Start(); sseErr == nil {
			return serialErr, nil, true
		}

		d.logger.Warnw("Failed to start SSE connection", "error", sseErr)
	}

	return serialErr, sseErr, false
}

// stopIO stops all I/O interfaces, including attempts to start them, and waits for them to fully stop
func (d *Deej) stopIO() {
	d.serial.Stop()
	d.sse.Stop()

	if d.serial.WaitForStop(interfaceStopTimeout) && d.sse.WaitForStop(interfaceStopTimeout) {
		d.logger.Debug("I/O interfaces stopped successfully")
	} else {
		d.logger.Warn("I/O interfaces did not stop within timeout, proceeding anyway")
	}
}

// reloadIO reconnects if the config changes require that
func (d *Deej) reloadIO() {
	settings := d.currentIOSettings()

	if !settings.serialConfigured() && !settings.sseConfigured() {
		d.logger.Warn("All transport configurations removed, stopping Deej")
		d.notifier.Notify("All transport configurations removed!", "Please configure at least one transport (Serial or SSE) in the configuration.")
		d.signalStop()
		return
	}

	// lost connections are renewed by the interfaces themselves
	if active := d.activeIOSettings.Load(); active != nil && settings == *active {
		return
	}

	d.logger.Info("Detected change in connection parameters, renewing connection")

	generation := d.ioGeneration.Add(1)

	// interrupt an ongoing connection attempt, as it holds the mutex
	d.serial.Stop()
	d.sse.Stop()

	d.ioMutex.Lock()
	d.stopIO()
	d.ioMutex.Unlock()

	time.Sleep(configReloadStopDelay)

	go d.connectIO(generation)
}

// setupOnConfigReload applies configuration changes to everything except audio sessions
func (d *Deej) setupOnConfigReload() {
	configReloadedChannel := d.config.SubscribeToChanges()

	go func() {
		// ends when the channel is closed during shutdown
		for range configReloadedChannel {

			// Update button handler configuration
			if d.buttonHandler != nil {
				// Check if we need to cancel running actions (check NEW config)
				shouldCancel := false
				if d.config.ButtonsMapping != nil {
					shouldCancel = d.config.ButtonsMapping.CancelOnReload
				}

				if shouldCancel {
					d.logger.Info("Config reloaded with cancel_on_reload=true, cancelling all running button actions")
					d.buttonHandler.CancelAllActions(true)
				}
				// Update configuration (this happens after cancel check to use new config)
				d.buttonHandler.UpdateConfig(d.config.ButtonsMapping)
			}

			// Handle SSE server port changes (independent of I/O interface)
			newPort := d.config.ConnectionInfo.SSE_RELAY_PORT
			if d.sseServer != nil {
				currentPort := d.sseServer.GetCurrentPort()
				isRunning := d.sseServer.IsRunning()

				if newPort <= 0 {
					// Port removed or set to 0 - stop server and disconnect all clients
					if isRunning {
						d.logger.Info("SSE_RELAY_PORT removed or set to 0, stopping SSE server")
						d.sseServer.Stop()
					}
				} else if newPort != currentPort {
					// Port changed - restart server on new port (will disconnect all clients)
					if isRunning {
						d.logger.Infow("SSE_RELAY_PORT changed, restarting SSE server", "old_port", currentPort, "new_port", newPort)
						d.sseServer.Stop()
						// Wait a bit for graceful shutdown
						time.Sleep(100 * time.Millisecond)
					}
					// Start on new port
					if err := d.sseServer.Start(); err != nil {
						d.logger.Warnw("Failed to start SSE server after port change", "port", newPort, "error", err)
					} else {
						d.logger.Infow("SSE server restarted on new port", "port", newPort)
					}
				} else if !isRunning && newPort > 0 {
					// Port is set but server not running - start it
					if err := d.sseServer.Start(); err != nil {
						d.logger.Warnw("Failed to start SSE server", "port", newPort, "error", err)
					} else {
						d.logger.Infow("SSE server started", "port", newPort)
					}
				}
			}

			d.reloadIO()
		}
	}()
}

// sleepContext waits for the given duration. returns false if the context was cancelled in the meantime
func sleepContext(ctx context.Context, duration time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(duration):
		return true
	}
}

// waitForDone waits for a channel to be closed. returns false on timeout, a nil channel means there's nothing to wait for
func waitForDone(done <-chan struct{}, timeout time.Duration) bool {
	if done == nil {
		return true
	}

	select {
	case <-done:
		return true
	case <-time.After(timeout):
	}

	// both could've been ready
	select {
	case <-done:
		return true
	default:
		return false
	}
}
