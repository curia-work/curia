package util

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// IsLoopbackHostname reports whether host is a literal loopback hostname or IP
// (127.0.0.1, localhost, or ::1).
func IsLoopbackHostname(host string) bool {
	switch strings.ToLower(host) {
	case "127.0.0.1", "localhost", "::1":
		return true
	default:
		return false
	}
}

// ParseHostHeaderHostname strictly extracts the lowercased hostname from an
// HTTP Host header (host, host:port, [ipv6], or [ipv6]:port), rejecting
// malformed values, out-of-range ports, and control/delimiter characters.
func ParseHostHeaderHostname(rawHost string) (string, bool) {
	raw := strings.TrimSpace(rawHost)
	if raw == "" {
		return "", false
	}
	for _, r := range raw {
		if r <= 0x20 || r == 0x7f || r == '/' || r == '\\' || r == '@' || r == '?' || r == '#' {
			return "", false
		}
	}
	if strings.HasPrefix(raw, "[") {
		end := strings.IndexByte(raw, ']')
		if end <= 1 {
			return "", false
		}
		host := raw[1:end]
		rest := raw[end+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return "", false
			}
			p, err := strconv.Atoi(rest[1:])
			if err != nil || p <= 0 || p > 65535 {
				return "", false
			}
		}
		if net.ParseIP(host) == nil {
			return "", false
		}
		return strings.ToLower(host), true
	}
	if strings.Contains(raw, ":") {
		host, portStr, err := net.SplitHostPort(raw)
		if err != nil || host == "" {
			return "", false
		}
		p, perr := strconv.Atoi(portStr)
		if perr != nil || p <= 0 || p > 65535 {
			return "", false
		}
		return strings.ToLower(host), true
	}
	return strings.ToLower(raw), true
}

// IsLoopbackHost reports whether rawHost (hostname, IP, bare ::1, or host:port)
// refers to a loopback host.
func IsLoopbackHost(rawHost string) bool {
	host, ok := ParseHostHeaderHostname(rawHost)
	if !ok {
		return strings.ToLower(strings.TrimSpace(rawHost)) == "::1"
	}
	return IsLoopbackHostname(host)
}

// ValidateLoopbackHost enforces that a bind host is loopback (127.0.0.1,
// localhost, or ::1), defaulting empty input to defaultHost.
func ValidateLoopbackHost(host, defaultHost string) (string, error) {
	h := strings.TrimSpace(host)
	if h == "" {
		return defaultHost, nil
	}
	h = strings.TrimPrefix(strings.TrimSuffix(h, "]"), "[")
	if IsLoopbackHostname(h) {
		return h, nil
	}
	return "", fmt.Errorf("daemon host must be loopback (127.0.0.1, localhost, or ::1), got %q", host)
}

// NormalizeAllowedHosts sanitizes and deduplicates an explicit extra-Host allowlist.
func NormalizeAllowedHosts(hosts []string) []string {
	if len(hosts) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(hosts))
	out := make([]string, 0, len(hosts))
	for _, raw := range hosts {
		h := strings.TrimSpace(raw)
		if h == "" || h == "*" {
			continue
		}
		if parsed, ok := ParseHostHeaderHostname(h); ok {
			h = parsed
		} else {
			h = strings.ToLower(strings.Trim(h, "[]"))
		}
		if h == "" || h == "*" || strings.ContainsAny(h, " \t\r\n\x00/@?\\#") {
			continue
		}
		if _, dup := seen[h]; !dup {
			seen[h] = struct{}{}
			out = append(out, h)
		}
	}
	return out
}

// IsAllowedHost strictly validates an HTTP Host header against loopback hosts
// (and any explicitly configured extraAllowed hosts) to prevent DNS Rebinding.
func IsAllowedHost(rawHost string, extraAllowed []string) bool {
	host, ok := ParseHostHeaderHostname(rawHost)
	if !ok {
		return false
	}
	if IsLoopbackHostname(host) {
		return true
	}
	for _, allowed := range extraAllowed {
		if allowed != "" && allowed != "*" && strings.EqualFold(host, allowed) {
			return true
		}
	}
	return false
}

