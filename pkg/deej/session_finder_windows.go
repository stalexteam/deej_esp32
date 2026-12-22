package deej

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"

	ole "github.com/go-ole/go-ole"
	wca "github.com/moutend/go-wca"
	"github.com/stalexteam/deej_esp32/pkg/deej/util"
	"go.uber.org/zap"
)

// wcaSessionFinder owns every COM object deej uses, directly or through the sessions it creates.
// COM is initialized per OS thread, so all methods (and all methods of the returned sessions) must be
// called from the same goroutine, locked to its OS thread. sessionMap's worker takes care of that.
type wcaSessionFinder struct {
	logger        *zap.SugaredLogger
	sessionLogger *zap.SugaredLogger

	eventCtx *ole.GUID // needed for some session actions to successfully notify other audio consumers

	comInitialized     bool
	loggedMissingInput bool

	// needed for device change notifications
	mmDeviceEnumerator       *wca.IMMDeviceEnumerator
	mmNotificationClient     *wca.IMMNotificationClient
	notificationClientActive bool

	// incremented from a system thread whenever a default device changes.
	// default master sessions created under an older generation are stale
	defaultDeviceGeneration atomic.Uint64
}

// audioDevice describes a single active audio endpoint, valid only during forEachDevice
type audioDevice struct {
	endpoint     *wca.IMMDevice
	friendlyName string // i.e. "Headphones (Realtek Audio)"
	description  string // i.e. "Headphones"
	dataFlow     uint32
}

const (

	// there's no real mystery here, it's just a random GUID
	myteriousGUID = "{1ec920a1-7db8-44ba-9779-e5d28ed9f330}"

	// prefix for device sessions in logger
	deviceSessionFormat = "device.%s"

	comAlreadyInitialized = 0x00000001 // S_FALSE
	comNoInterface        = 0x80004002 // E_NOINTERFACE
	comElementNotFound    = 0x80070490 // HRESULT_FROM_WIN32(ERROR_NOT_FOUND)

	variantTypeLPWSTR = 31 // VT_LPWSTR
)

var iidIMMNotificationClient = ole.NewGUID("{7991EEC9-7E89-4D85-8390-6C703CEC60C0}")

func newSessionFinder(logger *zap.SugaredLogger) (SessionFinder, error) {
	sf := &wcaSessionFinder{
		logger:        logger.Named("session_finder"),
		sessionLogger: logger.Named("sessions"),
		eventCtx:      ole.NewGUID(myteriousGUID),
	}

	sf.logger.Debug("Created WCA session finder instance")

	return sf, nil
}

func (sf *wcaSessionFinder) GetAllSessions() ([]Session, error) {
	sessions, err := sf.collectSessions()
	if err != nil {
		for _, session := range sessions {
			session.Release()
		}

		// the audio service may have been restarted, in which case our enumerator is dead. get a new one next time
		sf.releaseDeviceEnumerator()

		return nil, err
	}

	// this is the only place with a complete list of active audio sessions (and thus their PIDs)
	sf.evictStaleProcessPathCache(sessions)

	return sessions, nil
}

func (sf *wcaSessionFinder) GetAllDevices() ([]AudioDeviceInfo, error) {
	devices := []AudioDeviceInfo{}

	if err := sf.prepare(); err != nil {
		return nil, err
	}

	err := sf.forEachDevice(func(device audioDevice) error {
		deviceType := "Output"
		if device.dataFlow == wca.ECapture {
			deviceType = "Input"
		}

		devices = append(devices, AudioDeviceInfo{
			Name:        device.friendlyName,
			Type:        deviceType,
			Description: device.description,
		})

		return nil
	})
	if err != nil {
		return nil, err
	}

	return devices, nil
}

func (sf *wcaSessionFinder) Release() error {
	sf.releaseDeviceEnumerator()

	if sf.comInitialized {
		ole.CoUninitialize()
		sf.comInitialized = false
	}

	sf.logger.Debug("Released WCA session finder instance")

	return nil
}

