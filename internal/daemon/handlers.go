package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/hooks"
	"github.com/curia-work/curia/internal/lifecycle"
	"github.com/curia-work/curia/internal/ptyhost"
	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/registry"
	"github.com/curia-work/curia/internal/simagent"
	"github.com/curia-work/curia/internal/umb"
	"github.com/curia-work/curia/internal/worker"
)

var (
	reSessionTurns     = regexp.MustCompile(`^/api/sessions/([^/]+)/turns$`)
	reSessionContext   = regexp.MustCompile(`^/api/sessions/([^/]+)/context$`)
	reSessionInspector = regexp.MustCompile(`^/api/sessions/([^/]+)/inspector$`)
	reSessionCommands  = regexp.MustCompile(`^/api/sessions/([^/]+)/commands$`)
	reSessionSend      = regexp.MustCompile(`^/api/sessions/([^/]+)/send$`)
	reSessionTUIAction = regexp.MustCompile(`^/api/sessions/([^/]+)/tui-action$`)
	reSessionDialog    = regexp.MustCompile(`^/api/sessions/([^/]+)/dialog$`)
	reSessionControl   = regexp.MustCompile(`^/api/sessions/([^/]+)/control$`)
	reSessionVoice     = regexp.MustCompile(`^/api/sessions/([^/]+)/voice$`)
	reQueueDecide      = regexp.MustCompile(`^/api/queue/(\d+)/decide$`)
	reNoticeDone       = regexp.MustCompile(`^/api/notices/(\d+)/done$`)
	reReminderID       = regexp.MustCompile(`^/api/reminders/([^/]+)$`)
	reReminderCancel   = regexp.MustCompile(`^/api/reminders/([^/]+)/cancel$`)
	reShellID          = regexp.MustCompile(`^/api/shells/([^/]+)$`)
	reReviewDraft      = regexp.MustCompile(`^/api/reviews/drafts/([^/]+)$`)
	reWorkerSteps      = regexp.MustCompile(`^/api/workers/([^/]+)/steps$`)
	reWorkerPeek       = regexp.MustCompile(`^/api/workers/([^/]+)/peek$`)
	reWorkerAction     = regexp.MustCompile(`^/api/workers/([^/]+)/(send|interrupt|wake|shelve|kill|resize)$`)
	reDecisionAnswer       = regexp.MustCompile(`^/api/decisions/([^/]+)/answer$`)
	reTodoDone             = regexp.MustCompile(`^/api/todos/([^/]+)/done$`)
	rePluginWidgetRefresh  = regexp.MustCompile(`^/api/plugins/widgets/([^/]+)/([^/]+)/refresh$`)
)

// normalizeAPIPath maps optional `/api/v1/*` and alias routes onto canonical `/api/*` paths
// so both frozen `daemon-http-ws-v1.md` routes and `/api/v1/*` callers work identically.
func normalizeAPIPath(rawPath string) string {
	p := rawPath
	if strings.HasPrefix(p, "/api/v1/") {
		p = "/api/" + strings.TrimPrefix(p, "/api/v1/")
	}
	if p == "/api/review-bundles/drafts" || strings.HasPrefix(p, "/api/review-bundles/drafts/") {
		p = "/api/reviews/drafts" + strings.TrimPrefix(p, "/api/review-bundles/drafts")
	} else if p == "/api/review-bundles/submit" {
		p = "/api/reviews/submit"
	} else if p == "/api/locale" {
		p = "/api/locales"
	} else if strings.HasPrefix(p, "/api/locale/") {
		p = "/api/locales/" + strings.TrimPrefix(p, "/api/locale/")
	}
	return p
}

func (d *Daemon) extractToken(r *http.Request, allowQuery bool) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if allowQuery {
		if tok := strings.TrimSpace(r.URL.Query().Get("token")); tok != "" {
			return tok
		}
	}
	return ""
}

func (d *Daemon) requireOrigin(w http.ResponseWriter, r *http.Request) bool {
	if origin := r.Header.Get("Origin"); origin != "" && !IsAllowedOrigin(origin) {
		writeJSONError(w, r, http.StatusForbidden, "forbidden origin")
		return false
	}
	return true
}

func (d *Daemon) requireAuth(w http.ResponseWriter, r *http.Request, allowQuery bool) bool {
	if VerifyTokenConstantTime(d.extractToken(r, allowQuery), d.Token) {
		return true
	}
	writeJSONError(w, r, http.StatusUnauthorized, "unauthorized")
	return false
}

func (d *Daemon) writeDomainError(w http.ResponseWriter, r *http.Request, err error) {
	if err == nil {
		return
	}
	var pae *PathAccessError
	var btle *BodyTooLargeError
	var bre *BadRequestError
	var nfe *NotFoundError
	var ce *ConflictError
	var qve *queue.ValueError
	var qke *queue.KeyError

	switch {
	case errors.As(err, &pae), errors.Is(err, worker.ErrForbidden):
		writeJSONError(w, r, http.StatusForbidden, err.Error())
	case errors.As(err, &btle):
		writeJSONError(w, r, http.StatusRequestEntityTooLarge, btle.Msg)
	case errors.As(err, &nfe), errors.As(err, &qke), errors.Is(err, os.ErrNotExist), errors.Is(err, ptyhost.ErrSessionNotFound), errors.Is(err, worker.ErrNotFound):
		writeJSONError(w, r, http.StatusNotFound, err.Error())
	case errors.As(err, &ce):
		writeJSONError(w, r, http.StatusConflict, ce.Msg)
	case errors.Is(err, worker.ErrConflict), errors.Is(err, worker.ErrPrecondition), errors.Is(err, worker.ErrBudgetFrozen):
		writeJSONError(w, r, http.StatusConflict, err.Error())
	case errors.As(err, &bre), errors.As(err, &qve), errors.Is(err, ptyhost.ErrShellIDInvalid), errors.Is(err, ptyhost.ErrTooManyShells), errors.Is(err, worker.ErrInvalidInput):
		writeJSONError(w, r, http.StatusBadRequest, err.Error())
	default:
		writeJSONError(w, r, http.StatusInternalServerError, err.Error())
	}
}

func (d *Daemon) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !IsAllowedHostHeader(r.Host) {
		writeJSONError(w, r, http.StatusForbidden, "forbidden host")
		return
	}

	// Mount Phase 3A Workbench API directly on /api/v1/workbench/* (enforces its own
	// DNS Rebinding, Origin, CORS, Sec-Fetch-Site, and CSRF protections).
	if d.Workbench != nil && (strings.HasPrefix(r.URL.Path, "/api/v1/workbench/") || r.URL.Path == "/api/v1/workbench") {
		d.Workbench.Handler().ServeHTTP(w, r)
		return
	}

	path := normalizeAPIPath(r.URL.Path)

	switch r.Method {
	case http.MethodOptions:
		if !d.requireOrigin(w, r) {
			return
		}
		addCORSHeaders(w, r)
		w.Header().Set("Content-Length", "0")
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet, http.MethodHead:
		d.handleGET(w, r, path)
	case http.MethodPost:
		d.handlePOST(w, r, path)
	case http.MethodPut:
		d.handlePUT(w, r, path)
	case http.MethodDelete:
		d.handleDELETE(w, r, path)
	default:
		if !d.requireOrigin(w, r) {
			return
		}
		writeJSONError(w, r, http.StatusNotImplemented, "unsupported HTTP method")
	}
}

