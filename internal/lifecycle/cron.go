package lifecycle

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

var cronMonthNames = map[string]int{
	"jan": 1, "feb": 2, "mar": 3, "apr": 4, "may": 5, "jun": 6,
	"jul": 7, "aug": 8, "sep": 9, "oct": 10, "nov": 11, "dec": 12,
}

var cronDowNames = map[string]int{
	"sun": 0, "mon": 1, "tue": 2, "wed": 3, "thu": 4, "fri": 5, "sat": 6,
}

const maxCronSearchYears = 8

// CronSpec is a validated 5-field cron expression matching core/cron_expr.py.
type CronSpec struct {
	Expr        string
	Minutes     map[int]bool
	Hours       map[int]bool
	DOMs        map[int]bool
	DOMLast     bool
	DOMWildcard bool
	Months      map[int]bool
	DOWs        map[int]bool // 0=Sun, 1=Mon, ..., 6=Sat
	DOWWildcard bool
}

func daysInMonth(year int, month time.Month) int {
	return time.Date(year, month+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// MatchesDay reports whether (year, month, day) satisfies DOM/DOW rules (Vixie OR semantics).
func (c *CronSpec) MatchesDay(year int, month time.Month, day int) bool {
	lastDay := daysInMonth(year, month)
	domMatch := c.DOMs[day] || (c.DOMLast && day == lastDay)
	dow := int(time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Weekday()) // 0=Sun..6=Sat
	dowMatch := c.DOWs[dow]

	if c.DOMWildcard && c.DOWWildcard {
		return true
	}
	if c.DOMWildcard {
		return dowMatch
	}
	if c.DOWWildcard {
		return domMatch
	}
	return domMatch || dowMatch
}

func parseCronAtom(token string, lo, hi int, names map[string]int, isDow bool) (int, error) {
	s := strings.ToLower(strings.TrimSpace(token))
	if s == "" {
		return 0, errors.New("empty cron value")
	}
	if names != nil {
		if v, ok := names[s]; ok {
			return v, nil
		}
	}
	val, err := strconv.Atoi(s)
	if err != nil {
		return 0, fmt.Errorf("invalid cron token %q", token)
	}
	maxVal := hi
	if isDow {
		maxVal = 7
	}
	if val < lo || val > maxVal {
		return 0, fmt.Errorf("cron value %d out of range [%d, %d]", val, lo, maxVal)
	}
	return val, nil
}

func parseCronField(field string, lo, hi int, names map[string]int, allowLast, isDow bool) (map[int]bool, bool, bool, error) {
	raw := strings.TrimSpace(field)
	if raw == "" {
		return nil, false, false, errors.New("empty cron field")
	}
	isWildcard := raw == "*"
	vals := map[int]bool{}
	hasLast := false

	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, false, false, fmt.Errorf("empty list item in cron field %q", field)
		}
		if allowLast && strings.EqualFold(part, "L") {
			hasLast = true
			continue
		}
		step := 1
		basePart := part
		hasStep := false
		if strings.Contains(part, "/") {
			sub := strings.Split(part, "/")
			if len(sub) != 2 || strings.TrimSpace(sub[0]) == "" || strings.TrimSpace(sub[1]) == "" {
				return nil, false, false, fmt.Errorf("invalid step syntax %q", part)
			}
			basePart = strings.TrimSpace(sub[0])
			st, err := strconv.Atoi(strings.TrimSpace(sub[1]))
			if err != nil || st <= 0 {
				return nil, false, false, fmt.Errorf("invalid step value %q", sub[1])
			}
			step = st
			hasStep = true
		}
		if allowLast && strings.Contains(strings.ToUpper(basePart), "L") {
			return nil, false, false, fmt.Errorf("unsupported 'L' expression %q", part)
		}

		var start, end int
		var err error
		if basePart == "*" {
			start, end = lo, hi
		} else if strings.Contains(basePart, "-") {
			bounds := strings.Split(basePart, "-")
			if len(bounds) != 2 || strings.TrimSpace(bounds[0]) == "" || strings.TrimSpace(bounds[1]) == "" {
				return nil, false, false, fmt.Errorf("invalid range %q", basePart)
			}
			start, err = parseCronAtom(bounds[0], lo, hi, names, isDow)
			if err != nil {
				return nil, false, false, err
			}
			end, err = parseCronAtom(bounds[1], lo, hi, names, isDow)
			if err != nil {
				return nil, false, false, err
			}
			if isDow && end == 0 && start > 0 {
				end = 7
			}
			if start > end {
				return nil, false, false, fmt.Errorf("reversed range %q", basePart)
			}
		} else {
			start, err = parseCronAtom(basePart, lo, hi, names, isDow)
			if err != nil {
				return nil, false, false, err
			}
			if hasStep {
				if isDow && start == 7 {
					end = 7
				} else {
					end = hi
				}
			} else {
				end = start
			}
		}

		for v := start; v <= end; v += step {
			if isDow && v == 7 {
				vals[0] = true
			} else {
				vals[v] = true
			}
		}
	}

	if len(vals) == 0 && !hasLast {
		return nil, false, false, fmt.Errorf("cron field %q matched no values", field)
	}
	return vals, hasLast, isWildcard, nil
}