// collectSessions returns the sessions gathered so far even if it fails, so that the caller can release them
func (sf *wcaSessionFinder) collectSessions() ([]Session, error) {
	sessions := []Session{}

	if err := sf.prepare(); err != nil {
		return sessions, err
	}

	// receive notifications whenever the default device changes (only do this once)
	if err := sf.registerDefaultDeviceChangeCallback(); err != nil {
		sf.logger.Warnw("Failed to register default device change callback", "error", err)
		return sessions, fmt.Errorf("register default device change callback: %w", err)
	}

	// read the generation before looking up the devices, so that a change in between marks our sessions as stale
	generation := sf.defaultDeviceGeneration.Load()
	isStale := func() bool {
		return sf.defaultDeviceGeneration.Load() != generation
	}

	// get the currently active default output and input devices. either can be nil if there's no such device
	defaultOutputEndpoint, defaultInputEndpoint, err := sf.getDefaultAudioEndpoints()
	if err != nil {
		sf.logger.Warnw("Failed to get default audio endpoints", "error", err)
		return sessions, fmt.Errorf("get default audio endpoints: %w", err)
	}

	if defaultInputEndpoint != nil {
		defer defaultInputEndpoint.Release()
	}

	// get the master output session
	if defaultOutputEndpoint != nil {
		defer defaultOutputEndpoint.Release()

		masterOut, err := sf.getMasterSession(defaultOutputEndpoint, masterSessionName, masterSessionName, isStale)
		if err != nil {
			sf.logger.Warnw("Failed to get master audio output session", "error", err)
			return sessions, fmt.Errorf("get master audio output session: %w", err)
		}

		sessions = append(sessions, masterOut)
	}

	// get the master input session, if a default input device exists
	if defaultInputEndpoint != nil {
		masterIn, err := sf.getMasterSession(defaultInputEndpoint, inputSessionName, inputSessionName, isStale)
		if err != nil {
			sf.logger.Warnw("Failed to get master audio input session", "error", err)
			return sessions, fmt.Errorf("get master audio input session: %w", err)
		}

		sessions = append(sessions, masterIn)
	}

	// enumerate all devices and make their "master" sessions bindable by friendly name;
	// for output devices, this is also where we enumerate process sessions
	err = sf.forEachDevice(func(device audioDevice) error {
		return sf.addDeviceSessions(device, &sessions)
	})
	if err != nil {
		sf.logger.Warnw("Failed to enumerate device sessions", "error", err)
		return sessions, fmt.Errorf("enumerate device sessions: %w", err)
	}

	return sessions, nil
}

// prepare initializes COM on the current thread and ensures we have a device enumerator
func (sf *wcaSessionFinder) prepare() error {
	if !sf.comInitialized {

		// device change notifications arrive on system threads, so use the multithreaded apartment:
		// a single-threaded one would require this thread to pump window messages
		if err := ole.CoInitializeEx(0, ole.COINIT_MULTITHREADED); err != nil && !isOleError(err, comAlreadyInitialized) {
			sf.logger.Warnw("Failed to call CoInitializeEx", "error", err)
			return fmt.Errorf("call CoInitializeEx: %w", err)
		}

		sf.comInitialized = true
	}

	if sf.mmDeviceEnumerator == nil {
		if err := wca.CoCreateInstance(
			wca.CLSID_MMDeviceEnumerator,
			0,
			wca.CLSCTX_ALL,
			wca.IID_IMMDeviceEnumerator,
			&sf.mmDeviceEnumerator,
		); err != nil {
			sf.mmDeviceEnumerator = nil
			sf.logger.Warnw("Failed to call CoCreateInstance", "error", err)
			return fmt.Errorf("get device enumerator: call CoCreateInstance: %w", err)
		}
	}

	return nil
}

func (sf *wcaSessionFinder) releaseDeviceEnumerator() {
	if sf.mmDeviceEnumerator == nil {
		return
	}

	// go-wca doesn't implement unregistering, so call it through the vtable
	if sf.notificationClientActive {
		hr, _, _ := syscall.SyscallN(
			sf.mmDeviceEnumerator.VTable().UnregisterEndpointNotificationCallback,
			uintptr(unsafe.Pointer(sf.mmDeviceEnumerator)),
			uintptr(unsafe.Pointer(sf.mmNotificationClient)))
		if hr != 0 {
			sf.logger.Debugw("Failed to unregister default device change callback", "error", ole.NewError(hr))
		}

		sf.notificationClientActive = false
	}

	sf.mmDeviceEnumerator.Release()
	sf.mmDeviceEnumerator = nil
}

