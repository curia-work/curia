package memory

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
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

func normalizePaths(v any, root, realRoot string) any {
	switch x := v.(type) {
	case string:
		s := strings.ReplaceAll(x, realRoot, "<ROOT>")
		return strings.ReplaceAll(s, root, "<ROOT>")
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = normalizePaths(item, root, realRoot)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalizePaths(val, root, realRoot)
		}
		return out
	default:
		return v
	}
}

func toStringSlice(v any) []string {
	raw, _ := v.([]any)
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func TestMemoryEngineGoldenFixtures(t *testing.T) {
	fixtureDir := filepath.Join("..", "..", "contracts", "fixtures", "memory_engine")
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
				case "parse_frontmatter":
					text, _ := tc.Input["text"].(string)
					fm, body := ParseFrontmatter(text)
					actual = toGenericJSON(t, map[string]any{
						"frontmatter": fm,
						"body":        body,
					})

				case "tokenize_bilingual":
					text, _ := tc.Input["text"].(string)
					actual = toGenericJSON(t, TokenizeBilingual(text))

				case "sanitize_slug":
					slug, _ := tc.Input["slug"].(string)
					val, err := SanitizeSlug(slug)
					if err != nil {
						var ve *ValueError
						errType := "Error"
						if errors.As(err, &ve) {
							errType = "ValueError"
						}
						actual = map[string]any{"ok": false, "error_type": errType}
					} else {
						actual = map[string]any{"ok": true, "value": val}
					}

				case "memory_scenario":
					root := t.TempDir()
					realRoot, err := filepath.EvalSymlinks(root)
					if err != nil {
						realRoot = root
					}
					stateDir := filepath.Join(root, "state")
					rawFiles, _ := tc.Input["files"].([]any)
					for _, rf := range rawFiles {
						fspec, _ := rf.(map[string]any)
						rel, _ := fspec["path"].(string)
						content, _ := fspec["content"].(string)
						fp := filepath.Join(stateDir, rel)
						if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(fp, []byte(content), 0o644); err != nil {
							t.Fatal(err)
						}
						mtime := int64(1766397600)
						if mf, ok := fspec["mtime"].(float64); ok {
							mtime = int64(mf)
						}
						ts := time.Unix(mtime, 0)
						_ = os.Chtimes(fp, ts, ts)
					}

					dupThresh := 0.55
					if dt, ok := tc.Input["dup_threshold"].(float64); ok {
						dupThresh = dt
					}
					eng := NewEngine(stateDir, dupThresh)

					rawActions, _ := tc.Input["actions"].([]any)
					outputs := make([]any, 0, len(rawActions))
					for _, ra := range rawActions {
						am, _ := ra.(map[string]any)
						act, _ := am["action"].(string)
						params, _ := am["params"].(map[string]any)
						var res any
						switch act {
						case "search":
							q, _ := params["query"].(string)
							proj, _ := params["project"].(string)
							mtype, _ := params["mem_type"].(string)
							lim := 20
							if lf, ok := params["limit"].(float64); ok {
								lim = int(lf)
							}
							res = toGenericJSON(t, eng.Search(q, proj, mtype, lim))
						case "build_project_brief":
							pdir, _ := params["project_dir"].(string)
							prompt, _ := params["prompt"].(string)
							topK := 5
							if kf, ok := params["top_k"].(float64); ok {
								topK = int(kf)
							}
							res = toGenericJSON(t, eng.BuildProjectBrief(pdir, prompt, topK))
						case "inspect_health":
							res = toGenericJSON(t, eng.InspectHealth())
						case "query_catalog":
							q, _ := params["q"].(string)
							proj, _ := params["project"].(string)
							mtype, _ := params["mem_type"].(string)
							lim := 200
							if lf, ok := params["limit"].(float64); ok {
								lim = int(lf)
							}
							res = toGenericJSON(t, eng.QueryCatalog(q, proj, mtype, lim))
						case "record_memory":
							rec, err := eng.RecordMemory(RecordOptions{
								Slug:    stringifyAny(params["slug"]),
								Title:   stringifyAny(params["title"]),
								Summary: stringifyAny(params["summary"]),
								Body:    stringifyAny(params["body"]),
								MemType: stringifyAny(params["mem_type"]),
								Tags:    toStringSlice(params["tags"]),
								Related: toStringSlice(params["related"]),
								Scope:   normalizeStrList(params["scope"]),
							})
							if err != nil {
								var ve *ValueError
								et := "Error"
								if errors.As(err, &ve) {
									et = "ValueError"
								}
								res = map[string]any{"error_type": et}
							} else {
								if pm, ok := am["pin_mtime"].(float64); ok {
									ts := time.Unix(int64(pm), 0)
									_ = os.Chtimes(rec.Path, ts, ts)
								}
								res = toGenericJSON(t, rec)
							}
						case "rebuild_index":
							dryRun, _ := params["dry_run"].(bool)
							backup := true
							if b, ok := params["backup"].(bool); ok {
								backup = b
							}
							rb, err := eng.RebuildIndex(dryRun, backup)
							if err != nil {
								t.Fatalf("RebuildIndex: %v", err)
							}
							res = toGenericJSON(t, rb)
						case "read_file":
							rel, _ := params["path"].(string)
							b, err := os.ReadFile(filepath.Join(stateDir, rel))
							if err != nil {
								t.Fatalf("read_file %s: %v", rel, err)
							}
							res = string(b)
						default:
							t.Fatalf("unknown memory_scenario action: %s", act)
						}
						outputs = append(outputs, normalizePaths(res, root, realRoot))
					}
					actual = outputs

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
	if totalCases != 7 {
		t.Fatalf("expected 7 golden memory_engine cases, ran %d", totalCases)
	}
}

func BenchmarkMemorySearchAndBrief(b *testing.B) {
	root := b.TempDir()
	eng := NewEngine(root, 0.55)
	for i := 0; i < 30; i++ {
		_, err := eng.RecordMemory(RecordOptions{
			Slug:    "proj_note_" + string(rune('a'+(i%26))) + "_" + strings.Repeat("x", i%3),
			Title:   "Curia Go Architecture Note",
			Summary: "UDS control RPC and bilingual BM25 memory index",
			Body:    "Curia 使用 UDS 控制面与主机级 SSH 多路复用，支持双语 BM25 检索与 1-hop 图扩散。",
			MemType: "project",
			Tags:    []string{"curia", "go", "memory"},
			Scope:   []string{"curia"},
		})
		if err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = eng.Search("UDS 双语 BM25", "curia", "", 10)
	}
}