func (d *Daemon) handleGET(w http.ResponseWriter, r *http.Request, path string) {
	// 1. Public UI routes (no Origin check, no Auth): Phase 3A go:embed Workbench Web/PWA
	// (with legacy CockpitHTMLPath override when explicitly configured).
	if !strings.HasPrefix(path, "/api/") && path != "/api" && !strings.HasPrefix(path, "/ws/") && path != "/ws" {
		if (path == "/" || path == "/index.html") && d.opts.CockpitHTMLPath != "" {
			if b, err := os.ReadFile(d.opts.CockpitHTMLPath); err == nil {
				writeHTML(w, r, http.StatusOK, string(b))
				return
			}
		}
		if d.Workbench != nil && d.Workbench.UIHandler != nil {
			d.Workbench.UIHandler.ServeHTTP(w, r)
			return
		}
		if path == "/" || path == "/index.html" {
			html := "<!doctype html><html><head><meta charset=\"utf-8\"><title>Curia Daemon</title></head><body><h1>Curia Daemon (Go v1)</h1></body></html>"
			writeHTML(w, r, http.StatusOK, html)
			return
		}
	}

	// 2. Public health check (Origin checked)
	if path == "/api/health" {
		if !d.requireOrigin(w, r) {
			return
		}
		writeJSON(w, r, http.StatusOK, map[string]any{
			"ok":      true,
			"version": DaemonAPIVersion,
			"pid":     os.Getpid(),
		})
		return
	}

	if !d.requireOrigin(w, r) {
		return
	}
	if !d.requireAuth(w, r, true) {
		return
	}

	// 3. WebSocket upgrades (allow ?token=)
	if path == "/ws/events" {
		d.handleWSEvents(w, r)
		return
	}
	if strings.HasPrefix(path, "/ws/pty/") {
		ref := strings.TrimPrefix(path, "/ws/pty/")
		d.handleWSPTY(w, r, ref)
		return
	}
	if strings.HasPrefix(path, "/ws/shell/") {
		ref := strings.TrimPrefix(path, "/ws/shell/")
		d.handleWSShell(w, r, ref)
		return
	}

	// 4. Strictly Bearer-only GET routes (allow_query=false)
	switch {
	case path == "/api/shells":
		if !d.requireAuth(w, r, false) {
			return
		}
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "shells": d.Shells.List()})
		return
	case path == "/api/models":
		if !d.requireAuth(w, r, false) {
			return
		}
		eng := strings.TrimSpace(r.URL.Query().Get("engine"))
		res, err := d.Providers.Plugins.ListModels(d.Home, eng, queryBool(r, "refresh"))
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	case path == "/api/plugins":
		if !d.requireAuth(w, r, false) {
			return
		}
		if prp, ok := d.Providers.Plugins.(PluginRegistryProvider); ok {
			writeJSON(w, r, http.StatusOK, prp.ListPlugins(r.Context()))
			return
		}
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "builtins": []any{}, "plugins": []any{}, "warnings": []any{}})
		return
	case path == "/api/plugins/widgets":
		d.handleGetPluginWidgets(w, r)
		return
	case path == "/api/locales":
		if !d.requireAuth(w, r, false) {
			return
		}
		writeJSON(w, r, http.StatusOK, d.Locales.List(queryBool(r, "include_messages")))
		return
	case strings.HasPrefix(path, "/api/locales/"):
		if !d.requireAuth(w, r, false) {
			return
		}
		lid := strings.TrimPrefix(path, "/api/locales/")
		res, err := d.Locales.Get(lid)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	case path == "/api/memory":
		if !d.requireAuth(w, r, false) {
			return
		}
		q := r.URL.Query().Get("q")
		proj := r.URL.Query().Get("project")
		mt := r.URL.Query().Get("type")
		limit := queryInt(r, "limit", 200)
		res, err := d.Providers.Memory.Query(d.Home, q, proj, mt, limit)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	case path == "/api/memory/item":
		if !d.requireAuth(w, r, false) {
			return
		}
		file := r.URL.Query().Get("file")
		res, err := d.Providers.Memory.ReadItem(d.Home, file)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	case path == "/api/insights":
		if !d.requireAuth(w, r, false) {
			return
		}
		res, err := d.Providers.Memory.GetInsights(d.Home, queryBool(r, "refresh"))
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	}

	// 5. Read-only GET routes (Bearer OR ?token=)
	switch {
	case path == "/api/server/info":
		writeJSON(w, r, http.StatusOK, d.ServerInfo())
		return
	case path == "/api/state":
		writeJSON(w, r, http.StatusOK, d.StateSnapshot(queryBool(r, "full")))
		return
	case path == "/api/queue":
		qSnap, err := d.Queue.LoadQueue()
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, slimQueuePayload(qSnap, queryBool(r, "full")))
		return
	case path == "/api/notices":
		nSnap, err := d.Queue.LoadNotices()
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, slimNoticesPayload(nSnap, queryBool(r, "full")))
		return
	case path == "/api/files/content":
		res, err := d.ReadSafeFile(r.URL.Query().Get("path"))
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	case path == "/api/files/image":
		data, mimeType, err := d.ReadSafeImage(r.URL.Query().Get("path"))
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeBinaryImage(w, r, mimeType, data)
		return
	case path == "/api/reviews/drafts":
		target := strings.TrimSpace(r.URL.Query().Get("target"))
		if target != "" {
			draft, err := d.Reviews.GetDraft(target)
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			resp := map[string]any{"draft": draft}
			for k, v := range draft {
				resp[k] = v
			}
			writeJSON(w, r, http.StatusOK, resp)
		} else {
			writeJSON(w, r, http.StatusOK, map[string]any{"drafts": d.Reviews.ListDrafts()})
		}
		return
	case path == "/api/workers":
		writeJSON(w, r, http.StatusOK, map[string]any{"workers": d.listWorkers(nil)})
		return
	case path == "/api/sessions":
		cfg := config.Load(d.Home)
		reg, _ := d.Registry.Read()
		writeJSON(w, r, http.StatusOK, map[string]any{"sessions": d.listSessions(cfg, reg)})
		return
	case path == "/api/decisions":
		qSnap, _ := d.Queue.LoadQueue()
		writeJSON(w, r, http.StatusOK, map[string]any{"decisions": buildDecisions(qSnap)})
		return
	case path == "/api/todos":
		nSnap, _ := d.Queue.LoadNotices()
		writeJSON(w, r, http.StatusOK, map[string]any{"todos": buildTodos(nSnap)})
		return
	case path == "/api/reminders":
		rems, _ := d.Lifecycle.Reminders().ListOpen()
		if rems == nil {
			rems = []lifecycle.Reminder{}
		}
		writeJSON(w, r, http.StatusOK, map[string]any{"reminders": rems})
		return
	case path == "/api/events":
		target := r.URL.Query().Get("target")
		status := strings.TrimSpace(r.URL.Query().Get("status"))
		var statuses []string
		if status != "" {
			statuses = []string{status}
		}
		limit := queryInt(r, "limit", 100)
		sinceID := int64(queryInt(r, "since_id", 0))
		_, _ = d.UMB.SyncFromLegacyEvents(d.Home, "secretary")
		evs, err := d.UMB.ListEvents(target, statuses, sinceID, limit)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		if evs == nil {
			evs = []umb.Event{}
		}
		writeJSON(w, r, http.StatusOK, map[string]any{"events": evs})
		return
	case path == "/api/secretary":
		writeJSON(w, r, http.StatusOK, map[string]any{
			"runtime":           "external",
			"messages":          []any{},
			"pending_decisions": []any{},
		})
		return
	}

	if m := reSessionTurns.FindStringSubmatch(path); len(m) == 2 {
		sname := m[1]
		if err := validateSessionName(sname); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		meta, eng := d.sessionMetaAndEngine(sname)
		d.ensureSessionTranscriptWatch(sname, eng, meta)
		after := r.URL.Query().Get("after")
		limit := queryInt(r, "limit", 0)
		resp := d.Providers.Transcript.GetTurns(d.Home, sname, eng, meta, after, limit)
		d.enrichTurnsWithLiveStream(sname, eng, meta, resp)
		d.enrichTurnsWithMetrics(sname, eng, meta, resp)
		writeJSON(w, r, http.StatusOK, resp)
		return
	}
	if m := reSessionContext.FindStringSubmatch(path); len(m) == 2 {
		sname := m[1]
		if err := validateSessionName(sname); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, d.sessionContextSnapshot(sname))
		return
	}
	if m := reSessionInspector.FindStringSubmatch(path); len(m) == 2 {
		sname := m[1]
		if err := validateSessionName(sname); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		meta, _ := d.sessionMetaAndEngine(sname)
		insp := d.Providers.Transcript.GetInspector(d.Home, sname, meta)
		d.enrichInspectorForRemote(r.Context(), sname, meta, insp)
		writeJSON(w, r, http.StatusOK, insp)
		return
	}
	if m := reSessionCommands.FindStringSubmatch(path); len(m) == 2 {
		sname := m[1]
		if err := validateSessionName(sname); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		_, eng := d.sessionMetaAndEngine(sname)
		vActive, vMode := d.getVoiceState(sname)
		writeJSON(w, r, http.StatusOK, d.Providers.Plugins.SessionCommands(sname, eng, vActive, vMode))
		return
	}
	if m := reWorkerSteps.FindStringSubmatch(path); len(m) == 2 {
		name := m[1]
		if err := validateSessionName(name); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		meta, _ := d.sessionMetaAndEngine(name)
		insp := d.Providers.Transcript.GetInspector(d.Home, name, meta)
		d.enrichInspectorForRemote(r.Context(), name, meta, insp)
		steps := insp["steps"]
		if steps == nil {
			steps = []any{}
		}
		writeJSON(w, r, http.StatusOK, map[string]any{"worker": name, "steps": steps})
		return
	}
	if m := reWorkerPeek.FindStringSubmatch(path); len(m) == 2 {
		name := m[1]
		if err := validateSessionName(name); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		lines := queryInt(r, "lines", 80)
		text := d.PTYHost.CaptureScreen(name, lines)
		writeJSON(w, r, http.StatusOK, map[string]any{"worker": name, "lines": lines, "text": text})
		return
	}

	writeJSONError(w, r, http.StatusNotFound, "not found")
}

