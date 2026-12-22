package deej

import (
	"errors"
	"fmt"
	"strings"

	ole "github.com/go-ole/go-ole"
	ps "github.com/mitchellh/go-ps"
	wca "github.com/moutend/go-wca"
	"github.com/stalexteam/deej_esp32/pkg/deej/util"
	"go.uber.org/zap"
)

var errNoSuchProcess = errors.New("no such process")
var errSessionExpired = errors.New("session expired")
var errRefreshSessions = errors.New("trigger session refresh")

type wcaSession struct {
	baseSession

	pid         uint32
	processName string
	processPath string

	control *wca.IAudioSessionControl2
	volume  *wca.ISimpleAudioVolume

	eventCtx *ole.GUID
}

type masterSession struct {
	baseSession

	volume *wca.IAudioEndpointVolume

	eventCtx *ole.GUID

	isStale func() bool // optional. when it returns true, we should refresh sessions on the next call to SetVolume
}

// newWCASession creates a session that takes ownership of control and volume.
// if it fails, releasing them remains the caller's responsibility
func newWCASession(
	logger *zap.SugaredLogger,
	control *wca.IAudioSessionControl2,
	volume *wca.ISimpleAudioVolume,
	pid uint32,
	eventCtx *ole.GUID,
) (*wcaSession, error) {

	s := &wcaSession{
		control:  control,
		volume:   volume,
		pid:      pid,
		eventCtx: eventCtx,
	}

	// special treatment for system sounds session
	if pid == 0 {
		s.system = true
		s.name = systemSessionName
		s.humanReadableDesc = "system sounds"
	} else {

		// find our session's process name
		process, err := ps.FindProcess(int(pid))
		if err != nil {
			logger.Warnw("Failed to find process name by ID", "pid", pid, "error", err)
			return nil, fmt.Errorf("find process name by pid: %w", err)
		}

		// this PID may be invalid - this means the process has already been
		// closed and we shouldn't create a session for it.
		if process == nil {
			logger.Debugw("Process already exited, not creating audio session", "pid", pid)
			return nil, errNoSuchProcess
		}

		s.processName = process.Executable()
		s.name = s.processName
		s.humanReadableDesc = fmt.Sprintf("%s (pid %d)", s.processName, s.pid)

		s.processPath = resolveProcessPath(logger, int(s.pid))
	}

	// use a self-identifying session name e.g. deej.sessions.chrome
	s.logger = logger.Named(strings.TrimSuffix(s.Key(), ".exe"))
	s.logger.Debugw(sessionCreationLogMessage, "session", s)

	return s, nil
}

// resolveProcessPath returns the full executable path for the given PID.
// It checks the global process path cache first to avoid redundant WinAPI calls,
// which can be slow or blocked by anti-cheat software.
// On cache miss it calls GetProcessPath and stores the result.
// Errors are logged at Warn level for access-denied (anti-cheat indicator)
// and Debug level for all other failures.
func resolveProcessPath(logger *zap.SugaredLogger, pid int) string {
	if cached, ok := util.GlobalProcessPathCache.GetCached(pid); ok {
		return cached
	}

	path, err := util.GetProcessPath(pid)
	if err != nil {
		if util.IsAccessDeniedError(err) {
			// Access denied is a strong signal of anti-cheat or elevated-privilege process.
			// Log at Warn so it shows up in release builds and helps diagnose silent exits.
			logger.Warnw("Access denied getting process path — process may be protected by anti-cheat or run as admin; path-based matching will not work for this process",
				"pid", pid,
				"error", err)
		} else {
			logger.Debugw("Failed to get process path, will use process name only", "pid", pid, "error", err)
		}
		return ""
	}

	util.GlobalProcessPathCache.Set(pid, path)
	return path
}

func newMasterSession(
	logger *zap.SugaredLogger,
	volume *wca.IAudioEndpointVolume,
	eventCtx *ole.GUID,
	key string,
	loggerKey string,
	isStale func() bool,
) *masterSession {

	s := &masterSession{
		volume:   volume,
		eventCtx: eventCtx,
		isStale:  isStale,
	}

	s.logger = logger.Named(loggerKey)
	s.master = true
	s.name = key
	s.humanReadableDesc = key

	s.logger.Debugw(sessionCreationLogMessage, "session", s)

	return s
}

