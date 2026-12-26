package daemon

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/curia-work/curia/internal/util"
)

// ---------- Attachment Store ----------

const (
	MaxAttachmentBytes   = 25 * 1024 * 1024
	MaxCleanFilenameLen  = 80
	MaxReviewInlineBytes = 32 * 1024
	MaxLocaleKeys        = 5000
)

var (
	allowedMIMEToExts = map[string][]string{
		"image/png":          {".png"},
		"image/jpeg":         {".jpg", ".jpeg"},
		"image/webp":         {".webp"},
		"image/gif":          {".gif"},
		"image/bmp":          {".bmp"},
		"application/pdf":    {".pdf"},
		"text/plain":         {".txt", ".log", ".diff", ".patch"},
		"text/markdown":      {".md", ".markdown"},
		"application/json":   {".json", ".jsonl"},
		"text/csv":           {".csv"},
		"text/yaml":          {".yaml", ".yml"},
		"application/x-yaml": {".yaml", ".yml"},
		"application/xml":    {".xml"},
		"text/xml":           {".xml"},
	}
	allowedExtToMIME = func() map[string]string {
		m := map[string]string{}
		for mt, exts := range allowedMIMEToExts {
			for _, e := range exts {
				if _, ok := m[e]; !ok {
					m[e] = mt
				}
			}
		}
		return m
	}()
	executableMagics = [][]byte{
		{0x7f, 'E', 'L', 'F'},
		{'M', 'Z'},
		{0xfe, 0xed, 0xfa, 0xce},
		{0xfe, 0xed, 0xfa, 0xcf},
		{0xcf, 0xfa, 0xed, 0xfe},
		{0xce, 0xfa, 0xed, 0xfe},
		{0xca, 0xfe, 0xba, 0xbe},
	}
	safeFilenameCharRe = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	safeExtRe          = regexp.MustCompile(`^\.[a-z0-9]{1,10}$`)
	safeTargetRe       = regexp.MustCompile(`^[A-Za-z0-9._:@-]+$`)
	safeLocaleIDRe     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)
	validSourceTypes   = map[string]bool{
		"turn":               true,
		"report_file":        true,
		"git_diff":           true,
		"tmux_capture_block": true,
	}
	forbiddenLocaleKeys = map[string]bool{
		"__proto__":   true,
		"constructor": true,
		"prototype":   true,
	}
)

func sniffMagicMIME(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	case bytes.HasPrefix(data, []byte("BM")):
		return "image/bmp"
	case bytes.HasPrefix(data, []byte("%PDF-")):
		return "application/pdf"
	default:
		return ""
	}
}

func isExecutablePayload(data []byte) bool {
	for _, sig := range executableMagics {
		if bytes.HasPrefix(data, sig) {
			return true
		}
	}
	return false
}

func sanitizeFilename(filename, fallbackExt string) string {
	raw := strings.TrimSpace(strings.ReplaceAll(filename, "\x00", ""))
	parts := regexp.MustCompile(`[/\\]`).Split(raw, -1)
	base := strings.TrimLeft(strings.TrimSpace(parts[len(parts)-1]), ".")
	if base == "" {
		return "attachment" + fallbackExt
	}
	ext := strings.ToLower(filepath.Ext(base))
	stem := strings.TrimSuffix(base, filepath.Ext(base))
	cleanStem := strings.Trim(safeFilenameCharRe.ReplaceAllString(stem, "_"), "._-")
	for strings.Contains(cleanStem, "__") {
		cleanStem = strings.ReplaceAll(cleanStem, "__", "_")
	}
	if cleanStem == "" {
		cleanStem = "attachment"
	}
	if !safeExtRe.MatchString(ext) {
		ext = fallbackExt
	}
	maxStem := MaxCleanFilenameLen - len(ext)
	if maxStem < 8 {
		maxStem = 8
	}
	if len(cleanStem) > maxStem {
		cleanStem = strings.TrimRight(cleanStem[:maxStem], "._-")
		if cleanStem == "" {
			cleanStem = "attachment"
		}
	}
	return cleanStem + ext
}

// AttachmentStore manages private 0700/0600 attachments in <home>/attachments/.
type AttachmentStore struct {
	Home string
	mu   sync.Mutex
}