func (sf *wcaSessionFinder) getDefaultAudioEndpoints() (*wca.IMMDevice, *wca.IMMDevice, error) {

	// get the default audio endpoints as IMMDevice instances
	var mmOutDevice *wca.IMMDevice
	var mmInDevice *wca.IMMDevice

	if err := sf.mmDeviceEnumerator.GetDefaultAudioEndpoint(wca.ERender, wca.EConsole, &mmOutDevice); err != nil {
		if !isOleError(err, comElementNotFound) {
			sf.logger.Warnw("Failed to call GetDefaultAudioEndpoint (out)", "error", err)
			return nil, nil, fmt.Errorf("call GetDefaultAudioEndpoint (out): %w", err)
		}

		sf.logger.Warn("No default output device detected, proceeding without it (\"master\" will not work)")
		mmOutDevice = nil
	}

	// allow this call to fail (not all users have a microphone connected)
	if err := sf.mmDeviceEnumerator.GetDefaultAudioEndpoint(wca.ECapture, wca.EConsole, &mmInDevice); err != nil {
		if !sf.loggedMissingInput {
			sf.logger.Warn("No default input device detected, proceeding without it (\"mic\" will not work)")
			sf.loggedMissingInput = true
		}

		mmInDevice = nil
	} else {
		sf.loggedMissingInput = false
	}

	return mmOutDevice, mmInDevice, nil
}

func (sf *wcaSessionFinder) registerDefaultDeviceChangeCallback() error {
	if sf.notificationClientActive {
		return nil
	}

	// callbacks are a limited per-process resource that's never freed, so only ever create them once.
	// their parameters must match the interface exactly, even if unused: in 32-bit builds it's the callback
	// that removes them from the stack, so a mismatch corrupts the stack of the system thread calling it
	if sf.mmNotificationClient == nil {
		refCount := syscall.NewCallback(sf.refCountCallback)

		sf.mmNotificationClient = &wca.IMMNotificationClient{
			VTable: &wca.IMMNotificationClientVtbl{
				QueryInterface: syscall.NewCallback(sf.queryInterfaceCallback),
				AddRef:         refCount,
				Release:        refCount,

				// noops, except for OnDefaultDeviceChanged. that one's gold
				OnDeviceStateChanged:   syscall.NewCallback(func(this, deviceID, newState uintptr) uintptr { return 0 }),
				OnDeviceAdded:          syscall.NewCallback(func(this, deviceID uintptr) uintptr { return 0 }),
				OnDeviceRemoved:        syscall.NewCallback(func(this, deviceID uintptr) uintptr { return 0 }),
				OnPropertyValueChanged: newPropertyValueChangedCallback(),
				OnDefaultDeviceChanged: syscall.NewCallback(sf.defaultDeviceChangedCallback),
			},
		}
	}

	if err := sf.mmDeviceEnumerator.RegisterEndpointNotificationCallback(sf.mmNotificationClient); err != nil {
		sf.logger.Warnw("Failed to call RegisterEndpointNotificationCallback", "error", err)
		return fmt.Errorf("call RegisterEndpointNotificationCallback: %w", err)
	}

	sf.notificationClientActive = true

	return nil
}

// getMasterSession creates a session controlling the volume of an entire device.
// isStale is optional, and tells the session whether it no longer represents the default device
func (sf *wcaSessionFinder) getMasterSession(
	mmDevice *wca.IMMDevice,
	key string,
	loggerKey string,
	isStale func() bool,
) (*masterSession, error) {

	var audioEndpointVolume *wca.IAudioEndpointVolume

	if err := mmDevice.Activate(wca.IID_IAudioEndpointVolume, wca.CLSCTX_ALL, nil, &audioEndpointVolume); err != nil {
		sf.logger.Warnw("Failed to activate AudioEndpointVolume for master session", "error", err)
		return nil, fmt.Errorf("activate master session: %w", err)
	}

	return newMasterSession(sf.sessionLogger, audioEndpointVolume, sf.eventCtx, key, loggerKey, isStale), nil
}