// parseCleanOrigin validates structural Origin invariants (scheme, no userinfo,
// no non-root path, no query/fragment, valid optional port).
func parseCleanOrigin(origin string, allowHTTPS bool) (*url.URL, bool) {
	raw := strings.TrimSpace(origin)
	if raw == "" {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && (!allowHTTPS || scheme != "https") {
		return nil, false
	}
	if u.User != nil {
		return nil, false
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return nil, false
	}
	if p := u.Port(); p != "" {
		portNum, err := strconv.Atoi(p)
		if err != nil || portNum <= 0 || portNum > 65535 {
			return nil, false
		}
	}
	return u, true
}

// IsAllowedLoopbackOrigin strictly validates a non-empty loopback HTTP Origin.
func IsAllowedLoopbackOrigin(origin string) bool {
	u, ok := parseCleanOrigin(origin, false)
	if !ok {
		return false
	}
	return IsLoopbackHostname(u.Hostname())
}

// IsAllowedTauriOrigin strictly validates canonical Tauri 2 desktop WebView origins
// (tauri://localhost on Linux/macOS, http(s)://tauri.localhost on Windows) with no
// userinfo, custom port, path, query, or fragment.
func IsAllowedTauriOrigin(origin string) bool {
	switch strings.ToLower(strings.TrimSpace(origin)) {
	case "tauri://localhost", "http://tauri.localhost", "https://tauri.localhost":
		return true
	default:
		return false
	}
}

// IsAllowedOrigin validates an Origin against loopback HTTP origins or any
// explicitly configured extraAllowed hosts (http or https).
func IsAllowedOrigin(origin string, extraAllowed []string) bool {
	if IsAllowedLoopbackOrigin(origin) {
		return true
	}
	if len(extraAllowed) == 0 {
		return false
	}
	u, ok := parseCleanOrigin(origin, true)
	if !ok {
		return false
	}
	host := strings.ToLower(u.Hostname())
	for _, allowed := range extraAllowed {
		if allowed != "" && allowed != "*" && strings.EqualFold(host, allowed) {
			return true
		}
	}
	return false
}

// IsStrictSameOrigin enforces exact Origin host:port parity with reqHost
// (rejecting cross-port loopback origins while keeping http-only for loopback).
func IsStrictSameOrigin(origin, reqHost string, extraAllowed []string) bool {
	u, ok := parseCleanOrigin(origin, true)
	if !ok {
		return false
	}
	if !IsAllowedHost(u.Host, extraAllowed) {
		return false
	}
	if IsLoopbackHostname(u.Hostname()) && !strings.EqualFold(u.Scheme, "http") {
		return false
	}
	return strings.EqualFold(u.Host, strings.TrimSpace(reqHost))
}

// IsLoopbackURL reports whether raw parses as a URL targeting a loopback host.
func IsLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	return IsLoopbackHostname(u.Hostname())
}

// VerifyTokenConstantTime compares got against expected in constant time,
// rejecting empty tokens.
func VerifyTokenConstantTime(got, expected string) bool {
	if got == "" || expected == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(expected)) == 1
}

// SetCORSHeaders applies standard CORS response headers for an already-validated origin.
func SetCORSHeaders(w http.ResponseWriter, origin, methods, headers string) {
	if origin == "" {
		return
	}
	w.Header().Set("Access-Control-Allow-Origin", origin)
	w.Header().Set("Vary", "Origin")
	w.Header().Set("Access-Control-Allow-Methods", methods)
	w.Header().Set("Access-Control-Allow-Headers", headers)
	w.Header().Set("Access-Control-Max-Age", "600")
}

// WriteJSON encodes payload as UTF-8 JSON with nosniff and Content-Length headers.
func WriteJSON(w http.ResponseWriter, status int, payload any) {
	b, err := json.Marshal(payload)
	if err != nil {
		status = http.StatusInternalServerError
		b = []byte(`{"error":"json marshal failed"}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(b)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}
