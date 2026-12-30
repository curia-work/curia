package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/plugins"
)

const (
	defaultWidgetManualCooldown = 2 * time.Second
)

// PluginWidgetSnapshot is the JSON representation of a single declarative plugin
// UI widget returned by GET /api/plugins/widgets and POST .../refresh.
type PluginWidgetSnapshot struct {
	Plugin           string              `json:"plugin"`
	PluginVersion    string              `json:"plugin_version,omitempty"`
	ID               string              `json:"id"`
	Title            string              `json:"title"`
	Slots            []string            `json:"slots"`
	RefreshSeconds   int                 `json:"refresh_seconds"`
	TimeoutMs        int                 `json:"timeout_ms"`
	Loading          bool                `json:"loading"`
	Stale            bool                `json:"stale"`
	UpdatedAt        string              `json:"updated_at,omitempty"`
	Error            string              `json:"error,omitempty"`
	CircuitOpen      bool                `json:"circuit_open,omitempty"`
	CircuitOpenUntil string              `json:"circuit_open_until,omitempty"`
	Data             *plugins.WidgetData `json:"data,omitempty"`
}

type widgetRefreshCall struct {
	done chan struct{}
}

type widgetCacheEntry struct {
	data                *plugins.WidgetData
	updatedAt           time.Time
	lastAttemptAt       time.Time
	lastError           string
	consecutiveFailures int
	circuitOpenUntil    time.Time
	inflight            *widgetRefreshCall
}

// pluginWidgetHub manages safe, non-blocking, singleflight-deduplicated
// execution, caching, rate limiting, and circuit breaking for declarative
// plugin Workbench UI widgets.
type pluginWidgetHub struct {
	daemon            *Daemon
	minManualInterval time.Duration
	now               func() time.Time

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.Mutex
	stopped bool
	cache   map[string]*widgetCacheEntry
}

func newPluginWidgetHub(d *Daemon) *pluginWidgetHub {
	ctx, cancel := context.WithCancel(context.Background())
	return &pluginWidgetHub{
		daemon:            d,
		minManualInterval: defaultWidgetManualCooldown,
		now:               time.Now,
		ctx:               ctx,
		cancel:            cancel,
		cache:             map[string]*widgetCacheEntry{},
	}
}

func (h *pluginWidgetHub) nowTime() time.Time {
	if h != nil && h.now != nil {
		return h.now()
	}
	return time.Now()
}

func (h *pluginWidgetHub) Stop() {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.stopped = true
	h.mu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
	h.wg.Wait()
}

func widgetCacheKey(pluginName, widgetID string) string {
	return pluginName + ":" + widgetID
}

func (h *pluginWidgetHub) manager() *plugins.Manager {
	if h == nil || h.daemon == nil {
		return nil
	}
	if h.daemon.PluginManager != nil {
		return h.daemon.PluginManager
	}
	if prp, ok := h.daemon.Providers.Plugins.(PluginRegistryProvider); ok {
		return prp.Manager()
	}
	return nil
}

