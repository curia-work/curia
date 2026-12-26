package tui

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/curia-work/curia/internal/util"
)

// DimRun represents a contiguous text span and its dim/ghost attribute.
type DimRun struct {
	Text  string
	IsDim bool
}

var (
	sgrRe         = regexp.MustCompile("\x1b\\[([0-9;:]*)m")
	otherEscapeRe = regexp.MustCompile("\x1b(?:\\[[0-9;:?]*[ -/]*[@-~]|\\][^\x07\x1b]*(?:\x07|\x1b\\\\)|[()][0-9A-Za-z]|[=>78])")
)

// DimRuns splits a captured line with SGR escapes into (text, isDim) runs and drops other escapes.
func DimRuns(line string) []DimRun {
	matches := sgrRe.FindAllStringSubmatchIndex(line, -1)
	runs := make([]DimRun, 0, len(matches)+1)
	dim := false
	pos := 0
	for _, m := range matches {
		runs = append(runs, DimRun{Text: line[pos:m[0]], IsDim: dim})
		rawParams := line[m[2]:m[3]]
		if rawParams == "" {
			rawParams = "0"
		}
		params := strings.Split(rawParams, ";")
		for i := 0; i < len(params); i++ {
			p := params[i]
			switch p {
			case "38", "48", "58":
				if i+1 < len(params) {
					if params[i+1] == "5" {
						i += 2
					} else if params[i+1] == "2" {
						i += 4
					}
				}
			case "", "0", "22":
				dim = false
			case "2":
				dim = true
			}
		}
		pos = m[1]
	}
	runs = append(runs, DimRun{Text: line[pos:], IsDim: dim})

	out := make([]DimRun, 0, len(runs))
	for _, r := range runs {
		cleaned := otherEscapeRe.ReplaceAllString(r.Text, "")
		if cleaned != "" {
			out = append(out, DimRun{Text: cleaned, IsDim: r.IsDim})
		}
	}
	return out
}

func isGrayRGB(r, g, b int) bool {
	if r < 0 || r > 255 || g < 0 || g > 255 || b < 0 || b > 255 {
		return false
	}
	mx := r
	if g > mx {
		mx = g
	}
	if b > mx {
		mx = b
	}
	mn := r
	if g < mn {
		mn = g
	}
	if b < mn {
		mn = b
	}
	if mx-mn > 24 {
		return false
	}
	lum := float64(r+g+b) / 3.0
	return lum >= 45.0 && lum <= 185.0
}

var cubeLevels = [6]int{0, 95, 135, 175, 215, 255}

func isGray256(idx int) bool {
	if idx == 8 {
		return true
	}
	if idx < 16 || idx > 255 {
		return false
	}
	if idx >= 232 {
		v := 8 + (idx-232)*10
		return isGrayRGB(v, v, v)
	}
	c := idx - 16
	return isGrayRGB(cubeLevels[c/36], cubeLevels[(c/6)%6], cubeLevels[c%6])
}

// evalColonFGGray evaluates ITU T.416 colon-separated `38:...` extended foreground color.
// Returns (isGray, ok).
func evalColonFGGray(token string) (bool, bool) {
	parts := strings.Split(token, ":")
	if len(parts) < 3 || parts[0] != "38" {
		return false, false
	}
	switch parts[1] {
	case "5":
		v, err := strconv.Atoi(parts[2])
		if err != nil {
			return false, true
		}
		return isGray256(v), true
	case "2":
		var rgb []string
		if len(parts) >= 6 {
			rgb = parts[3:6]
		} else if len(parts) >= 5 {
			rgb = parts[2:5]
		}
		if len(rgb) == 3 {
			r, err1 := strconv.Atoi(rgb[0])
			g, err2 := strconv.Atoi(rgb[1])
			b, err3 := strconv.Atoi(rgb[2])
			if err1 != nil || err2 != nil || err3 != nil {
				return false, true
			}
			return isGrayRGB(r, g, b), true
		}
	}
	return false, true
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// promptGhostRuns is like DimRuns, also treating muted gray foregrounds as ghost/placeholder styling.
func promptGhostRuns(line string) []DimRun {
	matches := sgrRe.FindAllStringSubmatchIndex(line, -1)
	runs := make([]DimRun, 0, len(matches)+1)
	dim := false
	gray := false
	pos := 0
	for _, m := range matches {
		runs = append(runs, DimRun{Text: line[pos:m[0]], IsDim: dim || gray})
		rawParams := line[m[2]:m[3]]
		if rawParams == "" {
			rawParams = "0"
		}
		params := strings.Split(rawParams, ";")
		for i := 0; i < len(params); i++ {
			p := params[i]
			switch {
			case p == "38":
				if i+2 < len(params) && params[i+1] == "5" {
					if v, err := strconv.Atoi(params[i+2]); err == nil {
						gray = isGray256(v)
					} else {
						gray = false
					}
					i += 2
				} else if i+4 < len(params) && params[i+1] == "2" {
					r, err1 := strconv.Atoi(params[i+2])
					g, err2 := strconv.Atoi(params[i+3])
					b, err3 := strconv.Atoi(params[i+4])
					if err1 == nil && err2 == nil && err3 == nil {
						gray = isGrayRGB(r, g, b)
					} else {
						gray = false
					}
					i += 4
				} else {
					gray = false
				}
			case strings.HasPrefix(p, "38:"):
				if res, ok := evalColonFGGray(p); ok {
					gray = res
				}
			case p == "48" || p == "58":
				if i+1 < len(params) {
					if params[i+1] == "5" {
						i += 2
					} else if params[i+1] == "2" {
						i += 4
					}
				}
			case strings.HasPrefix(p, "48:") || strings.HasPrefix(p, "58:"):
				// background / underline color
			case p == "" || p == "0":
				dim = false
				gray = false
			case p == "22":
				dim = false
			case p == "2":
				dim = true
			case p == "90":
				gray = true
			case p == "39":
				gray = false
			case isAllDigits(p):
				v, _ := strconv.Atoi(p)
				if (v >= 30 && v <= 37) || (v >= 91 && v <= 97) {
					gray = false
				}
			}
		}
		pos = m[1]
	}
	runs = append(runs, DimRun{Text: line[pos:], IsDim: dim || gray})

	out := make([]DimRun, 0, len(runs))
	for _, r := range runs {
		cleaned := otherEscapeRe.ReplaceAllString(r.Text, "")
		if cleaned != "" {
			out = append(out, DimRun{Text: cleaned, IsDim: r.IsDim})
		}
	}
	return out
}

// StripANSI removes all SGR and terminal control escape sequences from text.
func StripANSI(text string) string {
	return util.StripANSI(text)
}
