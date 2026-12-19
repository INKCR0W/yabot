package release

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

func TestReadinessConfirmsAfterDelay(t *testing.T) {
	onTrial := stateJSON(imageVersion, newVersion, oldVersion, true)
	confirmed := stateJSON(imageVersion, newVersion, "", false)
	h := newHarness(t, newVersion)
	h.putState(t, onTrial)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := NewReadiness(ReadinessDeps{Manager: h.Manager})
		h.syncDir = func(string) error {
			if r.Ready() {
				t.Error("ready before the confirmation was saved")
			}
			return nil
		}
		if err := r.Start(ctx); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if r.Ready() || h.stateText(t) != onTrial {
			t.Error("ready before the first poll")
		}
		r.PollSucceeded()
		r.PollSucceeded()
		time.Sleep(59 * time.Second)
		synctest.Wait()
		if r.Ready() || h.stateText(t) != onTrial {
			t.Error("ready after 59 seconds")
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if got := h.stateText(t); !r.Ready() || got != confirmed {
			t.Errorf("after 60 seconds: ready = %t, state = %s, want %s", r.Ready(), got, confirmed)
		}
		if err := r.Stop(t.Context()); err != nil {
			t.Errorf("Stop: %v", err)
		}
	})
}

func TestReadinessCanceled(t *testing.T) {
	onTrial := stateJSON(imageVersion, newVersion, oldVersion, true)
	for _, tc := range []struct {
		name  string
		steps func(*Readiness, context.CancelFunc)
	}{
		{"before the first poll", func(r *Readiness, cancel context.CancelFunc) {
			cancel()
			r.PollSucceeded()
		}},
		{"early in the delay", func(r *Readiness, cancel context.CancelFunc) {
			r.PollSucceeded()
			time.Sleep(time.Second)
			cancel()
		}},
		{"at the end of the delay", func(r *Readiness, cancel context.CancelFunc) {
			r.PollSucceeded()
			time.Sleep(readyDelay - time.Millisecond)
			cancel()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, newVersion)
			h.putState(t, onTrial)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r := NewReadiness(ReadinessDeps{Manager: h.Manager})
				if err := r.Start(ctx); err != nil {
					t.Fatal(err)
				}
				tc.steps(r, cancel)
				stopCtx, cancelStop := context.WithTimeout(t.Context(), time.Second)
				defer cancelStop()
				if err := r.Stop(stopCtx); err != nil {
					t.Errorf("Stop: %v", err)
				}
				time.Sleep(time.Hour)
				if r.Ready() || h.stateText(t) != onTrial {
					t.Errorf("ready = %t, state = %s, want an untouched trial", r.Ready(), h.stateText(t))
				}
			})
		})
	}
}

func TestReadinessStopHonorsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := NewReadiness(ReadinessDeps{Manager: newHarness(t, "").Manager})
		if err := r.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := r.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Stop = %v, want deadline exceeded", err)
		}
	})
}

func TestReadinessLeavesOtherStates(t *testing.T) {
	for _, tc := range []struct{ name, running, state string }{
		{"image without state", "", ""},
		{"image running as fallback", "", stateJSON(imageVersion, newVersion, "", true)},
		{"image replaced", "", stateJSON("v1.0.2", newVersion, "", true)},
		{"image of the version on trial", "", stateJSON("v1.0.2", imageVersion, "", true)},
		{"previous release after a failed state write", oldVersion, stateJSON(imageVersion, newVersion, oldVersion, true)},
		{"already confirmed", newVersion, stateJSON(imageVersion, newVersion, oldVersion, false)},
		{"corrupt state", newVersion, "{"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, tc.running)
			if tc.state != "" {
				h.putState(t, tc.state)
			}
			becomeReady(t, h)
			if got := h.stateText(t); got != tc.state {
				t.Errorf("state = %s, want %s", got, tc.state)
			}
			h.assertErrorLogged(t, tc.name == "corrupt state")
		})
	}
}

func TestReadyDespiteFailedConfirmation(t *testing.T) {
	h := newHarness(t, newVersion)
	onTrial := stateJSON(imageVersion, newVersion, "", true)
	h.putState(t, onTrial)
	h.blockStateWrite(t)
	becomeReady(t, h)
	if got := h.stateText(t); got != onTrial {
		t.Errorf("state = %s, want %s", got, onTrial)
	}
	h.assertErrorLogged(t, true)
}

func becomeReady(t *testing.T, h *harness) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		r := NewReadiness(ReadinessDeps{Manager: h.Manager})
		if err := r.Start(t.Context()); err != nil {
			t.Fatal(err)
		}
		r.PollSucceeded()
		time.Sleep(readyDelay)
		synctest.Wait()
		if !r.Ready() {
			t.Error("not ready")
		}
	})
}