// forEachDevice calls f for every active audio device. devices can disappear or misbehave at any moment,
// so a failure to handle one of them is logged and doesn't prevent handling the others
func (sf *wcaSessionFinder) forEachDevice(f func(device audioDevice) error) error {

	// get list of devices
	var deviceCollection *wca.IMMDeviceCollection

	if err := sf.mmDeviceEnumerator.EnumAudioEndpoints(wca.EAll, wca.DEVICE_STATE_ACTIVE, &deviceCollection); err != nil {
		return fmt.Errorf("enumerate active audio endpoints: %w", err)
	}
	defer deviceCollection.Release()

	// check how many devices there are
	var deviceCount uint32

	if err := deviceCollection.GetCount(&deviceCount); err != nil {
		return fmt.Errorf("get device count from device collection: %w", err)
	}

	for deviceIdx := uint32(0); deviceIdx < deviceCount; deviceIdx++ {
		if err := sf.handleDevice(deviceCollection, deviceIdx, f); err != nil {
			sf.logger.Warnw("Failed to handle audio device, skipping it", "deviceIdx", deviceIdx, "error", err)
		}
	}

	return nil
}

func (sf *wcaSessionFinder) handleDevice(
	deviceCollection *wca.IMMDeviceCollection,
	deviceIdx uint32,
	f func(device audioDevice) error,
) error {

	// get its IMMDevice instance
	var endpoint *wca.IMMDevice

	if err := deviceCollection.Item(deviceIdx, &endpoint); err != nil {
		return fmt.Errorf("get device from device collection: %w", err)
	}
	defer endpoint.Release()

	// get its IMMEndpoint instance to figure out if it's an output device
	dispatch, err := endpoint.QueryInterface(wca.IID_IMMEndpoint)
	if err != nil {
		return fmt.Errorf("query device IMMEndpoint: %w", err)
	}

	// receive a useful object instead of our dispatch
	endpointType := (*wca.IMMEndpoint)(unsafe.Pointer(dispatch))
	defer endpointType.Release()

	device := audioDevice{endpoint: endpoint}

	if err := endpointType.GetDataFlow(&device.dataFlow); err != nil {
		return fmt.Errorf("get device data flow: %w", err)
	}

	// query the device's property store for its description and friendly name
	var propertyStore *wca.IPropertyStore

	if err := endpoint.OpenPropertyStore(wca.STGM_READ, &propertyStore); err != nil {
		return fmt.Errorf("open device property store: %w", err)
	}
	defer propertyStore.Release()

	if device.friendlyName, err = getStringProperty(propertyStore, &wca.PKEY_Device_FriendlyName); err != nil {
		return fmt.Errorf("get device friendly name: %w", err)
	}

	if device.description, err = getStringProperty(propertyStore, &wca.PKEY_Device_DeviceDesc); err != nil {
		sf.logger.Debugw("Failed to get description for device", "deviceIdx", deviceIdx, "error", err)
	}

	sf.logger.Debugw("Enumerated device info",
		"deviceIdx", deviceIdx,
		"deviceDescription", device.description,
		"deviceFriendlyName", device.friendlyName,
		"dataFlow", device.dataFlow)

	return f(device)
}

// getStringProperty reads a string from a property store. a missing property is reported by the system as a success
// with an empty variant, and PROPVARIANT.String() blindly dereferences its value, so the type must be checked first
func getStringProperty(propertyStore *wca.IPropertyStore, key *wca.PropertyKey) (string, error) {
	value := &wca.PROPVARIANT{}

	if err := propertyStore.GetValue(key, value); err != nil {
		return "", err
	}

	if value.VT != variantTypeLPWSTR || uintptr(value.Val) == 0 {
		return "", fmt.Errorf("property is not a string (variant type %d)", value.VT)
	}

	return value.String(), nil
}