func (d *Daemon) handleDELETE(w http.ResponseWriter, r *http.Request, path string) {
	if !d.requireOrigin(w, r) {
		return
	}
	if !d.requireAuth(w, r, false) {
		return
	}
	if strings.HasPrefix(path, "/api/locales/") {
		lid := strings.TrimPrefix(path, "/api/locales/")
		res, err := d.Locales.Delete(lid)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	}
	if m := reReminderID.FindStringSubmatch(path); len(m) == 2 {
		rid := m[1]
		rems, err := d.Lifecycle.Reminders().Cancel(rid, false)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				d.writeDomainError(w, r, &BadRequestError{Msg: err.Error()})
				return
			}
			d.writeDomainError(w, r, err)
			return
		}
		d.Events.Broadcast("reminder_cancelled", map[string]any{"id": rid}, "")
		d.broadcastStateAsync(true, "reminder_cancelled", false)
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "id": rid, "reminders": rems})
		return
	}
	if m := reShellID.FindStringSubmatch(path); len(m) == 2 {
		sid := m[1]
		if err := d.Shells.Delete(sid); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "id": sid})
		return
	}
	writeJSONError(w, r, http.StatusNotFound, "not found")
}

func (d *Daemon) handlePUT(w http.ResponseWriter, r *http.Request, path string) {
	if !d.requireOrigin(w, r) {
		return
	}
	if !d.requireAuth(w, r, false) {
		return
	}
	if code, msg := validateJSONContentType(r); code != 0 {
		writeJSONError(w, r, code, msg)
		return
	}

	if strings.HasPrefix(path, "/api/locales/") {
		lid := strings.TrimPrefix(path, "/api/locales/")
		body, err := readJSONBody(r, MaxLocaleJSONBytes, true)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		res, err := d.Locales.Save(lid, body)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	}

	body, err := readJSONBody(r, MaxJSONBodyBytes, false)
	if err != nil {
		d.writeDomainError(w, r, err)
		return
	}
	if m := reReviewDraft.FindStringSubmatch(path); len(m) == 2 {
		target := m[1]
		draft, err := d.Reviews.SaveDraft(target, body)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "draft": draft})
		return
	}
	writeJSONError(w, r, http.StatusNotFound, "not found")
}