func NewAttachmentStore(home string) *AttachmentStore {
	return &AttachmentStore{Home: home}
}

func (s *AttachmentStore) dir() string       { return filepath.Join(s.Home, "attachments") }
func (s *AttachmentStore) indexPath() string { return filepath.Join(s.dir(), "index.json") }

func (s *AttachmentStore) loadIndexLocked() map[string]map[string]any {
	b, err := os.ReadFile(s.indexPath())
	if err != nil {
		return map[string]map[string]any{}
	}
	var m map[string]map[string]any
	if json.Unmarshal(b, &m) != nil || m == nil {
		return map[string]map[string]any{}
	}
	return m
}

func (s *AttachmentStore) saveIndexLocked(idx map[string]map[string]any) error {
	b, err := json.MarshalIndent(idx, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(s.indexPath(), append(b, '\n'), 0o600)
}

func containsStr(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// SaveFromBase64 validates and persists an uploaded attachment atomically with 0600 permissions.
func (s *AttachmentStore) SaveFromBase64(b64, filename, contentType string) (map[string]any, error) {
	b64 = strings.TrimSpace(b64)
	if b64 == "" {
		return nil, &BadRequestError{Msg: "data_base64 is required"}
	}
	// Strip optional data URI prefix.
	if strings.HasPrefix(b64, "data:") {
		if comma := strings.IndexByte(b64, ','); comma >= 0 {
			b64 = b64[comma+1:]
		}
	}
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		data, err = base64.RawStdEncoding.DecodeString(b64)
		if err != nil {
			return nil, &BadRequestError{Msg: "invalid base64 payload: " + err.Error()}
		}
	}
	if len(data) == 0 {
		return nil, &BadRequestError{Msg: "attachment payload is empty"}
	}
	if len(data) > MaxAttachmentBytes {
		return nil, &BodyTooLargeError{Msg: fmt.Sprintf("attachment exceeds %d bytes", MaxAttachmentBytes)}
	}
	if isExecutablePayload(data) {
		return nil, &BadRequestError{Msg: "executable binary payloads are not allowed"}
	}

	sniffed := sniffMagicMIME(data)
	declared := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	if declared == "application/octet-stream" {
		declared = ""
	}
	if filename == "" {
		filename = "paste.png"
	}
	parts := regexp.MustCompile(`[/\\]`).Split(strings.ReplaceAll(filename, "\x00", ""), -1)
	rawBase := strings.TrimSpace(parts[len(parts)-1])
	rawExt := strings.ToLower(filepath.Ext(rawBase))

	var resolvedMIME, defaultExt string
	if declared != "" {
		exts, ok := allowedMIMEToExts[declared]
		if !ok {
			return nil, &BadRequestError{Msg: fmt.Sprintf("unsupported attachment MIME type: %q", declared)}
		}
		if sniffed != "" && sniffed != declared {
			return nil, &BadRequestError{Msg: fmt.Sprintf("payload signature (%s) does not match content_type (%s)", sniffed, declared)}
		}
		resolvedMIME = declared
		defaultExt = exts[0]
		if rawExt != "" && !containsStr(exts, rawExt) {
			extMIME, ok := allowedExtToMIME[rawExt]
			if !ok {
				return nil, &BadRequestError{Msg: fmt.Sprintf("disallowed file extension %q", rawExt)}
			}
			if declared == "text/plain" && (strings.HasPrefix(extMIME, "text/") || extMIME == "application/json" || extMIME == "application/x-yaml" || extMIME == "application/xml") {
				resolvedMIME = extMIME
				defaultExt = rawExt
			} else {
				return nil, &BadRequestError{Msg: fmt.Sprintf("extension %q does not match content_type %q", rawExt, declared)}
			}
		}
	} else if rawExt != "" {
		extMIME, ok := allowedExtToMIME[rawExt]
		if !ok {
			return nil, &BadRequestError{Msg: fmt.Sprintf("unsupported attachment extension: %q", rawExt)}
		}
		if sniffed != "" && sniffed != extMIME {
			return nil, &BadRequestError{Msg: fmt.Sprintf("payload signature (%s) does not match extension (%s)", sniffed, rawExt)}
		}
		resolvedMIME = extMIME
		defaultExt = rawExt
	} else if sniffed != "" {
		if exts, ok := allowedMIMEToExts[sniffed]; ok {
			resolvedMIME = sniffed
			defaultExt = exts[0]
		}
	}
	if resolvedMIME == "" {
		return nil, &BadRequestError{Msg: "unable to determine allowed MIME type or extension"}
	}

	cleanName := sanitizeFilename(filename, defaultExt)
	finalExt := strings.ToLower(filepath.Ext(cleanName))
	if !containsStr(allowedMIMEToExts[resolvedMIME], finalExt) {
		stem := strings.TrimSuffix(cleanName, filepath.Ext(cleanName))
		if stem == "" {
			stem = "attachment"
		}
		cleanName = stem + defaultExt
	}

	now := time.Now().UTC()
	var rnd [6]byte
	_, _ = rand.Read(rnd[:])
	attID := fmt.Sprintf("att-%s-%s", now.Format("20060102"), hex.EncodeToString(rnd[:]))
	monthDir := now.Format("2006-01")
	relPath := filepath.Join(monthDir, attID+"-"+cleanName)
	fullPath := filepath.Join(s.dir(), relPath)

	if err := atomicWriteFile(fullPath, data, 0o600); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(data)
	rec := map[string]any{
		"id":            attID,
		"filename":      cleanName,
		"mime_type":     resolvedMIME,
		"content_type":  resolvedMIME,
		"path":          fullPath,
		"relative_path": relPath,
		"size":          len(data),
		"sha256":        hex.EncodeToString(sum[:]),
		"created_at":    now.Format(time.RFC3339),
	}

	s.mu.Lock()
	idx := s.loadIndexLocked()
	idx[attID] = rec
	_ = s.saveIndexLocked(idx)
	s.mu.Unlock()
	return rec, nil
}

// Get retrieves an attachment metadata record by ID.
func (s *AttachmentStore) Get(id string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadIndexLocked()[id]
}

// FindBySHA256Prefix returns the first attachment record whose sha256 starts with prefix (>= 12 hex chars).
func (s *AttachmentStore) FindBySHA256Prefix(prefix string) map[string]any {
	p := strings.ToLower(strings.TrimSpace(prefix))
	if len(p) < 12 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.loadIndexLocked() {
		if sha, ok := rec["sha256"].(string); ok && strings.HasPrefix(strings.ToLower(sha), p) {
			return rec
		}
	}
	return nil
}

// ---------- Review Bundles Store ----------

type ReviewStore struct {
	Home string
	mu   sync.Mutex
}

func NewReviewStore(home string) *ReviewStore {
	return &ReviewStore{Home: home}
}

func sanitizeReviewTarget(target string) (string, error) {
	s := strings.TrimSpace(target)
	if s == "" || s == "." || s == ".." || strings.Contains(s, "..") || strings.ContainsAny(s, "/\\\x00") || strings.HasPrefix(s, "-") || !safeTargetRe.MatchString(s) {
		return "", &BadRequestError{Msg: fmt.Sprintf("invalid target session name: %q", target)}
	}
	return s, nil
}

func (r *ReviewStore) draftsDir() string  { return filepath.Join(r.Home, "drafts") }
func (r *ReviewStore) reviewsDir() string { return filepath.Join(r.Home, "reviews-inline") }

func (r *ReviewStore) draftPath(safeTarget string) string {
	return filepath.Join(r.draftsDir(), safeTarget+".json")
}

func normalizeReviewItems(rawItems []any) ([]map[string]any, error) {
	nowISO := time.Now().UTC().Format(time.RFC3339)
	out := make([]map[string]any, 0, len(rawItems))
	for idx, raw := range rawItems {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, &BadRequestError{Msg: "each review item must be an object"}
		}
		anchorRaw, _ := m["anchor"].(map[string]any)
		if anchorRaw == nil {
			return nil, &BadRequestError{Msg: "review item anchor is required"}
		}
		st := strings.TrimSpace(fmt.Sprint(anchorRaw["source_type"]))
		if !validSourceTypes[st] {
			return nil, &BadRequestError{Msg: fmt.Sprintf("invalid anchor.source_type: %q", st)}
		}
		quoteRaw, _ := anchorRaw["quote"].(map[string]any)
		quote := map[string]any{
			"exact":  strVal(quoteRaw, "exact"),
			"prefix": strVal(quoteRaw, "prefix"),
			"suffix": strVal(quoteRaw, "suffix"),
		}
		anchor := map[string]any{
			"source_type":     st,
			"source_id":       strVal(anchorRaw, "source_id"),
			"turn_id":         anchorRaw["turn_id"],
			"block_index":     anchorRaw["block_index"],
			"section_heading": anchorRaw["section_heading"],
			"file_path":       anchorRaw["file_path"],
			"file_sha256":     anchorRaw["file_sha256"],
			"line_start":      anchorRaw["line_start"],
			"line_end":        anchorRaw["line_end"],
			"quote":           quote,
		}
		id := strVal(m, "id")
		if id == "" {
			var rnd [6]byte
			_, _ = rand.Read(rnd[:])
			id = "ri-" + hex.EncodeToString(rnd[:])
		}
		createdAt := strVal(m, "created_at")
		if createdAt == "" {
			createdAt = nowISO
		}
		attIDs := []string{}
		if rawAids, ok := m["attachment_ids"].([]any); ok {
			for _, a := range rawAids {
				if s := strings.TrimSpace(fmt.Sprint(a)); s != "" {
					attIDs = append(attIDs, s)
				}
			}
		}
		if rawAtts, ok := m["attachments"].([]any); ok {
			for _, a := range rawAtts {
				if am, ok := a.(map[string]any); ok {
					if s := strVal(am, "id"); s != "" && !containsStr(attIDs, s) {
						attIDs = append(attIDs, s)
					}
				}
			}
		}
		out = append(out, map[string]any{
			"id":             id,
			"index":          idx + 1,
			"created_at":     createdAt,
			"updated_at":     createdAt,
			"comment":        strings.TrimSpace(strVal(m, "comment")),
			"attachment_ids": attIDs,
			"anchor":         anchor,
		})
	}
	return out, nil
}