// ListSnapshots returns all discovered declarative plugin widgets with their
// cached render state. For missing or expired cache entries (or when
// forceRefresh is true), it triggers non-blocking singleflight background
// refreshes so HTTP responses and /api/state are never stalled by slow probes.
func (h *pluginWidgetHub) ListSnapshots(ctx context.Context, slotFilter string, forceRefresh bool) []PluginWidgetSnapshot {
	mgr := h.manager()
	if mgr == nil {
		return []PluginWidgetSnapshot{}
	}
	discovered := mgr.DiscoverWidgets(ctx)
	if len(discovered) == 0 {
		h.pruneCache(nil)
		return []PluginWidgetSnapshot{}
	}

	slotFilter = strings.ToLower(strings.TrimSpace(slotFilter))
	now := h.nowTime()
	activeKeys := make(map[string]bool)
	out := make([]PluginWidgetSnapshot, 0)

	for _, wp := range discovered {
		rec := wp.Record
		pluginName := rec.Plugin.Name
		pluginCircuit := mgr.CircuitStatus(pluginName)

		for _, spec := range wp.Widgets {
			key := widgetCacheKey(pluginName, spec.ID)
			activeKeys[key] = true

			if slotFilter != "" && !spec.HasSlot(slotFilter) {
				continue
			}

			refreshInterval := time.Duration(spec.EffectiveRefreshSeconds()) * time.Second
			h.mu.Lock()
			ent := h.cache[key]
			if ent == nil {
				ent = &widgetCacheEntry{}
				h.cache[key] = ent
			}
			circuitOpen, circuitUntil := effectiveCircuitStateLocked(ent, now, pluginCircuit)

			needsRefresh := false
			if !circuitOpen && !h.stopped && ent.inflight == nil {
				if forceRefresh {
					if ent.lastAttemptAt.IsZero() || now.Sub(ent.lastAttemptAt) >= h.minManualInterval {
						needsRefresh = true
					}
				} else if ent.updatedAt.IsZero() && ent.lastAttemptAt.IsZero() {
					// Initial demand-driven fetch.
					needsRefresh = true
				} else if !ent.updatedAt.IsZero() && now.Sub(ent.updatedAt) >= refreshInterval {
					needsRefresh = true
				} else if ent.updatedAt.IsZero() && !ent.lastAttemptAt.IsZero() && now.Sub(ent.lastAttemptAt) >= refreshInterval {
					// Previous attempt failed before circuit opened; retry at refresh cadence.
					needsRefresh = true
				}
			}

			var startedCall *widgetRefreshCall
			if needsRefresh {
				startedCall = &widgetRefreshCall{done: make(chan struct{})}
				ent.inflight = startedCall
				ent.lastAttemptAt = now
			}

			snap := h.buildSnapshotLocked(rec, spec, ent, now, circuitOpen, circuitUntil)
			h.mu.Unlock()

			if startedCall != nil {
				h.launchRefresh(mgr, rec, spec, key, startedCall)
			}
			out = append(out, snap)
		}
	}

	h.pruneCache(activeKeys)
	return out
}

// RefreshNow executes (or joins an in-flight singleflight) refresh for a
// specific plugin widget, honoring rate limiting and timeout protection.
func (h *pluginWidgetHub) RefreshNow(ctx context.Context, pluginName, widgetID string) (*PluginWidgetSnapshot, bool, error) {
	if !plugins.ValidPluginName(pluginName) {
		return nil, false, &BadRequestError{Msg: fmt.Sprintf("invalid plugin name %q", pluginName)}
	}
	if !plugins.ValidWidgetID(widgetID) {
		return nil, false, &BadRequestError{Msg: fmt.Sprintf("invalid widget id %q", widgetID)}
	}
	mgr := h.manager()
	if mgr == nil {
		return nil, false, &NotFoundError{Msg: "plugin manager unavailable"}
	}
	rec, ok := mgr.LookupPlugin(ctx, pluginName)
	if !ok || rec.Manifest == nil {
		return nil, false, &NotFoundError{Msg: fmt.Sprintf("plugin %q not found", pluginName)}
	}
	spec, found := rec.Manifest.LookupWidget(widgetID)
	if !found {
		return nil, false, &NotFoundError{Msg: fmt.Sprintf("widget %q not found on plugin %q", widgetID, rec.Plugin.Name)}
	}

	key := widgetCacheKey(rec.Plugin.Name, spec.ID)
	now := h.nowTime()
	pluginCircuit := mgr.CircuitStatus(rec.Plugin.Name)

	h.mu.Lock()
	if h.stopped {
		h.mu.Unlock()
		return nil, false, &ConflictError{Msg: "daemon shutting down"}
	}
	ent := h.cache[key]
	if ent == nil {
		ent = &widgetCacheEntry{}
		h.cache[key] = ent
	}

	// If plugin-level circuit breaker is open, do not spawn.
	if pluginCircuit.Open {
		snap := h.buildSnapshotLocked(rec, spec, ent, now, true, pluginCircuit.OpenUntil)
		h.mu.Unlock()
		return &snap, false, nil
	}

	// Singleflight: if a refresh is already running, wait on it instead of spawning a duplicate.
	if existing := ent.inflight; existing != nil {
		h.mu.Unlock()
		select {
		case <-existing.done:
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-h.ctx.Done():
			return nil, false, &ConflictError{Msg: "daemon shutting down"}
		}
		afterPluginCircuit := mgr.CircuitStatus(rec.Plugin.Name)
		h.mu.Lock()
		afterNow := h.nowTime()
		circuitOpen, circuitUntil := effectiveCircuitStateLocked(ent, afterNow, afterPluginCircuit)
		snap := h.buildSnapshotLocked(rec, spec, ent, afterNow, circuitOpen, circuitUntil)
		h.mu.Unlock()
		return &snap, false, nil
	}

	// Rate limit rapid manual refreshes when a recent result/attempt just finished.
	if h.minManualInterval > 0 && !ent.lastAttemptAt.IsZero() && now.Sub(ent.lastAttemptAt) < h.minManualInterval {
		circuitOpen, circuitUntil := effectiveCircuitStateLocked(ent, now, pluginCircuit)
		snap := h.buildSnapshotLocked(rec, spec, ent, now, circuitOpen, circuitUntil)
		h.mu.Unlock()
		return &snap, true, nil
	}

	call := &widgetRefreshCall{done: make(chan struct{})}
	ent.inflight = call
	ent.lastAttemptAt = now
	h.mu.Unlock()

	h.launchRefresh(mgr, rec, spec, key, call)

	select {
	case <-call.done:
	case <-ctx.Done():
		return nil, false, ctx.Err()
	case <-h.ctx.Done():
		return nil, false, &ConflictError{Msg: "daemon shutting down"}
	}

	afterPluginCircuit := mgr.CircuitStatus(rec.Plugin.Name)
	h.mu.Lock()
	afterNow := h.nowTime()
	circuitOpen, circuitUntil := effectiveCircuitStateLocked(ent, afterNow, afterPluginCircuit)
	snap := h.buildSnapshotLocked(rec, spec, ent, afterNow, circuitOpen, circuitUntil)
	h.mu.Unlock()
	return &snap, false, nil
}