func (d *Daemon) handlePOST(w http.ResponseWriter, r *http.Request, path string) {
	if !d.requireOrigin(w, r) {
		return
	}
	if !d.requireAuth(w, r, false) {
		return
	}
	if code, msg := validateJSONContentType(r); code != 0 {
		writeJSONError(w, r, code, msg)
		return
	}
	maxCap := int64(MaxJSONBodyBytes)
	if path == "/api/attachments" {
		maxCap = MaxAttachmentBodyBytes
	}
	body, err := readJSONBody(r, maxCap, false)
	if err != nil {
		d.writeDomainError(w, r, err)
		return
	}

	// ----- Unified v1 POST routes -----

	if m := rePluginWidgetRefresh.FindStringSubmatch(path); len(m) == 3 {
		d.handleRefreshPluginWidget(w, r, m[1], m[2])
		return
	}

	if m := reQueueDecide.FindStringSubmatch(path); len(m) == 2 {
		num, _ := strconv.Atoi(m[1])
		answer := strVal(body, "answer")
		targetWorker := strVal(body, "target_worker")
		moveTo := strVal(body, "move_to")
		if moveTo == "" {
			moveTo = "done"
		}
		item, err := d.Queue.DecideItem(num, answer, moveTo, "")
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		worker := targetWorker
		if worker == "" && item.Worker != nil {
			worker = *item.Worker
		}
		delivery := map[string]any{"via": "umb"}
		if answer != "" {
			tgt := "secretary"
			if worker != "" {
				tgt = "worker:" + worker
			}
			ev, _, _ := d.UMB.Publish(fmt.Sprintf("[Decision #%d] %s", num, answer), umb.PublishOptions{
				Source:     "user:daemon",
				Target:     tgt,
				Kind:       "notice",
				Subtype:    "decision",
				WakePolicy: "immediate",
				Ring:       true,
			})
			delivery["event_id"] = ev.ID
		}
		dec := map[string]any{
			"id":       fmt.Sprintf("q-%d", num),
			"number":   num,
			"status":   moveTo,
			"answer":   answer,
			"worker":   worker,
			"item":     item,
			"delivery": delivery,
		}
		d.Events.Broadcast("decision_answered", dec, "")
		d.broadcastQueueUpdated(map[string]any{
			"number":        num,
			"answer":        answer,
			"move_to":       moveTo,
			"target_worker": worker,
		})
		d.broadcastStateAsync(true, "queue.decided", false)
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "decision": dec})
		return
	}

	if m := reNoticeDone.FindStringSubmatch(path); len(m) == 2 {
		num, _ := strconv.Atoi(m[1])
		item, err := d.Queue.CompleteNotice(num, "")
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		d.Events.Broadcast("todo_done", map[string]any{"number": num}, "")
		d.broadcastQueueUpdated(map[string]any{"notice_completed": num})
		d.broadcastStateAsync(true, "notice.done", false)
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "number": num, "item": item})
		return
	}

	if path == "/api/sessions/spawn" {
		name := strings.TrimSpace(strVal(body, "name"))
		task := strings.TrimSpace(strVal(body, "task"))
		if name == "" || task == "" {
			writeJSONError(w, r, http.StatusBadRequest, "name and task are required")
			return
		}
		if err := validateSessionName(name); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		engine := strVal(body, "engine")
		if engine == "" {
			engine = strVal(body, "agent")
		}
		var budgetUSD float64
		if rawB, ok := body["budget_usd"].(float64); ok && rawB > 0 {
			budgetUSD = rawB
		} else if rawB, ok := body["budget"].(float64); ok && rawB > 0 {
			budgetUSD = rawB
		}
		forWorker := strVal(body, "for_worker")
		if forWorker == "" {
			forWorker = strVal(body, "for")
		}
		mgr := d.workerManager()
		defer mgr.Shutdown()
		res, err := mgr.Spawn(r.Context(), worker.SpawnOptions{
			Name:      name,
			Task:      task,
			Dir:       strVal(body, "dir"),
			Host:      strVal(body, "host"),
			Model:     strVal(body, "model"),
			Agent:     engine,
			Discuss:   boolVal(body, "discuss", false),
			ForWorker: forWorker,
			BudgetUSD: budgetUSD,
			Effort:    strVal(body, "effort"),
			NoWait:    boolVal(body, "no_wait", true),
		})
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		d.clearRemoteInspectorCache(res.Name)
		d.broadcastStateAsync(true, "session.spawn", false)
		writeJSON(w, r, http.StatusCreated, map[string]any{
			"ok":         true,
			"session":    res.Name,
			"window":     res.Window,
			"agent":      res.Agent,
			"model":      res.Model,
			"dir":        res.Dir,
			"stdout":     res.Message + "\n",
			"stderr":     "",
			"returncode": 0,
		})
		return
	}

	if m := reSessionSend.FindStringSubmatch(path); len(m) == 2 {
		sname := m[1]
		if err := validateSessionName(sname); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		text := strVal(body, "text")
		submit := boolVal(body, "submit", true)
		force := boolVal(body, "force", false)
		meta, _ := d.sessionMetaAndEngine(sname)
		finalText, resolvedAtts, warnings, err := d.prepareSessionMessageAttachments(r.Context(), meta, text, body["attachments"])
		if err != nil {
			var badReq *BadRequestError
			if errors.As(err, &badReq) {
				d.writeDomainError(w, r, badReq)
			} else {
				writeJSONError(w, r, http.StatusBadGateway, err.Error())
			}
			return
		}
		res, conflict := d.deliverToSessionPrepared(sname, finalText, submit, force, "user:api", "user_message", resolvedAtts, warnings)
		if conflict != nil {
			writeJSON(w, r, http.StatusConflict, conflict)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	}

	if m := reSessionTUIAction.FindStringSubmatch(path); len(m) == 2 {
		sname := m[1]
		if err := validateSessionName(sname); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		keys := extractKeys(body)
		if len(keys) == 0 {
			writeJSONError(w, r, http.StatusBadRequest, "keys is required")
			return
		}
		via, err := d.sendKeysToSession(sname, keys)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		_, eng := d.sessionMetaAndEngine(sname)
		tuiState := d.Providers.TUI.ProjectScreen(eng, d.captureSessionScreen(sname))
		writeJSON(w, r, http.StatusOK, map[string]any{
			"ok":            true,
			"session":       sname,
			"keys":          keys,
			"via":           via,
			"tui_state":     tuiState,
			"prompt_dialog": tuiState["prompt_dialog"],
		})
		return
	}

	if m := reSessionDialog.FindStringSubmatch(path); len(m) == 2 {
		sname := m[1]
		if err := validateSessionName(sname); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		action := strVal(body, "action")
		if action == "" {
			action = "select"
		}
		_, eng := d.sessionMetaAndEngine(sname)
		keys := extractKeys(body)
		if len(keys) == 0 {
			if resolver, ok := d.Providers.TUI.(DialogKeyResolver); ok {
				var selIndices []int
				if rawIdx, ok := body["selected_indices"].([]any); ok {
					for _, item := range rawIdx {
						if f, ok := item.(float64); ok {
							selIndices = append(selIndices, int(f))
						}
					}
				}
				writeIn := strVal(body, "write_in_text")
				if writeIn == "" {
					writeIn = strVal(body, "text")
				}
				keys = resolver.ResolveDialogKeys(eng, d.captureSessionScreen(sname), action, intVal(body, "option_index", 0), selIndices, writeIn)
			} else {
				switch action {
				case "cancel":
					keys = []string{"Escape"}
				case "skip":
					keys = []string{"Tab"}
				default:
					keys = []string{"Enter"}
				}
			}
		}
		via, _ := d.sendKeysToSession(sname, keys)
		tuiState := d.Providers.TUI.ProjectScreen(eng, d.captureSessionScreen(sname))
		writeJSON(w, r, http.StatusOK, map[string]any{
			"ok":            true,
			"session":       sname,
			"action":        action,
			"keys":          keys,
			"via":           via,
			"tui_state":     tuiState,
			"prompt_dialog": tuiState["prompt_dialog"],
		})
		return
	}

	if m := reSessionControl.FindStringSubmatch(path); len(m) == 2 {
		sname := m[1]
		if err := validateSessionName(sname); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		action := strings.TrimSpace(strVal(body, "action"))
		switch action {
		case "interrupt":
			d.stopLiveStream(sname, true, "control.interrupt")
			key := strVal(body, "key")
			if key != "" || sname == "secretary" {
				if key == "" {
					key = "Escape"
				}
				via, err := d.sendKeysToSession(sname, []string{key})
				if err != nil {
					d.writeDomainError(w, r, err)
					return
				}
				writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "session": sname, "action": action, "key": key, "via": via})
				return
			}
			mgr := d.workerManager()
			defer mgr.Shutdown()
			res, err := mgr.Interrupt(r.Context(), sname)
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "session": res.Name, "action": action, "key": res.Key, "via": "worker", "stdout": res.Message + "\n"})
			return
		case "shelve":
			mgr := d.workerManager()
			defer mgr.Shutdown()
			res, err := mgr.Shelve(r.Context(), worker.ShelveOptions{
				Name:    sname,
				Note:    strVal(body, "note"),
				Force:   boolVal(body, "force", false),
				Handoff: boolVal(body, "handoff", false),
			})
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			d.stopLiveStream(sname, true, "control.shelve")
			d.Events.Broadcast("worker_shelved", map[string]any{"worker": res.Name}, res.Name)
			d.broadcastStateAsync(true, "worker.shelved", false)
			payload := map[string]any{"ok": !res.WindowKillFailed, "session": res.Name, "action": action, "via": "worker", "stdout": res.Message + "\n"}
			if res.WindowKillFailed {
				payload["warning"] = res.Warning
				payload["window_kill_failed"] = true
				payload["window_kill_error"] = res.WindowKillError
				payload["manual_cleanup_cmd"] = res.ManualCleanupCmd
			}
			writeJSON(w, r, http.StatusOK, payload)
			return
		case "wake":
			mgr := d.workerManager()
			defer mgr.Shutdown()
			briefPath := strVal(body, "brief_path")
			useBrief := boolVal(body, "brief", false) || briefPath != ""
			res, err := mgr.Wake(r.Context(), worker.WakeOptions{
				Name:      sname,
				Model:     strVal(body, "model"),
				Dir:       strVal(body, "dir"),
				UseBrief:  useBrief,
				BriefPath: briefPath,
				BriefAllowedRoots: []string{
					filepath.Join(d.Home, "briefs"),
					filepath.Join(d.Home, "work"),
					filepath.Join(d.Home, "reports"),
				},
				Effort:      strVal(body, "effort"),
				Instruction: strVal(body, "instruction"),
				Quiet:       boolVal(body, "quiet", false),
				NoWait:      boolVal(body, "no_wait", true),
			})
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			d.broadcastStateAsync(true, "worker.woken", false)
			writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "session": res.Name, "action": action, "window": res.Window, "woken_at": res.WokenAt, "via": "worker", "stdout": res.Message + "\n"})
			return
		case "close":
			mgr := d.workerManager()
			defer mgr.Shutdown()
			res, err := mgr.Close(r.Context(), worker.CloseOptions{
				Name:          sname,
				KillLeftovers: boolVal(body, "kill_leftovers", false),
				Force:         boolVal(body, "force", false),
			})
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			d.stopLiveStream(sname, true, "control.close")
			d.clearRemoteInspectorCache(sname)
			if res != nil && res.Name != "" && res.Name != sname {
				d.clearRemoteInspectorCache(res.Name)
			}
			d.broadcastStateAsync(true, "worker.closed", false)
			payload := map[string]any{"ok": !res.WindowKillFailed, "session": res.Name, "action": action, "archived": res.Archived, "via": "worker", "stdout": res.Message + "\n"}
			if res.WindowKillFailed {
				payload["warning"] = res.Warning
				payload["window_kill_failed"] = true
				payload["window_kill_error"] = res.WindowKillError
				payload["manual_cleanup_cmd"] = res.ManualCleanupCmd
			}
			writeJSON(w, r, http.StatusOK, payload)
			return
		case "discuss_on", "discuss_off":
			state := "on"
			if action == "discuss_off" {
				state = "off"
			}
			mgr := d.workerManager()
			defer mgr.Shutdown()
			res, err := mgr.Discuss(r.Context(), sname, state)
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			d.broadcastStateAsync(true, "worker.discuss", false)
			writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "session": res.Name, "action": action, "mode": res.Mode, "stdout": res.Message + "\n"})
			return
		case "model":
			model := strings.TrimSpace(strVal(body, "model"))
			if model == "" {
				writeJSONError(w, r, http.StatusBadRequest, "model is required")
				return
			}
			mgr := d.workerManager()
			defer mgr.Shutdown()
			res, err := mgr.Model(r.Context(), worker.ModelOptions{
				Name:   sname,
				Model:  model,
				Force:  boolVal(body, "force", false),
				Effort: strVal(body, "effort"),
				NoWait: boolVal(body, "no_wait", true),
			})
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			d.broadcastStateAsync(true, "worker.model", false)
			writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "session": res.Name, "action": action, "model": res.Model, "raw_model": res.Model, "stdout": res.Message + "\n"})
			return
		case "voice":
			va := strVal(body, "voice_action")
			if va == "" {
				va = strVal(body, "sub_action")
			}
			if va == "" {
				va = "toggle"
			}
			mode := strVal(body, "mode")
			res, conflict := d.handleVoiceAction(sname, va, mode, boolVal(body, "force", false))
			if conflict != nil {
				writeJSON(w, r, http.StatusConflict, conflict)
				return
			}
			writeJSON(w, r, http.StatusOK, res)
			return
		default:
			writeJSONError(w, r, http.StatusBadRequest, fmt.Sprintf("unknown control action: %q", action))
			return
		}
	}

	if m := reSessionVoice.FindStringSubmatch(path); len(m) == 2 {
		sname := m[1]
		if err := validateSessionName(sname); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		action := strVal(body, "action")
		if action == "" {
			action = "toggle"
		}
		mode := strVal(body, "mode")
		res, conflict := d.handleVoiceAction(sname, action, mode, boolVal(body, "force", false))
		if conflict != nil {
			writeJSON(w, r, http.StatusConflict, conflict)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	}

	if path == "/api/reviews/submit" {
		res, err := d.Reviews.Submit(body, d.Attachments, func(effectiveTarget, formattedText string) map[string]any {
			out, conflict := d.deliverToSession(effectiveTarget, formattedText, true, false, "user:review", "review_bundle")
			if conflict != nil {
				// Never lose a submitted review; fallback safely to durable UMB.
				tgt := "secretary"
				if effectiveTarget != "secretary" {
					tgt = "worker:" + effectiveTarget
				}
				ev, _, _ := d.UMB.Publish(formattedText, umb.PublishOptions{
					Source:     "user:review",
					Target:     tgt,
					Kind:       "review_bundle",
					WakePolicy: "immediate",
					Ring:       true,
				})
				return map[string]any{
					"ok":              true,
					"via":             "umb_fallback",
					"session":         effectiveTarget,
					"event":           ev,
					"deferred_reason": conflict.Reason,
				}
			}
			return out
		})
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		routedTo := strVal(res, "effective_target")
		if delivery, ok := res["delivery"].(map[string]any); ok {
			if auto, ok := delivery["secretary_autostart"].(bool); ok && auto {
				res["secretary_autostart"] = true
				if st, ok := delivery["secretary_status"].(string); ok && st != "" {
					res["secretary_status"] = st
				}
			}
		}
		d.Events.Broadcast("review.submitted", map[string]any{
			"review_id":        res["review_id"],
			"target_session":   res["target_session"],
			"effective_target": routedTo,
			"routed_to":        routedTo,
			"route_mode":       res["route_mode"],
			"origin_session":   res["origin_session"],
			"count":            res["item_count"],
			"item_count":       res["item_count"],
			"spilled":          res["spilled"],
		}, routedTo)
		writeJSON(w, r, http.StatusOK, res)
		return
	}

	if path == "/api/attachments" {
		b64 := strVal(body, "data_base64")
		filename := strVal(body, "filename")
		if filename == "" {
			filename = "paste.png"
		}
		mimeType := strVal(body, "mime_type")
		if mimeType == "" {
			mimeType = strVal(body, "content_type")
		}
		rec, err := d.Attachments.SaveFromBase64(b64, filename, mimeType)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusCreated, rec)
		return
	}

	if path == "/api/reminders/parse" {
		text := strings.TrimSpace(strVal(body, "text"))
		if text == "" {
			writeJSON(w, r, http.StatusOK, map[string]any{"ok": false, "reason": "empty text"})
			return
		}
		// Fast deterministic parser for common relative specs (e.g. "in 10m check CI").
		fields := strings.Fields(text)
		when := "10m"
		for _, f := range fields {
			if _, ok := lifecycle.ParseDurationSpec(f); ok {
				when = f
				break
			}
		}
		writeJSON(w, r, http.StatusOK, map[string]any{
			"ok":     true,
			"when":   when,
			"target": "secretary",
			"text":   text,
			"source": "builtin",
		})
		return
	}

	if path == "/api/reminders" {
		rem, allOpen, err := d.Lifecycle.Reminders().Add(
			strVal(body, "when"),
			strVal(body, "target"),
			strVal(body, "text"),
			strVal(body, "every"),
			strVal(body, "cron"),
		)
		if err != nil {
			d.writeDomainError(w, r, &BadRequestError{Msg: err.Error()})
			return
		}
		d.Lifecycle.Wake()
		d.broadcastStateAsync(true, "reminder.created", false)
		writeJSON(w, r, http.StatusCreated, map[string]any{
			"ok":        true,
			"id":        rem.ID,
			"reminder":  rem,
			"reminders": allOpen,
			"stdout":    fmt.Sprintf("%s %s → %s %s\n", rem.ID, rem.Due, rem.Target, rem.Text),
		})
		return
	}

	if path == "/api/memory/brief" {
		res, err := d.Providers.Memory.BuildBrief(d.Home, strVal(body, "project_dir"), strVal(body, "prompt"), intVal(body, "top_k", 5))
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusOK, res)
		return
	}

	if path == "/api/memory/tidy" {
		d.handleMemoryTidy(w, r, body)
		return
	}

	if path == "/api/sim/run" {
		engine := strVal(body, "engine")
		scenario := strVal(body, "scenario")
		scenarioFile := strVal(body, "scenario_file")
		if engine == "" || (scenario == "" && scenarioFile == "") {
			writeJSONError(w, r, http.StatusBadRequest, "engine and scenario are required")
			return
		}
		if strings.TrimSpace(strVal(body, "tmux_socket")) != "" {
			writeJSONError(w, r, http.StatusBadRequest, "tmux_socket cannot be specified via HTTP API")
			return
		}
		cfg := config.Load(d.Home)
		d.tmuxMu.RLock()
		bridge := d.tmuxBridge
		d.tmuxMu.RUnlock()
		res, err := simagent.LaunchWorker(r.Context(), simagent.LaunchOptions{
			Home:                   d.Home,
			Engine:                 engine,
			Scenario:               scenario,
			ScenarioFile:           scenarioFile,
			ScenarioFileAllowedDir: filepath.Join(d.Home, "sim-scenarios"),
			Name:                   strVal(body, "name"),
			Task:                   strVal(body, "task"),
			TmuxSession:            strVal(body, "tmux_session"),
			TmuxSocket:             cfg.TmuxSocket,
			TmuxTmpDir:             os.Getenv("TMUX_TMPDIR"),
			EmitReports:            boolVal(body, "emit_reports", false),
			PreferPTY:              boolVal(body, "prefer_pty", false),
			TmuxBridge:             bridge,
			BridgeSocket:           cfg.TmuxSocket,
			PTYHost:                d.PTYHost,
			Registry:               d.Registry,
		})
		if err != nil {
			switch {
			case errors.Is(err, simagent.ErrForbidden):
				writeJSONError(w, r, http.StatusForbidden, err.Error())
			case errors.Is(err, simagent.ErrTooManySimulated):
				writeJSONError(w, r, http.StatusTooManyRequests, err.Error())
			case errors.Is(err, simagent.ErrConflict):
				writeJSONError(w, r, http.StatusConflict, err.Error())
			case errors.Is(err, simagent.ErrInvalidRequest):
				writeJSONError(w, r, http.StatusBadRequest, err.Error())
			default:
				writeJSONError(w, r, http.StatusInternalServerError, err.Error())
			}
			return
		}
		d.broadcastStateAsync(true, "sim.run", false)
		writeJSON(w, r, http.StatusCreated, res)
		return
	}

	if path == "/api/shells" {
		title := strVal(body, "title")
		if title == "" {
			title = strVal(body, "name")
		}
		host := strings.TrimSpace(strVal(body, "host"))
		hostAlias := strings.TrimSpace(strVal(body, "host_alias"))
		cwd := strings.TrimSpace(strVal(body, "cwd"))
		cols := intVal(body, "cols", ptyhost.DefaultCols)
		rows := intVal(body, "rows", ptyhost.DefaultRows)

		var createOpts ptyhost.CreateShellOptions
		if host != "" || hostAlias != "" {
			cfg := config.Load(d.Home)
			rt, err := resolveRemoteShellTarget(host, hostAlias, cfg)
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			sshCmd, err := buildRemoteShellCommand(rt, cwd, d.opts.SSHConfigPath)
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			createOpts = ptyhost.CreateShellOptions{
				CWD:       cwd,
				Host:      rt.Target,
				HostAlias: rt.Alias,
				Remote:    true,
				Title:     title,
				Cols:      cols,
				Rows:      rows,
				Cmd:       sshCmd,
			}
		} else {
			if cwd == "" || sameResolvedPath(cwd, d.Home) {
				cwd = ptyhost.ResolveLocalHome()
			}
			createOpts = ptyhost.CreateShellOptions{
				CWD:   cwd,
				Title: title,
				Cols:  cols,
				Rows:  rows,
			}
		}
		sh, err := d.Shells.Create(createOpts)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusCreated, map[string]any{"ok": true, "shell": sh.ToMap()})
		return
	}

	// ----- Phase-1 compatible POST routes -----

	if path == "/api/workers" {
		name := strings.TrimSpace(strVal(body, "name"))
		if err := validateSessionName(name); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		cmd := extractStringSlice(body["cmd"])
		if len(cmd) == 0 {
			writeJSONError(w, r, http.StatusBadRequest, "name and cmd are required")
			return
		}
		cwd := strVal(body, "cwd")
		if cwd == "" {
			cwd = d.Home
		}
		var envMap map[string]string
		if rawEnv, ok := body["env"].(map[string]any); ok {
			envMap = make(map[string]string, len(rawEnv))
			for k, v := range rawEnv {
				envMap[k] = fmt.Sprint(v)
			}
		}
		sess, err := d.PTYHost.Spawn(name, cwd, cmd, envMap, intVal(body, "cols", ptyhost.DefaultCols), intVal(body, "rows", ptyhost.DefaultRows))
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		writeJSON(w, r, http.StatusCreated, map[string]any{"ok": true, "session": sess.ToMap()})
		return
	}

	if path == "/api/events" {
		text := strings.TrimSpace(strVal(body, "text"))
		if text == "" {
			writeJSONError(w, r, http.StatusBadRequest, "text is required")
			return
		}
		ev, _, err := d.UMB.Publish(text, umb.PublishOptions{
			Source:     strVal(body, "source"),
			Target:     strVal(body, "target"),
			Kind:       strVal(body, "kind"),
			Subtype:    strVal(body, "subtype"),
			Priority:   strVal(body, "priority"),
			WakePolicy: strVal(body, "wake_policy"),
			Key:        strVal(body, "key"),
			EnforceACL: boolVal(body, "enforce_acl", false),
			Ring:       true,
		})
		if err != nil {
			d.writeDomainError(w, r, &BadRequestError{Msg: err.Error()})
			return
		}
		writeJSON(w, r, http.StatusCreated, map[string]any{"ok": true, "event": ev})
		return
	}

	if path == "/api/secretary/chat" {
		text := strings.TrimSpace(strVal(body, "text"))
		if text == "" {
			writeJSONError(w, r, http.StatusBadRequest, "text is required")
			return
		}
		res, conflict := d.deliverToSession("secretary", text, true, boolVal(body, "force", false), "user:workbench", "user_message")
		if conflict != nil {
			writeJSON(w, r, http.StatusConflict, conflict)
			return
		}
		res["queued_event"] = res["event"]
		writeJSON(w, r, http.StatusOK, res)
		return
	}

	if m := reDecisionAnswer.FindStringSubmatch(path); len(m) == 2 {
		decID := m[1]
		numStr := strings.TrimPrefix(strings.TrimPrefix(decID, "q-"), "#")
		num, err := strconv.Atoi(numStr)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid decision id")
			return
		}
		answer := strVal(body, "answer")
		item, err := d.Queue.DecideItem(num, answer, "done", "")
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		dec := map[string]any{"id": decID, "number": num, "status": "done", "answer": answer, "item": item}
		d.Events.Broadcast("decision_answered", dec, "")
		d.broadcastQueueUpdated(map[string]any{"number": num, "answer": answer})
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "decision": dec})
		return
	}

	if m := reTodoDone.FindStringSubmatch(path); len(m) == 2 {
		numStr := m[1]
		num, err := strconv.Atoi(numStr)
		if err != nil {
			writeJSONError(w, r, http.StatusBadRequest, "invalid todo number")
			return
		}
		item, err := d.Queue.CompleteNotice(num, "")
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		d.Events.Broadcast("todo_done", map[string]any{"number": num}, "")
		d.broadcastQueueUpdated(map[string]any{"notice_completed": num})
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "number": num, "item": item})
		return
	}

	if m := reReminderCancel.FindStringSubmatch(path); len(m) == 2 {
		rid := m[1]
		rems, err := d.Lifecycle.Reminders().Cancel(rid, true)
		if err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		d.Events.Broadcast("reminder_cancelled", map[string]any{"id": rid}, "")
		writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "id": rid, "reminders": rems})
		return
	}

	if m := reWorkerAction.FindStringSubmatch(path); len(m) == 3 {
		name := m[1]
		if err := validateSessionName(name); err != nil {
			d.writeDomainError(w, r, err)
			return
		}
		action := m[2]
		switch action {
		case "send":
			text := strVal(body, "text")
			sess := d.PTYHost.GetSession(name)
			if sess != nil && sess.IsAlive() {
				_, eng := d.sessionMetaAndEngine(name)
				if conflict := d.Providers.TUI.CheckGuard(name, eng, "pty", sess.CaptureScreen(80), boolVal(body, "force", false)); conflict != nil {
					writeJSON(w, r, http.StatusConflict, conflict)
					return
				}
				_ = sess.SendInput(text, boolVal(body, "bracketed_paste", true), boolVal(body, "submit", true))
				writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "via": "pty", "worker": name})
				return
			}
			ev, _, _ := d.UMB.Publish(text, umb.PublishOptions{
				Source:     "secretary",
				Target:     "worker:" + name,
				Kind:       "send",
				WakePolicy: "immediate",
				Ring:       true,
			})
			writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "via": "umb", "worker": name, "event": ev})
			return
		case "interrupt":
			d.stopLiveStream(name, true, "control.interrupt")
			key := strVal(body, "key")
			if key == "" {
				key = "Escape"
			}
			via, _ := d.sendKeysToSession(name, []string{key})
			writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "via": via, "worker": name, "key": key})
			return
		case "resize":
			if err := d.PTYHost.Resize(name, intVal(body, "cols", ptyhost.DefaultCols), intVal(body, "rows", ptyhost.DefaultRows)); err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "worker": name})
			return
		case "kill":
			_ = d.PTYHost.Kill(name)
			writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "worker": name})
			return
		case "shelve":
			mgr := d.workerManager()
			defer mgr.Shutdown()
			res, err := mgr.Shelve(r.Context(), worker.ShelveOptions{
				Name:    name,
				Note:    strVal(body, "note"),
				Force:   boolVal(body, "force", false),
				Handoff: boolVal(body, "handoff", false),
			})
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			d.stopLiveStream(name, true, "control.shelve")
			d.Events.Broadcast("worker_shelved", map[string]any{"worker": res.Name}, res.Name)
			d.broadcastStateAsync(true, "worker.shelved", false)
			payload := map[string]any{"ok": !res.WindowKillFailed, "worker": res.Name, "via": "worker", "stdout": res.Message + "\n"}
			if res.WindowKillFailed {
				payload["warning"] = res.Warning
				payload["window_kill_failed"] = true
				payload["window_kill_error"] = res.WindowKillError
				payload["manual_cleanup_cmd"] = res.ManualCleanupCmd
			}
			writeJSON(w, r, http.StatusOK, payload)
			return
		case "wake":
			mgr := d.workerManager()
			defer mgr.Shutdown()
			res, err := mgr.Wake(r.Context(), worker.WakeOptions{
				Name:        name,
				Model:       strVal(body, "model"),
				Dir:         strVal(body, "dir"),
				Instruction: strVal(body, "instruction"),
				Quiet:       boolVal(body, "quiet", false),
				NoWait:      boolVal(body, "no_wait", true),
			})
			if err != nil {
				d.writeDomainError(w, r, err)
				return
			}
			d.broadcastStateAsync(true, "worker.woken", false)
			writeJSON(w, r, http.StatusOK, map[string]any{"ok": true, "worker": res.Name, "window": res.Window, "woken_at": res.WokenAt, "stdout": res.Message + "\n"})
			return
		}
	}

	writeJSONError(w, r, http.StatusNotFound, "not found")
}