// GetDraft loads a target's saved draft (or empty draft structure).
func (r *ReviewStore) GetDraft(target string) (map[string]any, error) {
	safe, err := sanitizeReviewTarget(target)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b, err := os.ReadFile(r.draftPath(safe))
	if err != nil {
		empty := map[string]any{
			"schema_version": "v1",
			"target":         safe,
			"target_session": safe,
			"origin_session": nil,
			"route_mode":     "direct",
			"summary_note":   "",
			"items":          []any{},
			"updated_at":     "",
		}
		return empty, nil
	}
	var doc map[string]any
	if err := json.Unmarshal(b, &doc); err != nil || doc == nil {
		return map[string]any{
			"schema_version": "v1",
			"target":         safe,
			"target_session": safe,
			"origin_session": nil,
			"route_mode":     "direct",
			"summary_note":   "",
			"items":          []any{},
			"updated_at":     "",
		}, nil
	}
	if _, ok := doc["target_session"]; !ok {
		doc["target_session"] = safe
	}
	if _, ok := doc["route_mode"]; !ok {
		doc["route_mode"] = "direct"
	}
	return doc, nil
}

// ListDrafts lists all persisted drafts.
func (r *ReviewStore) ListDrafts() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	entries, err := os.ReadDir(r.draftsDir())
	if err != nil {
		return []map[string]any{}
	}
	out := []map[string]any{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(r.draftsDir(), e.Name()))
		if err != nil {
			continue
		}
		var doc map[string]any
		if json.Unmarshal(b, &doc) == nil && doc != nil {
			out = append(out, doc)
		}
	}
	return out
}