func hasAnyValidCalendarDate(spec *CronSpec) bool {
	for _, year := range []int{2024, 2025} {
		for m := 1; m <= 12; m++ {
			if !spec.Months[m] {
				continue
			}
			last := daysInMonth(year, time.Month(m))
			for d := 1; d <= last; d++ {
				if spec.MatchesDay(year, time.Month(m), d) {
					return true
				}
			}
		}
	}
	return false
}

// ParseCron parses and strictly validates a 5-field cron expression.
func ParseCron(expr string) (*CronSpec, error) {
	if strings.ContainsAny(expr, "\n\r\x00") {
		return nil, errors.New("cron expression must not contain control characters")
	}
	fields := strings.Fields(expr)
	if len(fields) != 5 {
		return nil, fmt.Errorf("cron expression must have 5 fields, got %d", len(fields))
	}
	mins, _, _, err := parseCronField(fields[0], 0, 59, nil, false, false)
	if err != nil {
		return nil, err
	}
	hrs, _, _, err := parseCronField(fields[1], 0, 23, nil, false, false)
	if err != nil {
		return nil, err
	}
	doms, domLast, domWild, err := parseCronField(fields[2], 1, 31, nil, true, false)
	if err != nil {
		return nil, err
	}
	months, _, _, err := parseCronField(fields[3], 1, 12, cronMonthNames, false, false)
	if err != nil {
		return nil, err
	}
	dows, _, dowWild, err := parseCronField(fields[4], 0, 6, cronDowNames, false, true)
	if err != nil {
		return nil, err
	}

	spec := &CronSpec{
		Expr:        strings.Join(fields, " "),
		Minutes:     mins,
		Hours:       hrs,
		DOMs:        doms,
		DOMLast:     domLast,
		DOMWildcard: domWild,
		Months:      months,
		DOWs:        dows,
		DOWWildcard: dowWild,
	}
	if !hasAnyValidCalendarDate(spec) {
		return nil, fmt.Errorf("cron expression %q matches no valid calendar date", expr)
	}
	return spec, nil
}

// NextAfter computes the earliest trigger strictly after `after` in after's location.
func (c *CronSpec) NextAfter(after time.Time) (time.Time, error) {
	loc := after.Location()
	cand := after.Truncate(time.Minute).Add(time.Minute)
	limitYear := cand.Year() + maxCronSearchYears

	for cand.Year() <= limitYear {
		if !c.Months[int(cand.Month())] {
			cand = time.Date(cand.Year(), cand.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.MatchesDay(cand.Year(), cand.Month(), cand.Day()) {
			cand = time.Date(cand.Year(), cand.Month(), cand.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.Hours[cand.Hour()] {
			cand = cand.Add(time.Hour)
			cand = time.Date(cand.Year(), cand.Month(), cand.Day(), cand.Hour(), 0, 0, 0, loc)
			continue
		}
		if !c.Minutes[cand.Minute()] {
			cand = cand.Add(time.Minute)
			continue
		}
		return cand, nil
	}
	return time.Time{}, fmt.Errorf("no trigger found for cron %q within %d years", c.Expr, maxCronSearchYears)
}