func (s *wcaSession) GetVolume() float32 {
	var level float32

	if err := s.volume.GetMasterVolume(&level); err != nil {
		s.logger.Warnw("Failed to get session volume", "error", err)
	}

	return level
}

func (s *wcaSession) SetVolume(v float32) error {
	if err := s.volume.SetMasterVolume(v, s.eventCtx); err != nil {
		s.logger.Warnw("Failed to set session volume", "error", err)
		return fmt.Errorf("adjust session volume: %w", err)
	}

	// mitigate expired sessions by checking the state whenever we change volumes
	var state uint32
	if err := s.control.GetState(&state); err != nil {
		s.logger.Warnw("Failed to get session state while setting volume", "error", err)
		return fmt.Errorf("get session state: %w", err)
	}

	if state == wca.AudioSessionStateExpired {
		s.logger.Warnw("Audio session expired, triggering session refresh")
		return errRefreshSessions
	}

	s.logger.Debugw("Adjusting session volume", "to", fmt.Sprintf("%.2f", v))

	return nil
}

func (s *wcaSession) GetMute() bool {
	var muted bool
	if err := s.volume.GetMute(&muted); err != nil {
		s.logger.Warnw("Failed to get session mute state", "error", err)
		return false
	}
	return muted
}

func (s *wcaSession) SetMute(v bool, silent bool) error {
	if err := s.volume.SetMute(v, s.eventCtx); err != nil {
		s.logger.Warnw("Failed to set session mute state", "error", err)
		return fmt.Errorf("set session mute: %w", err)
	}

	if !silent {
		s.logger.Debugw("Setting session mute state", "muted", v)
	}
	return nil
}

func (s *wcaSession) Release() {
	s.logger.Debug("Releasing audio session")

	s.volume.Release()
	s.control.Release()
}

func (s *wcaSession) ProcessPath() string {
	return s.processPath
}

func (s *wcaSession) String() string {
	return fmt.Sprintf(sessionStringFormat, s.humanReadableDesc, s.GetVolume())
}

func (s *masterSession) GetVolume() float32 {
	var level float32

	if err := s.volume.GetMasterVolumeLevelScalar(&level); err != nil {
		s.logger.Warnw("Failed to get session volume", "error", err)
	}

	return level
}

func (s *masterSession) SetVolume(v float32) error {
	if s.isStale != nil && s.isStale() {
		s.logger.Warnw("Session expired because default device has changed, triggering session refresh")
		return errRefreshSessions
	}

	if err := s.volume.SetMasterVolumeLevelScalar(v, s.eventCtx); err != nil {
		s.logger.Warnw("Failed to set session volume",
			"error", err,
			"volume", v)

		return fmt.Errorf("adjust session volume: %w", err)
	}

	s.logger.Debugw("Adjusting session volume", "to", fmt.Sprintf("%.2f", v))

	return nil
}

func (s *masterSession) GetMute() bool {
	var muted bool
	if err := s.volume.GetMute(&muted); err != nil {
		s.logger.Warnw("Failed to get master mute state", "error", err)
		return false
	}
	return muted
}

func (s *masterSession) SetMute(v bool, silent bool) error {
	if s.isStale != nil && s.isStale() {
		s.logger.Warnw("Session expired because default device has changed, triggering session refresh")
		return errRefreshSessions
	}

	if err := s.volume.SetMute(v, s.eventCtx); err != nil {
		s.logger.Warnw("Failed to set master mute state", "error", err)
		return fmt.Errorf("set master mute: %w", err)
	}

	if !silent {
		s.logger.Debugw("Setting master mute state", "muted", v)
	}
	return nil
}

func (s *masterSession) Release() {
	s.logger.Debug("Releasing audio session")

	s.volume.Release()
}

func (s *masterSession) ProcessPath() string {
	return "" // none!
}

func (s *masterSession) String() string {
	return fmt.Sprintf(sessionStringFormat, s.humanReadableDesc, s.GetVolume())
}
