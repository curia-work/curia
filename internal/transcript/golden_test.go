package transcript

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"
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

func pbVarint(v uint64) []byte {
	var out []byte
	for {
		b := byte(v & 0x7f)
		v >>= 7
		if v != 0 {
			out = append(out, b|0x80)
		} else {
			out = append(out, b)
			break
		}
	}
	return out
}

func pbFieldVarint(fn, v uint64) []byte {
	return append(pbVarint((fn<<3)|0), pbVarint(v)...)
}

func pbFieldBytes(fn uint64, data []byte) []byte {
	out := append(pbVarint((fn<<3)|2), pbVarint(uint64(len(data)))...)
	return append(out, data...)
}

func encodeAgyStepMetadata(step map[string]any) []byte {
	tsSec := uint64(step["ts_sec"].(float64))
	tsBlob := pbFieldVarint(1, tsSec)
	var usageParts []byte
	if eid, ok := step["enum_id"].(float64); ok {
		usageParts = append(usageParts, pbFieldVarint(1, uint64(eid))...)
	}
	if inp, ok := step["input"].(float64); ok && inp != 0 {
		usageParts = append(usageParts, pbFieldVarint(2, uint64(inp))...)
	}
	if out, ok := step["output"].(float64); ok && out != 0 {
		usageParts = append(usageParts, pbFieldVarint(3, uint64(out))...)
	}
	if cr, ok := step["cache_read"].(float64); ok && cr != 0 {
		usageParts = append(usageParts, pbFieldVarint(5, uint64(cr))...)
	}
	if rid, ok := step["resp_id"].(string); ok && rid != "" {
		usageParts = append(usageParts, pbFieldBytes(7, []byte(rid))...)
	}
	return append(pbFieldBytes(1, tsBlob), pbFieldBytes(9, usageParts)...)
}

func encodeAgyGenMetadata(enumID uint64, name string) []byte {
	usageBlob := pbFieldVarint(1, enumID)
	f1 := append(pbFieldBytes(4, usageBlob), pbFieldBytes(19, []byte(name))...)
	return pbFieldBytes(1, f1)
}