// ---------- Session Delivery & Helper Utilities ----------

func (d *Daemon) workerManager() *worker.Manager {
	cfg := config.Load(d.Home)
	d.tmuxMu.RLock()
	bridge := d.tmuxBridge
	d.tmuxMu.RUnlock()
	opts := worker.Options{
		Home:        d.Home,
		CuriaBin:    d.opts.CuriaBin,
		Registry:    d.Registry,
		TmuxBridge:  bridge,
		TmuxSocket:  cfg.TmuxSocket,
		TmuxSession: cfg.TmuxSession,
		TmuxTmpDir:  os.Getenv("TMUX_TMPDIR"),
		PTYHost:     d.PTYHost,
		UMB:         d.UMB,
		SSHConfig:   d.opts.SSHConfigPath,
	}
	if !d.opts.DisableRemoteMux {
		opts.RemoteKillWindowFn = d.daemonRemoteKillWindow
		opts.RemoteListWindowsFn = d.daemonRemoteListWindows
		opts.RemoteCleanupFn = d.daemonRemoteCleanupFiles
	}
	return worker.NewManager(opts)
}

func (d *Daemon) sessionMetaAndEngine(name string) (registry.Worker, string) {
	if name == "secretary" {
		cfg := config.Load(d.Home)
		meta := d.secretaryMeta(cfg)
		return meta, meta.String("agent")
	}
	w, _ := d.Registry.Lookup(name, true)
	eng := "claude"
	if w != nil {
		if a := w.String("agent"); a != "" {
			eng = a
		}
	}
	return w, eng
}

