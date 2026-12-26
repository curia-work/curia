package tui

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

type goldenFile struct {
	SchemaVersion string       `json:"schema_version"`
	Module        string       `json:"module"`
	Suite         string       `json:"suite"`
	Cases         []goldenCase `json:"cases"`
}

type goldenCase struct {
	ID       string         `json:"id"`
	Op       string         `json:"op"`
	Input    map[string]any `json:"input"`
	Expected any            `json:"expected"`
}

func toGenericJSON(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	return out
}

func stringSlice(v any) []string {
	raw, _ := v.([]any)
	out := make([]string, len(raw))
	for i, item := range raw {
		out[i], _ = item.(string)
	}
	return out
}

func TestTuiProjectorGoldenFixtures(t *testing.T) {
	fixtureDir := filepath.Join("..", "..", "contracts", "fixtures", "tui_projector")
	entries, err := os.ReadDir(fixtureDir)
	if err != nil {
		t.Fatalf("read fixture dir %s: %v", fixtureDir, err)
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			files = append(files, filepath.Join(fixtureDir, e.Name()))
		}
	}
	sort.Strings(files)
	if len(files) == 0 {
		t.Fatalf("no golden fixtures found in %s", fixtureDir)
	}

	proj := NewProjector()
	totalCases := 0
	for _, fpath := range files {
		raw, err := os.ReadFile(fpath)
		if err != nil {
			t.Fatalf("read %s: %v", fpath, err)
		}
		var gf goldenFile
		if err := json.Unmarshal(raw, &gf); err != nil {
			t.Fatalf("unmarshal %s: %v", fpath, err)
		}
		for _, tc := range gf.Cases {
			totalCases++
			tc := tc
			t.Run(gf.Suite+"/"+tc.ID, func(t *testing.T) {
				var actual any
				switch tc.Op {
				case "project":
					screen, _ := tc.Input["screen"].(string)
					engine, _ := tc.Input["engine"].(string)
					if engine == "" {
						engine = "claude"
					}
					actual = toGenericJSON(t, proj.Project(screen, engine))

				case "dim_runs":
					line, _ := tc.Input["line"].(string)
					runs := DimRuns(line)
					pairs := make([][]any, len(runs))
					for i, r := range runs {
						pairs[i] = []any{r.Text, r.IsDim}
					}
					actual = toGenericJSON(t, pairs)

				case "extract_pane_tokens":
					counts, label := ExtractPaneTokens(
						stringSlice(tc.Input["active_lines"]),
						stringSlice(tc.Input["footer_lines"]),
					)
					actual = toGenericJSON(t, map[string]any{
						"counts": counts,
						"label":  label,
					})

				case "analyze_stall_screen":
					screen, _ := tc.Input["screen"].(string)
					actual = toGenericJSON(t, AnalyzeStallScreen(screen))

				case "extract_clean_body_blocks":
					screen, _ := tc.Input["screen"].(string)
					engine, _ := tc.Input["engine"].(string)
					if engine == "" {
						engine = "claude"
					}
					actual = toGenericJSON(t, ExtractCleanBodyBlocks(screen, engine))

				case "classify_workspace_trust":
					screen, _ := tc.Input["screen"].(string)
					engine, _ := tc.Input["engine"].(string)
					if engine == "" {
						engine = "agy"
					}
					st := proj.Project(screen, engine)
					if st.PromptDialog == nil {
						actual = nil
					} else {
						sessName, _ := tc.Input["session_name"].(string)
						regDir, _ := tc.Input["registered_dir"].(string)
						stateHome, _ := tc.Input["state_home"].(string)
						rawStatus, _ := tc.Input["raw_status"].(string)
						isSec, _ := tc.Input["is_secretary"].(bool)
						simTrust, _ := tc.Input["simulated_trust_scenario"].(bool)
						classified := ClassifyWorkspaceTrustDialog(st.PromptDialog, TrustClassifyOptions{
							SessionName:            sessName,
							RegisteredDir:          regDir,
							StateHome:              stateHome,
							RawStatus:              rawStatus,
							IsSecretary:            isSec,
							SimulatedTrustScenario: simTrust,
						})
						actual = toGenericJSON(t, classified)
					}

				default:
					t.Fatalf("unknown golden op: %s", tc.Op)
				}

				if !reflect.DeepEqual(actual, tc.Expected) {
					expB, _ := json.MarshalIndent(tc.Expected, "", "  ")
					actB, _ := json.MarshalIndent(actual, "", "  ")
					t.Fatalf("golden mismatch for %s:\n--- expected ---\n%s\n--- actual ---\n%s", tc.ID, expB, actB)
				}
			})
		}
	}
	if totalCases != 28 {
		t.Fatalf("expected 28 golden tui_projector cases, ran %d", totalCases)
	}
}

func BenchmarkProjectAgyThinking(b *testing.B) {
	screen := "● Read(src/app.py)\n└ 180 lines\n⣯  Generating...\n└ Tip: You can switch conversations with /resume.\n────────────────────────────────────────\n> \x1b[90mAuto mode: edits & safe commands auto-approved (shift+tab to cycle)\x1b[0m\n────────────────────────────────────────\nauto · Gemini 4 Neon (Medium) │ ctx 6% │ ⛁ 85%\n5h ▰▰▰▰▰▰▱▱ 71% ⟳3h19m │ 7d ▰▰▰▰▰▱▱▱ 58% ⟳6d12h │ ↑121.6k ↓18.4k ⛁677.3k │ $0.71\n"
	proj := NewProjector()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = proj.Project(screen, "agy")
	}
}

func BenchmarkProjectCJKQuestionDialog(b *testing.B) {
	screen := "Question\n────────────────────────────────────────────────────────────\nQuestion 1/1: #119 定时任务自然语言解析：是否接入轻量模型兜底？\n\n> 1. (Recommended) 轻量模型兜底 + 底层补齐 cron\n循环（中英文复杂口语、工作日、每周一三五、每月底全覆盖）\n  2. 只做轻量模型兜底\n继续保持现有固定周期调度格式\n  3. （推荐）仅本地规则\n  4. Write-in...\n\n  ↑/↓ Navigate · enter Select · esc Skip · ctrl+r Review\nauto · Gemini 4 Neon (High) │ ctx 34%\n5h ▰▰▰▰▰▰▱▱ 71% ⟳3h19m │ 7d ▰▰▰▰▰▱▱▱ 58% ⟳6d12h\n"
	proj := NewProjector()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = proj.Project(screen, "agy")
	}
}