func TestTranscriptStreamerGoldenFixtures(t *testing.T) {
	fixtureDir := filepath.Join("..", "..", "contracts", "fixtures", "transcript_streamer")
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
				case "split_markdown_blocks":
					text, _ := tc.Input["text"].(string)
					initHead, _ := tc.Input["initial_heading"].(string)
					startIdx := 0
					if sf, ok := tc.Input["start_index"].(float64); ok {
						startIdx = int(sf)
					}
					blocks, heading := SplitMarkdownBlocks(text, initHead, startIdx)
					actual = toGenericJSON(t, map[string]any{
						"blocks":        blocks,
						"final_heading": heading,
					})

				case "format_agy_model_display":
					rawM, _ := tc.Input["raw_model"].(string)
					hint, _ := tc.Input["display_hint"].(string)
					actual = FormatAgyModelDisplay(rawM, hint)

				case "stream_steps":
					root := t.TempDir()
					realRoot, err := filepath.EvalSymlinks(root)
					if err != nil {
						realRoot = root
					}
					streamer := NewStreamer(StreamerOptions{
						StateDir:  filepath.Join(root, "state"),
						AgyDir:    filepath.Join(root, "agy"),
						ClaudeDir: filepath.Join(root, "claude"),
						CodexDir:  filepath.Join(root, "codex"),
					})
					source, _ := tc.Input["source"].(string)
					ident, hasIdent := tc.Input["identifier"].(string)
					relPath, _ := tc.Input["relative_path"].(string)

					rawSteps, _ := tc.Input["steps"].([]any)
					outputs := make([]any, 0)
					for _, rs := range rawSteps {
						sm, _ := rs.(map[string]any)
						act, _ := sm["action"].(string)
						switch act {
						case "write_files", "append_files":
							filesMap, _ := sm["files"].(map[string]any)
							for frel, contentRaw := range filesMap {
								content, _ := contentRaw.(string)
								fp := filepath.Join(root, frel)
								if err := os.MkdirAll(filepath.Dir(fp), 0o755); err != nil {
									t.Fatalf("mkdir: %v", err)
								}
								if act == "write_files" {
									if err := os.WriteFile(fp, []byte(content), 0o644); err != nil {
										t.Fatalf("write %s: %v", frel, err)
									}
								} else {
									f, err := os.OpenFile(fp, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
									if err != nil {
										t.Fatalf("open append %s: %v", frel, err)
									}
									_, err = f.WriteString(content)
									_ = f.Close()
									if err != nil {
										t.Fatalf("append %s: %v", frel, err)
									}
								}
							}
						case "reset":
							streamer.Reset("", "")
						case "read_turns":
							target := filepath.Join(root, relPath)
							if hasIdent {
								target = ident
							}
							var opts ReadTurnsOptions
							if params, ok := sm["params"].(map[string]any); ok {
								if lim, ok := params["limit"].(float64); ok {
									opts.Limit = int(lim)
								}
								if so, ok := params["since_offset"].(float64); ok {
									v := int64(so)
									opts.SinceOffset = &v
								}
								if stid, ok := params["since_turn_id"].(string); ok {
									opts.SinceTurnID = stid
								}
								if inc, ok := params["include_system"].(bool); ok {
									opts.IncludeSystem = &inc
								}
							}
							res, err := streamer.ReadTurns(source, target, opts)
							if err != nil {
								t.Fatalf("ReadTurns: %v", err)
							}
							outputs = append(outputs, normalizePaths(toGenericJSON(t, res), root, realRoot))
						case "read_delta_turns":
							target := filepath.Join(root, relPath)
							if hasIdent {
								target = ident
							}
							includeSys := true
							if params, ok := sm["params"].(map[string]any); ok {
								if inc, ok := params["include_system"].(bool); ok {
									includeSys = inc
								}
							}
							res, err := streamer.ReadDeltaTurns(source, target, includeSys)
							if err != nil {
								t.Fatalf("ReadDeltaTurns: %v", err)
							}
							outputs = append(outputs, normalizePaths(toGenericJSON(t, res), root, realRoot))
						default:
							t.Fatalf("unknown stream_steps action: %s", act)
						}
					}
					actual = outputs

				case "agy_sqlite_db_steps":
					root := t.TempDir()
					sid, _ := tc.Input["session_id"].(string)
					dbPath := filepath.Join(root, "agy", "conversations", sid+".db")
					if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
						t.Fatal(err)
					}
					db, err := sql.Open("sqlite", dbPath)
					if err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec("CREATE TABLE gen_metadata (data BLOB)"); err != nil {
						t.Fatal(err)
					}
					if _, err := db.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY, metadata BLOB)"); err != nil {
						t.Fatal(err)
					}
					rawModels, _ := tc.Input["models"].([]any)
					for _, rm := range rawModels {
						mm, _ := rm.(map[string]any)
						eid := uint64(mm["enum_id"].(float64))
						name, _ := mm["name"].(string)
						if _, err := db.Exec("INSERT INTO gen_metadata (data) VALUES (?)", encodeAgyGenMetadata(eid, name)); err != nil {
							t.Fatal(err)
						}
					}
					_ = db.Close()

					streamer := NewStreamer(StreamerOptions{AgyDir: filepath.Join(root, "agy")})
					rawBatches, _ := tc.Input["batches"].([]any)
					results := make([]any, 0, len(rawBatches))
					for batchIdx, rb := range rawBatches {
						rows, _ := rb.([]any)
						db, err := sql.Open("sqlite", dbPath)
						if err != nil {
							t.Fatal(err)
						}
						for _, rr := range rows {
							row, _ := rr.(map[string]any)
							idx := int(row["idx"].(float64))
							if _, err := db.Exec("INSERT INTO steps (idx, metadata) VALUES (?, ?)", idx, encodeAgyStepMetadata(row)); err != nil {
								t.Fatal(err)
							}
						}
						_ = db.Close()

						ts := time.Unix(int64(1766397600+batchIdx*10), 0)
						_ = os.Chtimes(dbPath, ts, ts)

						rec := streamer.ReadAgyDB(dbPath)
						if rec == nil {
							t.Fatalf("ReadAgyDB returned nil for batch %d", batchIdx)
						}
						modelSet := make(map[string]bool)
						for k := range rec.Buckets {
							parts := strings.Split(k, "|")
							if len(parts) > 1 {
								modelSet[parts[1]] = true
							}
						}
						modelsSeen := make([]string, 0, len(modelSet))
						for m := range modelSet {
							modelsSeen = append(modelsSeen, m)
						}
						sort.Strings(modelsSeen)
						results = append(results, toGenericJSON(t, map[string]any{
							"totals":        rec.Totals,
							"latest_ctx":    rec.LatestCtx,
							"latest_model":  rec.LatestModel,
							"has_usage":     rec.HasUsage,
							"bucket_models": modelsSeen,
						}))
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
	if totalCases != 7 {
		t.Fatalf("expected 7 golden transcript_streamer cases, ran %d", totalCases)
	}
}

func BenchmarkSplitMarkdownBlocks(b *testing.B) {
	sample := "# Architecture Overview\n\nLine 1 preserved.\nLine 2 preserved.\n\n```python\n# Not a heading\ndef f():\n    return 1\n```\n\n## Contracts\n\n~~~bash\necho ok\n~~~\n\nParagraph with **bold** and `code`.\n"
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = SplitMarkdownBlocks(sample, "", 0)
	}
}

func BenchmarkReadTurnsClaudeJSONL(b *testing.B) {
	root := b.TempDir()
	path := filepath.Join(root, "claude", "projects", "demo", "bench.jsonl")
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	var sb strings.Builder
	for i := 0; i < 50; i++ {
		sb.WriteString(`{"type":"user","uuid":"u-1","timestamp":"2026-12-22T11:00:00Z","message":{"role":"user","content":"Run unit tests and check diff."}}` + "\n")
		sb.WriteString(`{"type":"assistant","uuid":"a-1","timestamp":"2026-12-22T11:00:02Z","message":{"role":"assistant","model":"claude-opus-4-7","usage":{"input_tokens":1000,"cache_creation_input_tokens":2000,"cache_read_input_tokens":17000,"output_tokens":350},"content":[{"type":"thinking","thinking":"Checking status."},{"type":"tool_use","id":"tu-1","name":"Read","input":{"file_path":"/repo/core/daemon.py"}},{"type":"text","text":"All checks passed."}]}}` + "\n")
	}
	_ = os.WriteFile(path, []byte(sb.String()), 0o644)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		st := NewStreamer(StreamerOptions{ClaudeDir: filepath.Join(root, "claude")})
		_, _ = st.ReadTurns("claude", path, ReadTurnsOptions{})
	}
}