func (d *Daemon) deliverToSession(name, text string, submit, force bool, source, kind string) (map[string]any, *GuardConflict) {
	meta, _ := d.sessionMetaAndEngine(name)
	finalText := text
	var resolvedAtts, warnings []string
	if _, _, isRemote := remoteHostSpecForWorker(meta); isRemote && (strings.Contains(text, "/") || strings.Contains(text, "~")) {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		ft, atts, warns, err := d.prepareSessionMessageAttachments(ctx, meta, text, nil)
		cancel()
		if err == nil {
			finalText = ft
			resolvedAtts = atts
			warnings = warns
		} else {
			warnings = append(warnings, err.Error())
		}
	}
	return d.deliverToSessionPrepared(name, finalText, submit, force, source, kind, resolvedAtts, warnings)
}

func isUserInteractiveSecretaryMessage(name, source, kind string) bool {
	if name != "secretary" {
		return false
	}
	src := strings.ToLower(strings.TrimSpace(source))
	k := strings.ToLower(strings.TrimSpace(kind))
	if strings.HasPrefix(src, "system:") || strings.HasPrefix(src, "worker:") || src == "plugin" || src == "lifecycle" || src == "heartbeat" {
		return false
	}
	if strings.HasPrefix(src, "user:") || src == "user" {
		return true
	}
	switch k {
	case "user_message", "review_bundle", "review":
		return true
	default:
		return false
	}
}

