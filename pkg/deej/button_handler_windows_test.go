package deej

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.uber.org/zap"
)

func newTestButtonHandler(steps ...ActionStep) *ButtonHandler {
	bh, _ := NewButtonHandler(&Deej{notifier: fakeNotifier{}}, zap.NewNop().Sugar())
	bh.config = &ButtonsMapping{Buttons: map[int]*ButtonConfig{
		0: {Single: &ButtonActionConfig{Exclusive: false, Steps: steps}},
	}}
	return bh
}

func pingStep(seconds string) ActionStep {
	return ActionStep{Type: ActionTypeExecute, App: "ping.exe", Args: []string{"-n", seconds, "127.0.0.1"}, Hide: true, Wait: true}
}

func TestExecuteWaitsForProcess(t *testing.T) {
	bh := newTestButtonHandler()
	if err := bh.executeAction(context.Background(), []ActionStep{pingStep("1")}, 0, "single", "key"); err != nil {
		t.Fatal(err)
	}
	if len(bh.trackedHandles) != 0 {
		t.Fatal("process is still tracked")
	}
}

func TestExecuteTimesOut(t *testing.T) {
	step := pingStep("20")
	step.WaitTimeout = 300

	start := time.Now()
	err := newTestButtonHandler().executeAction(context.Background(), []ActionStep{step}, 0, "single", "key")

	var actionErr *ActionError
	if !errors.As(err, &actionErr) || actionErr.Type != ErrorTimeout {
		t.Fatalf("unexpected error: %v", err)
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("took too long")
	}
}

// non-exclusive actions can run several times at once, and all of them must be cancelled
func TestCancelAllActions(t *testing.T) {
	bh := newTestButtonHandler(pingStep("20"))
	for i := 0; i < 2; i++ {
		if err := bh.HandleButtonPress(0, ButtonActionSingle); err != nil {
			t.Fatal(err)
		}
	}

	count := func() (actions int, handles int) {
		bh.actionsMutex.RLock()
		defer bh.actionsMutex.RUnlock()
		bh.processMutex.RLock()
		defer bh.processMutex.RUnlock()
		return len(bh.runningActions), len(bh.trackedHandles)
	}
	eventually(t, "both processes to start", func() bool { a, h := count(); return a == 2 && h == 2 })
	bh.CancelAllActions()
	eventually(t, "both actions to end", func() bool { a, h := count(); return a == 0 && h == 0 })
}

func TestWindowEnumerationDoesNotExhaustCallbacks(t *testing.T) {
	for i := 0; i < 2100; i++ {
		listWindows()
	}
	if len(listWindows()) == 0 {
		t.Skip("no windows")
	}
}
