package secretary

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/lifecycle"
)

var (
	zhRelMinRe   = regexp.MustCompile(`^(\d+)\s*(?:分钟|分)(?:后|以后|之后)?$`)
	zhRelHourRe  = regexp.MustCompile(`^(\d+)\s*(?:小时|钟头)(?:后|以后|之后)?$`)
	zhRelDayRe   = regexp.MustCompile(`^(\d+)\s*天(?:后|以后|之后)?$`)
	enRelInRe    = regexp.MustCompile(`(?i)^(?:in\s+)?(\d+)\s*(seconds?|secs?|s|minutes?|mins?|m|hours?|hrs?|h|days?|d)$`)
	dayClockRe   = regexp.MustCompile(`(?i)^(today|tomorrow|今天|明天|后天)\s+(\d{1,2}):(\d{2})$`)
	dayOnlyRe    = regexp.MustCompile(`(?i)^(tomorrow|明天|后天)$`)
	halfHourZhRe = regexp.MustCompile(`^半(?:个)?小时(?:后|以后|之后)?$`)
)

// ParseRemindWhen parses structured and Chinese/English natural-language reminder timestamps
// (e.g. "10m", "2h", "1d", "15:30", "2026-12-27 09:00", "tomorrow 09:00", "明天 09:00", "30分钟后", "半小时后").
func ParseRemindWhen(raw string, now time.Time) (time.Time, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, errors.New("when is required")
	}
	if now.IsZero() {
		now = time.Now()
	}

	// 1. Standard lifecycle.ParseWhen ("10m", "2h", "1d", RFC3339, "YYYY-MM-DD HH:MM", "HH:MM").
	if t, err := lifecycle.ParseWhen(s, now); err == nil {
		return t, nil
	}

	// 2. Chinese relative expressions.
	if halfHourZhRe.MatchString(s) {
		return now.Add(30 * time.Minute).UTC(), nil
	}
	if m := zhRelMinRe.FindStringSubmatch(s); len(m) == 2 {
		n, _ := strconv.Atoi(m[1])
		if n > 0 {
			return now.Add(time.Duration(n) * time.Minute).UTC(), nil
		}
	}
	if m := zhRelHourRe.FindStringSubmatch(s); len(m) == 2 {
		n, _ := strconv.Atoi(m[1])
		if n > 0 {
			return now.Add(time.Duration(n) * time.Hour).UTC(), nil
		}
	}
	if m := zhRelDayRe.FindStringSubmatch(s); len(m) == 2 {
		n, _ := strconv.Atoi(m[1])
		if n > 0 {
			return now.Add(time.Duration(n) * 24 * time.Hour).UTC(), nil
		}
	}

	// 3. English natural relative expressions ("in 30 minutes", "2 hours", "1 day").
	if m := enRelInRe.FindStringSubmatch(s); len(m) == 3 {
		n, _ := strconv.Atoi(m[1])
		unit := strings.ToLower(m[2])
		if n > 0 {
			switch {
			case strings.HasPrefix(unit, "s"):
				return now.Add(time.Duration(n) * time.Second).UTC(), nil
			case strings.HasPrefix(unit, "m"):
				return now.Add(time.Duration(n) * time.Minute).UTC(), nil
			case strings.HasPrefix(unit, "h"):
				return now.Add(time.Duration(n) * time.Hour).UTC(), nil
			case strings.HasPrefix(unit, "d"):
				return now.Add(time.Duration(n) * 24 * time.Hour).UTC(), nil
			}
		}
	}

	// 4. Relative day + HH:MM ("tomorrow 09:00", "明天 09:30", "后天 14:00", "today 18:00").
	if m := dayClockRe.FindStringSubmatch(s); len(m) == 4 {
		dayWord := strings.ToLower(m[1])
		hh, _ := strconv.Atoi(m[2])
		mm, _ := strconv.Atoi(m[3])
		if hh >= 0 && hh <= 23 && mm >= 0 && mm <= 59 {
			addDays := 0
			switch dayWord {
			case "tomorrow", "明天":
				addDays = 1
			case "后天":
				addDays = 2
			}
			base := now.AddDate(0, 0, addDays)
			cand := time.Date(base.Year(), base.Month(), base.Day(), hh, mm, 0, 0, now.Location())
			return cand.UTC(), nil
		}
	}
	if m := dayOnlyRe.FindStringSubmatch(s); len(m) == 2 {
		addDays := 1
		if m[1] == "后天" {
			addDays = 2
		}
		base := now.AddDate(0, 0, addDays)
		cand := time.Date(base.Year(), base.Month(), base.Day(), 9, 0, 0, 0, now.Location())
		return cand.UTC(), nil
	}

	return time.Time{}, fmt.Errorf("invalid reminder time %q (expected e.g. 10m, 2h, 15:30, 2026-12-27 09:00, tomorrow 09:00)", raw)
}

// FormatReminderTime formats an ISO8601 due string into a compact local timestamp.
func FormatReminderTime(iso string) string {
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return iso
	}
	return t.Local().Format("2006-01-02 15:04")
}

// FormatRepeat returns a display label for a reminder's recurrence (`every` or `cron`).
func FormatRepeat(every, cronExpr string, zh bool) string {
	if cronExpr != "" {
		return "cron " + cronExpr
	}
	if every != "" {
		if zh {
			return "每 " + every
		}
		return "every " + every
	}
	return ""
}