func (d *Daemon) deliverToSessionPrepared(name, text string, submit, force bool, source, kind string, attachments, warnings []string) (map[string]any, *GuardConflict) {
	return d.deliverToSessionPreparedWithOptions(name, text, submit, force, source, kind, attachments, warnings, true)
}

func (d *Daemon) deliverToSessionPreparedWithOptions(name, text string, submit, force bool, source, kind string, attachments, warnings []string, allowAutoStart bool) (map[string]any, *GuardConflict) {
	_, eng := d.sessionMetaAndEngine(name)
	if attachments == nil {
		attachments = []string{}
	}
	attachResult := func(res map[string]any) map[string]any {
		res["attachments"] = attachments
		if len(warnings) > 0 {
			res["warnings"] = warnings
		}
		return res
	}

	// Priority 1: Live local PTY session
	if sess := d.PTYHost.GetSession(name); sess != nil && sess.IsAlive() {
		if conflict := d.Providers.TUI.CheckGuard(name, eng, "pty", sess.CaptureScreen(80), force); conflict != nil {
			return nil, conflict
		}
		_ = sess.SendInput(text, true, submit)
		if submit {
			d.maybeStartLiveStream(name, true)
		}
		return attachResult(map[string]any{
			"ok":      true,
			"via":     "pty",
			"session": name,
		}), nil
	}

	// Priority 2: Connected tmux -CC pane
	if bridge, paneID, _, ok := d.resolveTmuxCCBridge(name); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		screen, _ := bridge.CapturePane(ctx, paneID, true, true, nil)
		if conflict := d.Providers.TUI.CheckGuard(name, eng, "tmux_cc", screen, force); conflict != nil {
			cancel()
			return nil, conflict
		}
		err := bridge.InjectText(ctx, paneID, text, submit)
		cancel()
		if err != nil {
			return nil, &GuardConflict{
				OK:      false,
				Session: name,
				Via:     "tmux_cc",
				Reason:  "tmux_send_failed",
				Error:   err.Error(),
			}
		}
		if submit {
			d.maybeStartLiveStream(name, true)
		}
		return attachResult(map[string]any{
			"ok":      true,
			"via":     "tmux_cc",
			"session": name,
			"target":  paneID,
		}), nil
	}

	// Priority 3: Durable UMB delivery (always succeeds without losing message)
	umbTarget := "secretary"
	if name != "secretary" {
		umbTarget = "worker:" + name
	}
	ev, _, pubErr := d.UMB.Publish(text, umb.PublishOptions{
		Source:     source,
		Target:     umbTarget,
		Kind:       kind,
		WakePolicy: "immediate",
		Ring:       true,
	})
	res := map[string]any{
		"ok":      pubErr == nil,
		"via":     "umb",
		"session": name,
		"event":   ev,
	}
	if pubErr != nil {
		res["error"] = pubErr.Error()
		return attachResult(res), nil
	}
	if submit {
		d.maybeStartLiveStream(name, true)
	}
	// Claude Code secretary's `secretary-watch` consumes `<home>/alerts/*.txt` rather than
	// `umb.db` directly. Mirror secretary messages to alerts/ and mark the UMB row acked so
	// both live and newly-autostarted Claude secretaries consume them exactly once (zero loss,
	// zero duplicate when runClaudeSecretary flushes remaining unacked UMB events).
	if name == "secretary" && strings.EqualFold(eng, "claude") {
		hooks.NewEngine(d.Home).RaiseAlertFile(text, "")
		_, _ = d.UMB.MarkAcked([]int64{ev.ID})
	}
	if allowAutoStart && isUserInteractiveSecretaryMessage(name, source, kind) {
		if autostarted, secStatus := d.maybeAutoStartSecretary(); autostarted {
			res["secretary_autostart"] = true
			if secStatus != "" {
				res["secretary_status"] = secStatus
			}
		}
	}
	return attachResult(res), nil
}

