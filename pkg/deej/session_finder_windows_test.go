package deej

import (
	"runtime"
	"testing"
	"time"

	"go.uber.org/zap"
)

// uses the actual audio devices, but only reads from them
func TestRealSessionFinder(t *testing.T) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	finder, err := newSessionFinder(zap.NewNop().Sugar())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := finder.GetAllDevices(); err != nil {
		t.Skip("audio is unavailable: ", err)
	}

	if _, err := finder.GetAllSessions(); err != nil {
		t.Skip("audio is unavailable: ", err)
	}

	for end := time.Now().Add(2 * time.Second); time.Now().Before(end); {
		sessions, err := finder.GetAllSessions()
		if err != nil {
			t.Fatal(err)
		}
		for _, session := range sessions {
			session.GetVolume()
			session.Release()
		}

		// make it recover from losing the enumerator, too
		finder.(*wcaSessionFinder).releaseDeviceEnumerator()
	}

	if err := finder.Release(); err != nil {
		t.Fatal(err)
	}
}
