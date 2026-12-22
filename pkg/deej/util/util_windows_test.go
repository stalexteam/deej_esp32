package util

import (
	"fmt"
	"syscall"
	"testing"
	"time"
)

// the Go runtime kills the process after creating 2000 callbacks
func TestCurrentWindowLookupDoesNotExhaustCallbacks(t *testing.T) {
	for i := 0; i < 2100; i++ {
		currentWindowLock.Lock()
		getChildWindowPIDs(0) // enumerates all top-level windows
		currentWindowLock.Unlock()
	}

	lastGetCurrentWindowCall = time.Time{}
	if _, err := getCurrentWindowProcessNames(); err != nil {
		t.Fatal(err)
	}
}

func TestIsAccessDeniedErrorUnwraps(t *testing.T) {
	if !IsAccessDeniedError(fmt.Errorf("open process: %w", syscall.ERROR_ACCESS_DENIED)) {
		t.Fatal("wrapped access denied error isn't recognized")
	}
}