// SaveDraft validates and persists a target's draft atomically with 0600 permissions.
func (r *ReviewStore) SaveDraft(target string, body map[string]any) (map[string]any, error) {
	safe, err := sanitizeReviewTarget(target)
	if err != nil {
		return nil, err
	}
	rawItems := []any{}
	if v, ok := body["items"]; ok && v != nil {
		sl, ok := v.([]any)
		if !ok {
			return nil, &BadRequestError{Msg: "items must be a list"}
		}
		rawItems = sl
	}
	items, err := normalizeReviewItems(rawItems)
	if err != nil {
		return nil, err
	}
	routeMode := strVal(body, "route_mode")
	if routeMode == "" {
		routeMode = "direct"
	}
	if routeMode != "direct" && routeMode != "via_secretary" {
		return nil, &BadRequestError{Msg: fmt.Sprintf("invalid route_mode: %q", routeMode)}
	}
	doc := map[string]any{
		"schema_version": "v1",
		"target":         safe,
		"target_session": safe,
		"origin_session": body["origin_session"],
		"route_mode":     routeMode,
		"summary_note":   strVal(body, "summary_note"),
		"items":          items,
		"updated_at":     time.Now().UTC().Format(time.RFC3339),
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := atomicWriteFile(r.draftPath(safe), append(b, '\n'), 0o600); err != nil {
		return nil, err
	}
	return doc, nil
}

// Submit archives a review bundle, formats Markdown (spilling >32 KiB to disk), clears draft, and delivers via deliverFn.
func (r *ReviewStore) Submit(body map[string]any, attStore *AttachmentStore, deliverFn func(target, text string) map[string]any) (map[string]any, error) {
	targetRaw := strVal(body, "target_session")
	if targetRaw == "" {
		targetRaw = strVal(body, "target")
	}
	safeTarget, err := sanitizeReviewTarget(targetRaw)
	if err != nil {
		return nil, err
	}
	routeMode := strings.ToLower(strVal(body, "route_mode"))
	if routeMode == "" {
		routeMode = "direct"
	}
	if routeMode != "direct" && routeMode != "via_secretary" {
		return nil, &BadRequestError{Msg: fmt.Sprintf("invalid route_mode: %q", routeMode)}
	}
	rawItems, ok := body["items"].([]any)
	if !ok || len(rawItems) == 0 {
		return nil, &BadRequestError{Msg: "items must be a non-empty list"}
	}
	items, err := normalizeReviewItems(rawItems)
	if err != nil {
		return nil, err
	}
	summaryNote := strVal(body, "summary_note")
	originSession := strVal(body, "origin_session")

	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	reviewID := fmt.Sprintf("rev-%s-%s", time.Now().UTC().Format("20060102-150405"), hex.EncodeToString(rnd[:]))

	var md strings.Builder
	effectiveTarget := safeTarget
	if routeMode == "via_secretary" {
		effectiveTarget = "secretary"
		src := originSession
		if src == "" {
			src = safeTarget
		}
		fmt.Fprintf(&md, "[BatchReview %s] Review routed via secretary (%d items, origin: `%s`)\n", reviewID, len(items), src)
	} else {
		fmt.Fprintf(&md, "[BatchReview %s] Inline review feedback (target: `%s`, %d items)\n", reviewID, safeTarget, len(items))
	}
	for i, it := range items {
		anchor, _ := it["anchor"].(map[string]any)
		quote, _ := anchor["quote"].(map[string]any)
		exact := strVal(quote, "exact")
		comment := strVal(it, "comment")
		fmt.Fprintf(&md, "\n### #%d `%s`", i+1, strVal(anchor, "source_type"))
		if fp := strVal(anchor, "file_path"); fp != "" {
			fmt.Fprintf(&md, " · `%s`", fp)
		}
		md.WriteString("\n")
		if exact != "" {
			md.WriteString("> " + strings.ReplaceAll(exact, "\n", "\n> ") + "\n\n")
		}
		if comment != "" {
			fmt.Fprintf(&md, "**Comment**: %s\n", comment)
		}
		if aids, ok := it["attachment_ids"].([]string); ok && len(aids) > 0 {
			md.WriteString("**Attachments**:\n")
			for _, aid := range aids {
				p := aid
				if attStore != nil {
					if rec := attStore.Get(aid); rec != nil {
						if rp := strVal(rec, "path"); rp != "" {
							p = rp
						}
					}
				}
				fmt.Fprintf(&md, "- `%s`\n", p)
			}
		}
	}
	if summaryNote != "" {
		md.WriteString("\n### Summary\n" + summaryNote + "\n")
	}
	fullMD := md.String()

	jsonPath := filepath.Join(r.reviewsDir(), reviewID+".json")
	archive := map[string]any{
		"schema_version":   "v1",
		"review_id":        reviewID,
		"target_session":   safeTarget,
		"effective_target": effectiveTarget,
		"route_mode":       routeMode,
		"origin_session":   originSession,
		"summary_note":     summaryNote,
		"items":            items,
		"created_at":       time.Now().UTC().Format(time.RFC3339),
	}
	ab, _ := json.MarshalIndent(archive, "", "  ")
	_ = atomicWriteFile(jsonPath, append(ab, '\n'), 0o600)

	spilled := false
	formattedText := fullMD
	if len([]byte(fullMD)) > MaxReviewInlineBytes {
		spilled = true
		mdPath := filepath.Join(r.reviewsDir(), reviewID+".md")
		_ = atomicWriteFile(mdPath, []byte(fullMD), 0o600)
		formattedText = fmt.Sprintf("[BatchReview %s] Full review (%d bytes, %d items) saved to `%s` (JSON: `%s`). Please read it before proceeding.\n",
			reviewID, len([]byte(fullMD)), len(items), mdPath, jsonPath)
	}

	var delivery map[string]any
	if deliverFn != nil {
		delivery = deliverFn(effectiveTarget, formattedText)
	}

	r.mu.Lock()
	_ = os.Remove(r.draftPath(safeTarget))
	r.mu.Unlock()

	return map[string]any{
		"ok":               true,
		"routed_to":        effectiveTarget,
		"review_id":        reviewID,
		"target_session":   safeTarget,
		"effective_target": effectiveTarget,
		"route_mode":       routeMode,
		"origin_session":   originSession,
		"item_count":       len(items),
		"spilled":          spilled,
		"formatted_text":   formattedText,
		"full_markdown":    fullMD,
		"delivery":         delivery,
	}, nil
}

// ---------- Locale Store ----------

type LocaleStore struct {
	Home string
	mu   sync.Mutex
}

func NewLocaleStore(home string) *LocaleStore {
	return &LocaleStore{Home: home}
}

func (l *LocaleStore) dir() string { return filepath.Join(l.Home, "locales") }

func validateLocaleID(id string) (string, error) {
	s := strings.TrimSpace(id)
	if !safeLocaleIDRe.MatchString(s) {
		return "", &BadRequestError{Msg: fmt.Sprintf("invalid locale id: %q", id)}
	}
	return s, nil
}

func (l *LocaleStore) filePath(cleanID string) string {
	return filepath.Join(l.dir(), cleanID+".json")
}

func normalizeLocaleDoc(id string, body map[string]any, updatedAt string) (map[string]any, error) {
	rawMsgs, ok := body["messages"]
	if !ok {
		return nil, &BadRequestError{Msg: "messages object is required"}
	}
	msgMap, ok := rawMsgs.(map[string]any)
	if !ok {
		return nil, &BadRequestError{Msg: "messages must be a JSON object"}
	}
	if len(msgMap) > MaxLocaleKeys {
		return nil, &BadRequestError{Msg: fmt.Sprintf("too many locale keys (%d > %d)", len(msgMap), MaxLocaleKeys)}
	}
	msgs := make(map[string]string, len(msgMap))
	for k, v := range msgMap {
		if forbiddenLocaleKeys[k] {
			return nil, &BadRequestError{Msg: fmt.Sprintf("forbidden locale key: %q", k)}
		}
		sv, ok := v.(string)
		if !ok {
			return nil, &BadRequestError{Msg: fmt.Sprintf("locale message %q must be a string", k)}
		}
		msgs[k] = sv
	}
	name := strVal(body, "name")
	if name == "" {
		name = id
	}
	baseLocale := strVal(body, "baseLocale")
	if baseLocale == "" {
		baseLocale = "en"
	}
	if updatedAt == "" {
		updatedAt = strVal(body, "updatedAt")
	}
	if updatedAt == "" {
		updatedAt = time.Now().UTC().Format(time.RFC3339)
	}
	return map[string]any{
		"id":         id,
		"name":       name,
		"baseLocale": baseLocale,
		"keyCount":   len(msgs),
		"updatedAt":  updatedAt,
		"messages":   msgs,
	}, nil
}

func (l *LocaleStore) List(includeMessages bool) map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	entries, err := os.ReadDir(l.dir())
	items := []map[string]any{}
	if err == nil {
		sort.Slice(entries, func(i, j int) bool {
			return strings.ToLower(entries[i].Name()) < strings.ToLower(entries[j].Name())
		})
		for _, e := range entries {
			name := e.Name()
			if strings.HasPrefix(name, ".") || !strings.HasSuffix(strings.ToLower(name), ".json") {
				continue
			}
			full := filepath.Join(l.dir(), name)
			lfi, err := os.Lstat(full)
			if err != nil || lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
				continue
			}
			id := strings.TrimSuffix(name, filepath.Ext(name))
			if _, err := validateLocaleID(id); err != nil {
				continue
			}
			b, err := os.ReadFile(full)
			if err != nil || len(b) > MaxLocaleJSONBytes {
				continue
			}
			var raw map[string]any
			if json.Unmarshal(b, &raw) != nil {
				continue
			}
			doc, err := normalizeLocaleDoc(id, raw, lfi.ModTime().UTC().Format(time.RFC3339))
			if err != nil {
				continue
			}
			if !includeMessages {
				delete(doc, "messages")
			}
			items = append(items, doc)
		}
	}
	return map[string]any{
		"ok":          true,
		"locales_dir": l.dir(),
		"locales":     items,
	}
}

