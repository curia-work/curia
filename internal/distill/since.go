package distill

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const DefaultSince = "7d"

var durationTokenRe = regexp.MustCompile(`(\d+)([wdhms])`)

// ParseSince parses a relative duration (e.g. "7d", "24h", "14d", "30d", "2w", "1d12h", "90m")
// or an absolute timestamp ("2026-12-22", "2026-12-22 09:00", RFC3339) into a cutoff time <= now.
// Empty spec defaults to 7d.
func ParseSince(spec string, now time.Time) (time.Time, error) {
	if now.IsZero() {
		now = time.Now()
	}
	s := strings.TrimSpace(spec)
	if s == "" {
		s = DefaultSince
	}

	if d, ok, err := parseRelativeDuration(s); ok {
		if err != nil {
			return time.Time{}, err
		}
		if d <= 0 {
			return time.Time{}, fmt.Errorf("invalid --since %q: duration must be positive", spec)
		}
		return now.Add(-d), nil
	}

	// Try standard Go duration (handles e.g. "1.5h", "24h30m").
	if !strings.HasPrefix(s, "-") {
		if d, err := time.ParseDuration(s); err == nil {
			if d <= 0 {
				return time.Time{}, fmt.Errorf("invalid --since %q: duration must be positive", spec)
			}
			return now.Add(-d), nil
		}
	}

	// Try absolute date / timestamp formats.
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	loc := now.Location()
	for _, layout := range []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		"2006-01-02T15:04:05",
		"2006-01-02T15:04",
		"2006-01-02",
	} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return t, nil
		}
	}

	return time.Time{}, fmt.Errorf("invalid --since %q (examples: 24h, 7d, 14d, 30d, 2w, 2026-12-22)", spec)
}

func parseRelativeDuration(s string) (time.Duration, bool, error) {
	low := strings.ToLower(strings.TrimSpace(s))
	if low == "" || strings.HasPrefix(low, "-") {
		return 0, false, nil
	}
	matches := durationTokenRe.FindAllStringSubmatchIndex(low, -1)
	if len(matches) == 0 {
		return 0, false, nil
	}
	// Ensure the entire string is covered by valid tokens without garbage.
	pos := 0
	var total time.Duration
	for _, m := range matches {
		if m[0] != pos {
			return 0, false, nil
		}
		pos = m[1]
		numStr := low[m[2]:m[3]]
		unit := low[m[4]:m[5]]
		val, err := strconv.ParseInt(numStr, 10, 64)
		if err != nil {
			return 0, true, fmt.Errorf("invalid --since %q: %w", s, err)
		}
		var mult time.Duration
		switch unit {
		case "w":
			mult = 7 * 24 * time.Hour
		case "d":
			mult = 24 * time.Hour
		case "h":
			mult = time.Hour
		case "m":
			mult = time.Minute
		case "s":
			mult = time.Second
		default:
			return 0, false, nil
		}
		if val > math.MaxInt64/int64(mult) {
			return 0, true, fmt.Errorf("invalid --since %q: duration overflow", s)
		}
		total += time.Duration(val) * mult
	}
	if pos != len(low) {
		return 0, false, nil
	}
	return total, true, nil
}

// ParseTimestamp parses ISO8601 / RFC3339 / common transcript timestamps.
func ParseTimestamp(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999Z0700",
		"2006-01-02T15:04:05Z0700",
		"2006-01-02 15:04:05Z07:00",
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// FormatBytes formats a byte count in human-readable units.
func FormatBytes(n int64) string {
	if n < 0 {
		n = 0
	}
	const (
		kb = 1024
		mb = 1024 * kb
		gb = 1024 * mb
	)
	switch {
	case n >= gb:
		return fmt.Sprintf("%.2f GB", float64(n)/float64(gb))
	case n >= mb:
		return fmt.Sprintf("%.2f MB", float64(n)/float64(mb))
	case n >= kb:
		return fmt.Sprintf("%.1f KB", float64(n)/float64(kb))
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// CompressionRatio computes raw/clean (0 when clean == 0 or raw == 0).
func CompressionRatio(rawBytes, cleanBytes int64) float64 {
	if rawBytes <= 0 || cleanBytes <= 0 {
		return 0
	}
	return float64(rawBytes) / float64(cleanBytes)
}

// DenoisePct computes the percentage of raw bytes stripped: (1 - clean/raw) * 100, clamped to [0, 100].
func DenoisePct(rawBytes, cleanBytes int64) float64 {
	if rawBytes <= 0 {
		return 0
	}
	if cleanBytes <= 0 {
		return 100
	}
	pct := (1.0 - float64(cleanBytes)/float64(rawBytes)) * 100.0
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}
