package queue

import (
	"encoding/json"
	"errors"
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

func errToGolden(err error, root string) map[string]any {
	var ve *ValueError
	var ke *KeyError
	switch {
	case errors.As(err, &ve):
		return map[string]any{
			"error_type":    "ValueError",
			"error_message": strings.ReplaceAll(ve.Msg, root, "<ROOT>"),
		}
	case errors.As(err, &ke):
		// Python str(KeyError(msg)) wraps msg in single quotes.
		msg := strings.ReplaceAll(ke.Msg, root, "<ROOT>")
		return map[string]any{
			"error_type":    "KeyError",
			"error_message": "'" + msg + "'",
		}
	default:
		return map[string]any{
			"error_type":    "Error",
			"error_message": strings.ReplaceAll(err.Error(), root, "<ROOT>"),
		}
	}
}

func TestQueueStoreGoldenFixtures(t *testing.T) {
	fixtureDir := filepath.Join("..", "..", "contracts", "fixtures", "queue_store")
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
				case "parse_queue_line":
					line, _ := tc.Input["line"].(string)
					sec, _ := tc.Input["section"].(string)
					actual = toGenericJSON(t, ParseQueueLine(line, sec))

				case "parse_notice_line":
					line, _ := tc.Input["line"].(string)
					sec, _ := tc.Input["section"].(string)
					actual = toGenericJSON(t, ParseNoticeLine(line, sec))

				case "repair_queue_lines":
					zh, _ := tc.Input["zh"].(bool)
					rawLines, _ := tc.Input["lines"].([]any)
					lines := make([]string, len(rawLines))
					for i, v := range rawLines {
						lines[i], _ = v.(string)
					}
					outLines, probs := RepairQueueLines(lines, zh)
					actual = toGenericJSON(t, map[string]any{
						"lines":    outLines,
						"problems": probs,
					})

				case "queue_scenario":
					root := t.TempDir()
					if filesMap, ok := tc.Input["files"].(map[string]any); ok {
						for name, content := range filesMap {
							p := filepath.Join(root, name)
							if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
								t.Fatalf("mkdir: %v", err)
							}
							s, _ := content.(string)
							if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
								t.Fatalf("write %s: %v", name, err)
							}
						}
					}
					store := NewStore(root)
					if lang, ok := tc.Input["language"].(string); ok {
						store.LanguageOverride = lang
					}
					if qmax, ok := tc.Input["queue_max_number"].(float64); ok {
						v := int(qmax)
						store.MaxNumberOverride = &v
					}

					rawActions, _ := tc.Input["actions"].([]any)
					results := make([]any, 0, len(rawActions))
					for _, ra := range rawActions {
						am, _ := ra.(map[string]any)
						act, _ := am["action"].(string)
						params, _ := am["params"].(map[string]any)
						switch act {
						case "load_queue":
							snap, err := store.LoadQueue()
							if err != nil {
								results = append(results, errToGolden(err, root))
							} else {
								results = append(results, toGenericJSON(t, snap))
							}
						case "load_notices":
							snap, err := store.LoadNotices()
							if err != nil {
								results = append(results, errToGolden(err, root))
							} else {
								results = append(results, toGenericJSON(t, snap))
							}
						case "add_queue_item":
							text, _ := params["text"].(string)
							worker, _ := params["worker"].(string)
							section, _ := params["section"].(string)
							priority, _ := params["priority"].(string)
							today, _ := params["today"].(string)
							item, err := store.AddQueueItem(text, AddQueueOptions{
								Worker:   worker,
								Section:  section,
								Priority: priority,
								Today:    today,
							})
							if err != nil {
								results = append(results, errToGolden(err, root))
							} else {
								results = append(results, toGenericJSON(t, item))
							}
						case "decide_item":
							numF, _ := params["num"].(float64)
							ans, _ := params["answer"].(string)
							moveTo, _ := params["move_to"].(string)
							today, _ := params["today"].(string)
							item, err := store.DecideItem(int(numF), ans, moveTo, today)
							if err != nil {
								results = append(results, errToGolden(err, root))
							} else {
								results = append(results, toGenericJSON(t, item))
							}
						case "add_notice":
							text, _ := params["text"].(string)
							worker, _ := params["worker"].(string)
							item, err := store.AddNotice(text, worker)
							if err != nil {
								results = append(results, errToGolden(err, root))
							} else {
								results = append(results, toGenericJSON(t, item))
							}
						case "complete_notice":
							numF, _ := params["num"].(float64)
							today, _ := params["today"].(string)
							item, err := store.CompleteNotice(int(numF), today)
							if err != nil {
								results = append(results, errToGolden(err, root))
							} else {
								results = append(results, toGenericJSON(t, item))
							}
						case "read_file":
							name, _ := params["name"].(string)
							b, err := os.ReadFile(filepath.Join(root, name))
							if err != nil {
								results = append(results, errToGolden(err, root))
							} else {
								results = append(results, string(b))
							}
						default:
							t.Fatalf("unknown golden action: %s", act)
						}
					}
					actual = results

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
	if totalCases != 9 {
		t.Fatalf("expected 9 golden queue_store cases, ran %d", totalCases)
	}
}