func (l *LocaleStore) Get(id string) (map[string]any, error) {
	cleanID, err := validateLocaleID(id)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.filePath(cleanID)
	lfi, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, &NotFoundError{Msg: "locale not found: " + cleanID}
		}
		return nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, &PathAccessError{Msg: "symlink locale file is not allowed"}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, &BadRequestError{Msg: "invalid JSON in locale: " + err.Error()}
	}
	doc, err := normalizeLocaleDoc(cleanID, raw, lfi.ModTime().UTC().Format(time.RFC3339))
	if err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "locale": doc}, nil
}

func (l *LocaleStore) Save(id string, body map[string]any) (map[string]any, error) {
	cleanID, err := validateLocaleID(id)
	if err != nil {
		return nil, err
	}
	for k := range body {
		if forbiddenLocaleKeys[k] {
			return nil, &BadRequestError{Msg: fmt.Sprintf("forbidden key: %q", k)}
		}
	}
	nowISO := time.Now().UTC().Format(time.RFC3339)
	doc, err := normalizeLocaleDoc(cleanID, body, nowISO)
	if err != nil {
		return nil, err
	}
	persisted := map[string]any{
		"id":         doc["id"],
		"name":       doc["name"],
		"baseLocale": doc["baseLocale"],
		"updatedAt":  doc["updatedAt"],
		"messages":   doc["messages"],
	}
	payload, err := json.MarshalIndent(persisted, "", "  ")
	if err != nil {
		return nil, err
	}
	payload = append(payload, '\n')
	if len(payload) > MaxLocaleJSONBytes {
		return nil, &BodyTooLargeError{Msg: fmt.Sprintf("locale payload too large (%d > %d bytes)", len(payload), MaxLocaleJSONBytes)}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.filePath(cleanID)
	if lfi, err := os.Lstat(p); err == nil {
		if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
			return nil, &PathAccessError{Msg: "symlink locale file is not allowed"}
		}
	}
	if err := atomicWriteFile(p, payload, 0o644); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "locale": doc}, nil
}

func (l *LocaleStore) Delete(id string) (map[string]any, error) {
	cleanID, err := validateLocaleID(id)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	p := l.filePath(cleanID)
	lfi, err := os.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, &NotFoundError{Msg: "locale not found: " + cleanID}
		}
		return nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() {
		return nil, &PathAccessError{Msg: "symlink locale file is not allowed"}
	}
	if err := os.Remove(p); err != nil {
		return nil, err
	}
	return map[string]any{"ok": true, "id": cleanID}, nil
}

func strVal(m map[string]any, key string) string { return util.MapStr(m, key) }