func (h *pluginWidgetHub) launchRefresh(
	mgr *plugins.Manager,
	rec plugins.PluginRecord,
	spec plugins.WidgetSpec,
	key string,
	call *widgetRefreshCall,
) {
	h.wg.Add(1)
	go func() {
		defer h.wg.Done()
		defer close(call.done)

		data, err := mgr.RenderWidget(h.ctx, rec, spec)
		finishedAt := h.nowTime()

		h.mu.Lock()
		ent := h.cache[key]
		if ent == nil {
			ent = &widgetCacheEntry{}
			h.cache[key] = ent
		}
		if ent.inflight == call {
			ent.inflight = nil
		}
		if err != nil {
			ent.lastError = err.Error()
			ent.consecutiveFailures++
			if ent.consecutiveFailures >= plugins.CircuitBreakerThreshold {
				ent.circuitOpenUntil = finishedAt.Add(plugins.CircuitBreakerCooldown)
			}
		} else {
			ent.data = data
			ent.updatedAt = finishedAt
			ent.lastError = ""
			ent.consecutiveFailures = 0
			ent.circuitOpenUntil = time.Time{}
		}
		updatedISO := ""
		if !ent.updatedAt.IsZero() {
			updatedISO = ent.updatedAt.UTC().Format(time.RFC3339)
		}
		stopped := h.stopped
		h.mu.Unlock()

		if !stopped && h.daemon != nil && h.daemon.Events != nil {
			h.daemon.Events.Broadcast("plugin.widgets.updated", map[string]any{
				"plugin":     rec.Plugin.Name,
				"widget_id":  spec.ID,
				"updated_at": updatedISO,
				"has_error":  err != nil,
			}, "")
		}
	}()
}

func (h *pluginWidgetHub) pruneCache(activeKeys map[string]bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for k, ent := range h.cache {
		if activeKeys != nil && activeKeys[k] {
			continue
		}
		if ent != nil && ent.inflight != nil {
			continue
		}
		delete(h.cache, k)
	}
}

