package settings

import (
	"context"
	"errors"

	"github.com/INKCR0W/yabot/internal/platform/store"
	"github.com/VictoriaMetrics/metrics"
)

type registryMetrics struct {
	patchOK       *metrics.Counter
	patchInvalid  *metrics.Counter
	patchConflict *metrics.Counter
	patchError    *metrics.Counter
	patchRejected *metrics.Counter
	loadErrors    *metrics.Counter
}

func newRegistryMetrics(set *metrics.Set) registryMetrics {
	if set == nil {
		return registryMetrics{}
	}
	return registryMetrics{
		patchOK:       set.GetOrCreateCounter(`yabot_settings_patch_total{outcome="ok"}`),
		patchInvalid:  set.GetOrCreateCounter(`yabot_settings_patch_total{outcome="invalid"}`),
		patchConflict: set.GetOrCreateCounter(`yabot_settings_patch_total{outcome="conflict"}`),
		patchError:    set.GetOrCreateCounter(`yabot_settings_patch_total{outcome="error"}`),
		patchRejected: set.GetOrCreateCounter(`yabot_settings_patch_total{outcome="rejected"}`),
		loadErrors:    set.GetOrCreateCounter("yabot_settings_load_errors_total"),
	}
}

func (r *Registry) countPatch(err error) (expected bool) {
	counter := r.metrics.patchError
	switch {
	case err == nil:
		counter = r.metrics.patchOK
	case errors.Is(err, ErrInvalid):
		counter, expected = r.metrics.patchInvalid, true
	case errors.Is(err, ErrConflict):
		counter, expected = r.metrics.patchConflict, true
	// A canceled request reaches the writer wrapped in *store.OpError and is still expected.
	case errors.Is(err, ErrUnknownFeature), errors.Is(err, ErrChatUnavailable), errors.Is(err, store.ErrBusy),
		errors.Is(err, store.ErrAborted), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		counter, expected = r.metrics.patchRejected, true
	}
	if counter != nil {
		counter.Inc()
	}
	return expected
}
