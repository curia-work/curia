package secretary

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/util"
)

const (
	AgySilentFile    = "agy-silent-turn.json"
	AgySilentTTL     = 120 * time.Second
	eventTurnFile    = "events-turn.json"
	eventTurnUMBFile = "events-turn-umb.json"
)

// SilentMarker represents the one-shot marker consumed by `agy-secretary-post-invocation`.
type SilentMarker struct {
	Mode          string  `json:"mode"`
	Conv          string  `json:"conv"`
	At            float64 `json:"at"`
	FromStop      bool    `json:"from_stop"`
	ClaimedIDs    []int   `json:"claimed_ids"`
	UMBClaimedIDs []int64 `json:"umb_claimed_ids,omitempty"`
}

// SilentOptions configures MarkSilentFromEnv.
type SilentOptions struct {
	Home   string
	Getenv func(string) string
	Now    func() time.Time
}

// MarkSilentFromEnv implements `curia silent`: guards against non-secretary, worker,
// and subagent invocations, then writes `agy-silent-turn.json` atomically.
// Returns true if the marker was armed, false if safely ignored by guardrails.
func MarkSilentFromEnv(opts SilentOptions) (bool, error) {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if strings.TrimSpace(getenv("CURIA_SECRETARY")) == "" || strings.TrimSpace(getenv("CURIA_WORKER")) != "" {
		return false, nil
	}
	home := opts.Home
	if home == "" {
		home = config.DefaultHome()
	}
	conv := strings.TrimSpace(getenv("ANTIGRAVITY_CONVERSATION_ID"))
	if conv == "" {
		conv = readAgySecretaryConvID(home)
	}
	rootConv := strings.TrimSpace(getenv("ANTIGRAVITY_ROOT_CONVERSATION_ID"))
	if conv != "" && rootConv != "" && conv != rootConv {
		return false, nil
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	claimed := readTurnClaimedIDs(home, conv)
	umbClaimed := readTurnClaimedUMBIDs(home, conv)
	return true, MarkSilent(home, SilentMarker{
		Mode:          "explicit",
		Conv:          conv,
		At:            float64(nowFn().UnixNano()) / 1e9,
		FromStop:      false,
		ClaimedIDs:    claimed,
		UMBClaimedIDs: umbClaimed,
	})
}

// MarkSilent atomically writes `<home>/agy-silent-turn.json`.
func MarkSilent(home string, m SilentMarker) error {
	if m.Mode == "" {
		m.Mode = "explicit"
	}
	if m.At == 0 {
		m.At = float64(time.Now().UnixNano()) / 1e9
	}
	if m.ClaimedIDs == nil {
		m.ClaimedIDs = []int{}
	} else {
		m.ClaimedIDs = dedupSortedInts(m.ClaimedIDs)
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return util.AtomicWriteFile(filepath.Join(home, AgySilentFile), b, 0o600, 0o700)
}

// ClearSilent removes `<home>/agy-silent-turn.json`.
func ClearSilent(home string) {
	_ = os.Remove(filepath.Join(home, AgySilentFile))
}

// ReadSilent reads and validates `<home>/agy-silent-turn.json` against TTL and convID.
func ReadSilent(home, conv string, now time.Time) *SilentMarker {
	p := filepath.Join(home, AgySilentFile)
	raw, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var m SilentMarker
	if err := json.Unmarshal(raw, &m); err != nil {
		ClearSilent(home)
		return nil
	}
	if now.IsZero() {
		now = time.Now()
	}
	nowF := float64(now.UnixNano()) / 1e9
	if m.At <= 0 || nowF-m.At > AgySilentTTL.Seconds() || m.At > nowF+30.0 {
		ClearSilent(home)
		return nil
	}
	if conv != "" && m.Conv != conv {
		return nil
	}
	return &m
}

func readAgySecretaryConvID(home string) string {
	for _, fname := range []string{"agy-secretary-state.json", "secretary-agy.json"} {
		b, err := os.ReadFile(filepath.Join(home, fname))
		if err != nil {
			continue
		}
		var m map[string]any
		if json.Unmarshal(b, &m) == nil {
			if sid, ok := m["session_id"].(string); ok && strings.TrimSpace(sid) != "" {
				return strings.TrimSpace(sid)
			}
		}
	}
	if b, err := os.ReadFile(filepath.Join(home, "secretary.session")); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s
		}
	}
	return ""
}

func readTurnClaimedIDs(home, conv string) []int {
	b, err := os.ReadFile(filepath.Join(home, eventTurnFile))
	if err != nil {
		return []int{}
	}
	var raw map[string][]int
	if json.Unmarshal(b, &raw) != nil || raw == nil {
		return []int{}
	}
	return dedupSortedInts(raw[conv])
}

func readTurnClaimedUMBIDs(home, conv string) []int64 {
	b, err := os.ReadFile(filepath.Join(home, eventTurnUMBFile))
	if err != nil {
		return nil
	}
	var raw struct {
		Claimed map[string][]int64 `json:"claimed"`
	}
	if json.Unmarshal(b, &raw) != nil || len(raw.Claimed[conv]) == 0 {
		return nil
	}
	cp := append([]int64(nil), raw.Claimed[conv]...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	out := cp[:0]
	for i, v := range cp {
		if i == 0 || v != cp[i-1] {
			out = append(out, v)
		}
	}
	return out
}

func dedupSortedInts(in []int) []int {
	if len(in) == 0 {
		return []int{}
	}
	cp := append([]int(nil), in...)
	sort.Ints(cp)
	out := cp[:0]
	for i, v := range cp {
		if i == 0 || v != cp[i-1] {
			out = append(out, v)
		}
	}
	return out
}