func effectiveCircuitStateLocked(
	ent *widgetCacheEntry,
	now time.Time,
	pluginCircuit plugins.CircuitState,
) (bool, time.Time) {
	widgetCircuitOpen := ent != nil && !ent.circuitOpenUntil.IsZero() && now.Before(ent.circuitOpenUntil)
	circuitOpen := pluginCircuit.Open || widgetCircuitOpen
	var circuitUntil time.Time
	if widgetCircuitOpen {
		circuitUntil = ent.circuitOpenUntil
	}
	if pluginCircuit.Open && pluginCircuit.OpenUntil.After(circuitUntil) {
		circuitUntil = pluginCircuit.OpenUntil
	}
	return circuitOpen, circuitUntil
}

func (h *pluginWidgetHub) buildSnapshotLocked(
	rec plugins.PluginRecord,
	spec plugins.WidgetSpec,
	ent *widgetCacheEntry,
	now time.Time,
	circuitOpen bool,
	circuitUntil time.Time,
) PluginWidgetSnapshot {
	refreshSec := spec.EffectiveRefreshSeconds()
	timeoutMs := int(spec.EffectiveTimeout() / time.Millisecond)

	var updatedAtStr string
	stale := false
	if ent != nil && !ent.updatedAt.IsZero() {
		updatedAtStr = ent.updatedAt.UTC().Format(time.RFC3339)
		if now.Sub(ent.updatedAt) >= time.Duration(refreshSec)*time.Second {
			stale = true
		}
	}

	var dataCopy *plugins.WidgetData
	if ent != nil && ent.data != nil {
		cp := *ent.data
		dataCopy = &cp
		if dataCopy.UpdatedAt == "" && updatedAtStr != "" {
			dataCopy.UpdatedAt = updatedAtStr
		}
	}

	errStr := ""
	loading := false
	if ent != nil {
		errStr = ent.lastError
		loading = ent.inflight != nil
	}

	circuitUntilStr := ""
	if circuitOpen && !circuitUntil.IsZero() {
		circuitUntilStr = circuitUntil.UTC().Format(time.RFC3339)
	}

	return PluginWidgetSnapshot{
		Plugin:           rec.Plugin.Name,
		PluginVersion:    rec.Manifest.Version,
		ID:               spec.ID,
		Title:            spec.Title,
		Slots:            spec.EffectiveSlots(),
		RefreshSeconds:   refreshSec,
		TimeoutMs:        timeoutMs,
		Loading:          loading,
		Stale:            stale,
		UpdatedAt:        updatedAtStr,
		Error:            errStr,
		CircuitOpen:      circuitOpen,
		CircuitOpenUntil: circuitUntilStr,
		Data:             dataCopy,
	}
}

func (d *Daemon) handleGetPluginWidgets(w http.ResponseWriter, r *http.Request) {
	if !d.requireAuth(w, r, false) {
		return
	}
	if d.pluginWidgets == nil {
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "widgets": []PluginWidgetSnapshot{}})
		return
	}
	slot := strings.TrimSpace(r.URL.Query().Get("slot"))
	forceRefresh := queryBool(r, "refresh")
	widgets := d.pluginWidgets.ListSnapshots(r.Context(), slot, forceRefresh)
	writeJSON(w, r, http.StatusOK, map[string]any{
		"ok":      true,
		"widgets": widgets,
	})
}

func (d *Daemon) handleRefreshPluginWidget(w http.ResponseWriter, r *http.Request, rawPlugin, rawWidgetID string) {
	pluginName, err := url.PathUnescape(rawPlugin)
	if err != nil {
		d.writeDomainError(w, r, &BadRequestError{Msg: "invalid plugin path parameter"})
		return
	}
	widgetID, err := url.PathUnescape(rawWidgetID)
	if err != nil {
		d.writeDomainError(w, r, &BadRequestError{Msg: "invalid widget id path parameter"})
		return
	}
	if d.pluginWidgets == nil {
		d.writeDomainError(w, r, &NotFoundError{Msg: "plugin widgets unavailable"})
		return
	}
	snap, rateLimited, err := d.pluginWidgets.RefreshNow(r.Context(), pluginName, widgetID)
	if err != nil {
		d.writeDomainError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusOK, map[string]any{
		"ok":           true,
		"rate_limited": rateLimited,
		"widget":       snap,
	})
}