func (sf *wcaSessionFinder) addDeviceSessions(device audioDevice, sessions *[]Session) error {

	// if the device is an output device, enumerate and add its per-process audio sessions
	if device.dataFlow == wca.ERender {
		if err := sf.enumerateAndAddProcessSessions(device.endpoint, device.friendlyName, sessions); err != nil {
			sf.logger.Warnw("Failed to enumerate and add process sessions for device",
				"deviceFriendlyName", device.friendlyName,
				"error", err)
		}
	}

	// for all devices (both input and output), add a named "master" session that can be addressed
	// by using the device's friendly name (as appears when the user left-clicks the speaker icon in the tray)
	newSession, err := sf.getMasterSession(device.endpoint,
		device.friendlyName,
		fmt.Sprintf(deviceSessionFormat, strings.ToLower(device.description)),
		nil)
	if err != nil {
		return fmt.Errorf("get device master session: %w", err)
	}

	*sessions = append(*sessions, newSession)

	return nil
}

func (sf *wcaSessionFinder) enumerateAndAddProcessSessions(
	endpoint *wca.IMMDevice,
	endpointFriendlyName string,
	sessions *[]Session,
) error {

	sf.logger.Debugw("Enumerating and adding process sessions for audio output device",
		"deviceFriendlyName", endpointFriendlyName)

	// query the given IMMDevice's IAudioSessionManager2 interface
	var audioSessionManager2 *wca.IAudioSessionManager2

	if err := endpoint.Activate(
		wca.IID_IAudioSessionManager2,
		wca.CLSCTX_ALL,
		nil,
		&audioSessionManager2,
	); err != nil {
		return fmt.Errorf("activate endpoint as IAudioSessionManager2: %w", err)
	}
	defer audioSessionManager2.Release()

	// get its IAudioSessionEnumerator
	var sessionEnumerator *wca.IAudioSessionEnumerator

	// this can fail if the audio engine is restarting or the device was just unplugged
	if err := audioSessionManager2.GetSessionEnumerator(&sessionEnumerator); err != nil {
		return fmt.Errorf("get session enumerator: %w", err)
	}
	defer sessionEnumerator.Release()

	// check how many audio sessions there are
	var sessionCount int

	if err := sessionEnumerator.GetCount(&sessionCount); err != nil {
		return fmt.Errorf("get session count: %w", err)
	}

	sf.logger.Debugw("Got session count from session enumerator", "count", sessionCount)

	// sessions can expire while we're going through them, so skip the ones that fail
	for sessionIdx := 0; sessionIdx < sessionCount; sessionIdx++ {
		newSession, err := sf.getProcessSession(sessionEnumerator, sessionIdx)
		if err != nil {
			if errors.Is(err, errNoSuchProcess) || errors.Is(err, errSessionExpired) {
				sf.logger.Debugw("Skipping dead audio session", "sessionIdx", sessionIdx, "reason", err)
			} else {
				sf.logger.Warnw("Failed to get audio session, skipping it", "sessionIdx", sessionIdx, "error", err)
			}

			continue
		}

		*sessions = append(*sessions, newSession)
	}

	return nil
}