func buildMemoryTidyInstruction(lang string, willRotate bool, activeWorkers int) string {
	if strings.EqualFold(strings.TrimSpace(lang), "en") {
		var step4 string
		if willRotate {
			step4 = "4. Run `curia status --active` to double-check there are no active running workers. Send the user a concise summary checklist of what you updated, then run `curia start --new -d` in the background to smoothly rotate to a fresh, clean secretary session. If your re-check finds newly active workers, finish tidying and send the summary checklist WITHOUT rotating the session."
		} else {
			if activeWorkers > 0 {
				step4 = fmt.Sprintf("4. Detected %d active worker(s) currently running: ONLY finish tidying memory/notes and send the user a concise summary checklist. Do NOT rotate or restart the secretary session (strictly do NOT run `curia start --new -d`).", activeWorkers)
			} else {
				step4 = "4. Session rotation was disabled for this request: ONLY finish tidying memory/notes and send the user a concise summary checklist. Do NOT rotate or restart the secretary session (strictly do NOT run `curia start --new -d`)."
			}
		}
		return strings.Join([]string{
			"[Memory Tidy Request from Workbench]",
			"Please tidy secretary memory and notes while this session's context is still warm, following these steps in order:",
			"1. Distill long-term preferences, conventions, environment changes, and decisions from this conversation; deduplicate/merge updates into `$CURIA_HOME/memory/*.md` and `$CURIA_HOME/memory/INDEX.md` (STRICTLY DO NOT modify `GEMINI.md`).",
			"2. Condense and update `$CURIA_HOME/secretary-notes.md` (clean up settled logs while keeping the latest live environment snapshot, in-flight work, and key milestones).",
			"3. Review pending items in `lessons.md` and finished shelved workers (keep anything needing a user decision — never delete without confirmation).",
			step4,
		}, "\n")
	}

	var step4 string
	if willRotate {
		step4 = "4. 先用 `curia status --active` 再次确认当前无在跑 worker；向用户发一条简短的整理汇总清单后，在后台执行 `curia start --new -d` 平滑换一个干净的新秘书会话。若再次检查发现已有新的在跑 worker，则只完成整理并向用户简短汇报汇总，**不要换会话**。"
	} else {
		if activeWorkers > 0 {
			step4 = fmt.Sprintf("4. 当前检测到 %d 个活跃在跑 worker：本次**只整理记忆与备忘，绝不换会话**（严禁执行 `curia start --new -d`）。完成整理后向用户发一条简短的整理汇总清单即可。", activeWorkers)
		} else {
			step4 = "4. 本次请求指定不换会话：**只整理记忆与备忘，绝不换会话**（严禁执行 `curia start --new -d`）。完成整理后向用户发一条简短的整理汇总清单即可。"
		}
	}
	return strings.Join([]string{
		"【一键整理秘书记忆】",
		"请趁当前会话上下文尚在热态，按以下顺序完成记忆沉淀与备忘精简：",
		"1. 梳理本轮对话中有长期价值的偏好、约定、环境变化与决策，去重/合并更新到 `$CURIA_HOME/memory/*.md` 和 `$CURIA_HOME/memory/INDEX.md`（**严禁修改 `GEMINI.md`**）；",
		"2. 精简更新 `$CURIA_HOME/secretary-notes.md`（清理已结案流水，保留最新现网快照、在途工作与关键节点）；",
		"3. 顺手核对 `lessons.md` 待复盘条目及已完结的搁置 worker（有需用户拍板的保留，不擅自删除）；",
		step4,
	}, "\n")
}

func (d *Daemon) handleMemoryTidy(w http.ResponseWriter, r *http.Request, body map[string]any) {
	rotateSession := boolVal(body, "rotate_session", true)

	// 1. Real secretary liveness check (reuses PR #14 secretaryAlive; never cold-starts a blank secretary).
	if !d.secretaryAlive() {
		writeJSON(w, r, http.StatusConflict, map[string]any{
			"ok":      false,
			"code":    "secretary_not_running",
			"error":   "secretary is not running",
			"session": "secretary",
		})
		return
	}

	// 2. Dedup cooldown check under mutex to prevent double-clicks sending duplicate tidy instructions.
	cooldown := d.memoryTidyCooldown()
	d.memoryTidyMu.Lock()
	now := d.memoryTidyNow()
	if !d.memoryTidyLastAt.IsZero() && now.Sub(d.memoryTidyLastAt) < cooldown {
		d.memoryTidyMu.Unlock()
		writeJSON(w, r, http.StatusConflict, map[string]any{
			"ok":      false,
			"code":    "tidy_already_in_progress",
			"error":   "memory tidy was just triggered; please wait before retrying",
			"session": "secretary",
		})
		return
	}
	prevTidyAt := d.memoryTidyLastAt
	d.memoryTidyLastAt = now
	d.memoryTidyMu.Unlock()

	rollbackCooldown := func() {
		d.memoryTidyMu.Lock()
		if d.memoryTidyLastAt.Equal(now) {
			d.memoryTidyLastAt = prevTidyAt
		}
		d.memoryTidyMu.Unlock()
	}

	// 3. Probe active running workers from registry.
	activeWorkers := d.countActiveWorkersForTidy()
	willRotate := rotateSession && activeWorkers == 0

	// 4. Construct localized instruction and deliver through the same safe path as session send.
	cfg := config.Load(d.Home)
	instruction := buildMemoryTidyInstruction(cfg.Lang(), willRotate, activeWorkers)
	deliverRes, conflict := d.deliverToSessionPreparedWithOptions(
		"secretary",
		instruction,
		true,
		false,
		"user:workbench",
		"user_message",
		nil,
		nil,
		false,
	)
	if conflict != nil {
		rollbackCooldown()
		writeJSON(w, r, http.StatusConflict, conflict)
		return
	}
	if okVal, _ := deliverRes["ok"].(bool); !okVal {
		rollbackCooldown()
		errMsg := strVal(deliverRes, "error")
		if errMsg == "" {
			errMsg = "failed to dispatch memory tidy instruction"
		}
		writeJSONError(w, r, http.StatusInternalServerError, errMsg)
		return
	}

	resp := map[string]any{
		"ok":             true,
		"dispatched":     true,
		"rotate_session": rotateSession,
		"active_workers": activeWorkers,
		"will_rotate":    willRotate,
		"session":        "secretary",
	}
	if via := strVal(deliverRes, "via"); via != "" {
		resp["via"] = via
	}
	if ev, ok := deliverRes["event"]; ok {
		resp["event"] = ev
	}
	writeJSON(w, r, http.StatusOK, resp)
}

func (d *Daemon) sendKeysToSession(name string, keys []string) (string, error) {
	if sess := d.PTYHost.GetSession(name); sess != nil && sess.IsAlive() {
		for _, k := range keys {
			if err := sess.SendKey(k); err != nil {
				return "pty", err
			}
		}
		return "pty", nil
	}
	if bridge, paneID, _, ok := d.resolveTmuxCCBridge(name); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		return "tmux_cc", bridge.SendKeys(ctx, paneID, keys...)
	}
	return "none", nil
}

func (d *Daemon) getVoiceState(session string) (bool, string) {
	d.voiceMu.Lock()
	defer d.voiceMu.Unlock()
	st := d.voiceState[session]
	if st == nil {
		return false, "default"
	}
	active, _ := st["active"].(bool)
	mode, _ := st["mode"].(string)
	if mode == "" {
		mode = "default"
	}
	return active, mode
}

func (d *Daemon) handleVoiceAction(session, action, mode string, force bool) (map[string]any, *GuardConflict) {
	_, eng := d.sessionMetaAndEngine(session)
	if mode == "" {
		mode = "default"
	}
	d.voiceMu.Lock()
	curActive := false
	if st := d.voiceState[session]; st != nil {
		curActive, _ = st["active"].(bool)
	}
	nextActive := curActive
	switch action {
	case "start":
		nextActive = true
	case "stop", "mute":
		nextActive = false
	default:
		nextActive = !curActive
	}
	d.voiceState[session] = map[string]any{"active": nextActive, "mode": mode}
	d.voiceMu.Unlock()

	d.Events.Broadcast("voice.state", map[string]any{
		"session": session,
		"active":  nextActive,
		"mode":    mode,
		"engine":  eng,
	}, session)

	return map[string]any{
		"ok":            true,
		"session":       session,
		"engine":        eng,
		"active":        nextActive,
		"mode":          mode,
		"action":        action,
		"via":           "daemon",
		"delivery":      "state",
		"slash_command": "/voice",
		"command":       "/voice",
		"attachments":   []string{},
	}, nil
}

func queryBool(r *http.Request, key string) bool {
	v := strings.ToLower(strings.TrimSpace(r.URL.Query().Get(key)))
	return v == "1" || v == "true" || v == "yes"
}

func extractKeys(body map[string]any) []string {
	raw, ok := body["keys"]
	if !ok {
		raw = body["key"]
	}
	if s, ok := raw.(string); ok {
		return strings.Fields(s)
	}
	items := extractStringSlice(raw)
	if len(items) == 0 {
		return nil
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, strings.Fields(item)...)
	}
	return out
}

func extractStringSlice(raw any) []string {
	switch v := raw.(type) {
	case string:
		if s := strings.TrimSpace(v); s != "" {
			return []string{s}
		}
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return v
	}
	return nil
}