func (sf *wcaSessionFinder) getProcessSession(
	sessionEnumerator *wca.IAudioSessionEnumerator,
	sessionIdx int,
) (*wcaSession, error) {

	// get the IAudioSessionControl
	var audioSessionControl *wca.IAudioSessionControl
	if err := sessionEnumerator.GetSession(sessionIdx, &audioSessionControl); err != nil {
		return nil, fmt.Errorf("get session from enumerator: %w", err)
	}
	defer audioSessionControl.Release()

	// query its IAudioSessionControl2
	dispatch, err := audioSessionControl.QueryInterface(wca.IID_IAudioSessionControl2)
	if err != nil {
		return nil, fmt.Errorf("query session IAudioSessionControl2: %w", err)
	}

	// receive a useful object instead of our dispatch
	audioSessionControl2 := (*wca.IAudioSessionControl2)(unsafe.Pointer(dispatch))

	// from here on, the new session owns this object - unless we fail to create one
	created := false
	defer func() {
		if !created {
			audioSessionControl2.Release()
		}
	}()

	// setting the volume of an expired session requests a session refresh.
	// returning such a session from here would make every slider move trigger another refresh
	var state uint32
	if err := audioSessionControl2.GetState(&state); err != nil {
		return nil, fmt.Errorf("get session state: %w", err)
	}

	if state == wca.AudioSessionStateExpired {
		return nil, errSessionExpired
	}

	var pid uint32

	// get the session's PID
	if err := audioSessionControl2.GetProcessId(&pid); err != nil {

		// if this is the system sounds session, GetProcessId will error with an undocumented
		// AUDCLNT_S_NO_CURRENT_PROCESS (0x889000D) - this is fine, we actually want to treat it a bit differently
		// The first part of this condition will be true if the call to IsSystemSoundsSession fails
		// The second part will be true if the original error mesage from GetProcessId doesn't contain this magical
		// error code (in decimal format).
		isSystemSoundsErr := audioSessionControl2.IsSystemSoundsSession()
		if isSystemSoundsErr != nil && !strings.Contains(err.Error(), "143196173") {

			// of course, if it's not the system sounds session, we got a problem
			return nil, fmt.Errorf("query session pid (system sounds check: %v): %w", isSystemSoundsErr, err)
		}

		// update 2020/08/31: this is also the exact case for UWP applications, so we should no longer override the PID.
		// it will successfully update whenever we call GetProcessId for e.g. Video.UI.exe, despite the error being non-nil.
	}

	// get its ISimpleAudioVolume
	dispatch, err = audioSessionControl2.QueryInterface(wca.IID_ISimpleAudioVolume)
	if err != nil {
		return nil, fmt.Errorf("query session ISimpleAudioVolume: %w", err)
	}

	// make it useful, again
	simpleAudioVolume := (*wca.ISimpleAudioVolume)(unsafe.Pointer(dispatch))

	// create the deej session object
	newSession, err := newWCASession(sf.sessionLogger, audioSessionControl2, simpleAudioVolume, pid, sf.eventCtx)
	if err != nil {
		simpleAudioVolume.Release()
		return nil, fmt.Errorf("create wca session: %w", err)
	}

	created = true

	return newSession, nil
}

// evictStaleProcessPathCache removes cached process paths for PIDs that are no longer
// present in the current set of audio sessions. This prevents the cache from growing
// unboundedly and ensures stale paths don't linger after a process exits.
func (sf *wcaSessionFinder) evictStaleProcessPathCache(sessions []Session) {

	// collect all active PIDs (master/system sessions have no PID)
	activePIDs := make([]int, 0, len(sessions))
	for _, session := range sessions {
		if processSession, ok := session.(*wcaSession); ok && processSession.pid > 0 {
			activePIDs = append(activePIDs, int(processSession.pid))
		}
	}

	if evicted := util.GlobalProcessPathCache.EvictStale(activePIDs); evicted > 0 {
		sf.logger.Debugw("Evicted stale process path cache entries",
			"evicted", evicted,
			"remaining", util.GlobalProcessPathCache.Size())
	}
}

// the callbacks below are called by the system, on its own threads

func (sf *wcaSessionFinder) defaultDeviceChangedCallback(
	this *wca.IMMNotificationClient,
	EDataFlow, eRole uint32,
	lpcwstr uintptr,
) (hResult uintptr) {

	// this is called multiple times in quick succession, based on the default device's assigned media roles.
	// it only marks sessions as stale, so there's no harm in that
	sf.defaultDeviceGeneration.Add(1)

	return
}

func (sf *wcaSessionFinder) queryInterfaceCallback(
	this uintptr,
	iid *ole.GUID,
	object *uintptr,
) (hResult uintptr) {

	if ole.IsEqualGUID(iid, ole.IID_IUnknown) || ole.IsEqualGUID(iid, iidIMMNotificationClient) {
		*object = this
		return
	}

	*object = 0

	return comNoInterface
}

// our notification client is never freed, so there's nothing to actually count
func (sf *wcaSessionFinder) refCountCallback(this uintptr) uintptr {
	return 1
}

// newPropertyValueChangedCallback creates a noop callback. its last parameter is a 20 byte struct passed by value,
// which takes 5 stack slots in 32-bit builds, but is passed as a pointer in 64-bit ones
func newPropertyValueChangedCallback() uintptr {
	if unsafe.Sizeof(uintptr(0)) == 4 {
		return syscall.NewCallback(func(this, deviceID, key1, key2, key3, key4, key5 uintptr) uintptr { return 0 })
	}

	return syscall.NewCallback(func(this, deviceID, key uintptr) uintptr { return 0 })
}

func isOleError(err error, code uintptr) bool {
	var oleError *ole.OleError
	return errors.As(err, &oleError) && oleError.Code() == code
}
