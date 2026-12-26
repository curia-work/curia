package e2e

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/simagent"
)

// TestSuite5MultiWorkerDelegateAndBudget verifies:
// - Parallel multi-worker spawning across Claude, Codex, and Agy + `curia status` aggregation
// - `curia delegate` scope guard refusal, `--ack` override, and `curia wait` blocking delivery
// - `curia budget` 85% soft warning & 100% hard freeze gate + concurrent `budget.lock` safety
// - Spawn refusal while frozen, `--add` unfreeze, and `curia cost` spend aggregation
func TestSuite5MultiWorkerDelegateAndBudget(t *testing.T) {
	t.Parallel()
	requireTmux(t)
	env := NewTestEnv(t)
	env.EnableAgyAuth()
	env.EnableCodexAuth()

	nonInter := false
	type workerSpec struct {
		name  string
		agent string
		model string
		sid   string
	}
	specs := []workerSpec{
		{name: "w-cc", agent: "claude", model: "claude-opus-4-7", sid: "multi-cc-001"},
		{name: "w-cdx", agent: "codex", model: "gpt-5.4", sid: "multi-cdx-001"},
		{name: "w-agy", agent: "agy", model: "gemini-4-neon-high", sid: "multi-agy-001"},
	}

	for _, sp := range specs {
		env.WriteScenarioFile(sp.name, simagent.ScenarioScript{
			Name:           "suite5-" + sp.name,
			SessionID:      sp.sid,
			NonInteractive: &nonInter,
			Steps: []simagent.ScenarioStep{
				{Action: "user_message", Text: "Parallel task for " + sp.name},
				{
					Action:          "assistant_markdown",
					Text:            "Completed parallel batch for " + sp.name,
					InputTokens:     4000,
					OutputTokens:    1000,
					CacheReadTokens: 2000,
				},
				{Action: "report", ReportType: "PROGRESS", DID: "parallel step done for " + sp.name, Next: "awaiting more work"},
				{Action: "render_idle"},
			},
		})
	}

	// 1. Spawn 3 workers in parallel goroutines!
	var spawnWG sync.WaitGroup
	spawnErrs := make([]string, len(specs))
	for i, sp := range specs {
		spawnWG.Add(1)
		go func(idx int, s workerSpec) {
			defer spawnWG.Done()
			out, stderr, code := env.RunCuria("Parallel task for "+s.name, nil,
				"spawn", s.name, "--agent", s.agent, "--model", s.model, "--dir", env.WorkDir, "--no-wait",
			)
			if code != 0 {
				spawnErrs[idx] = s.name + ": code=" + string(intToBytes(code)) + " out=" + out + " err=" + stderr
			}
		}(i, sp)
	}
	spawnWG.Wait()
	for _, emsg := range spawnErrs {
		if emsg != "" {
			t.Fatalf("parallel spawn failed: %s", emsg)
		}
	}

	env.WaitUntil(10*time.Second, "all 3 parallel workers record session & PROGRESS", func() bool {
		reg := env.ReadRegistry()
		for _, sp := range specs {
			w := reg.Workers[sp.name]
			if w == nil || w.String("session") != sp.sid || w.String("status") != "PROGRESS" {
				return false
			}
		}
		return true
	})

	// 2. Verify `curia status --json` & `curia status --active` aggregate all 3 workers.
	statusJSON := env.RunCuriaExpectOK("", nil, "status", "--json")
	for _, sp := range specs {
		if !strings.Contains(statusJSON, sp.name) {
			t.Fatalf("curia status --json missing %s:\n%s", sp.name, statusJSON)
		}
	}
	statusText := env.RunCuriaExpectOK("", nil, "status", "--active")
	for _, sp := range specs {
		if !strings.Contains(statusText, sp.name) {
			t.Fatalf("curia status --active missing %s:\n%s", sp.name, statusText)
		}
	}

	// 3. `curia delegate` scope guard refusal + `curia wait` refuses cleanly.
	_, delRefErr, delRefCode := env.RunCuria("git push origin main and deploy prod", nil,
		"delegate", "w-cc", "--name", "del-refused", "--agent", "cursor", "--no-wait",
	)
	if delRefCode == 0 || !strings.Contains(delRefErr, "NOT DELEGATED") {
		t.Fatalf("expected delegate scope guard refusal, code=%d err=%q", delRefCode, delRefErr)
	}
	_, waitRefErr, waitRefCode := env.RunCuria("", nil, "wait", "del-refused", "--timeout", "2")
	if waitRefCode == 0 || !strings.Contains(waitRefErr, "refused") {
		t.Fatalf("expected wait on refused delegation to fail immediately, code=%d err=%q", waitRefCode, waitRefErr)
	}

	// 4. Valid `curia delegate` with `--ack` + blocking `curia wait`!
	env.WriteScenarioFile("del-ok", simagent.ScenarioScript{
		Name:           "suite5-delegated-cursor",
		SessionID:      "del-ok-sid-001",
		NonInteractive: &nonInter,
		Steps: []simagent.ScenarioStep{
			{Action: "user_message", Text: "Count tokens in deploy.log"},
			{Action: "sleep", DurationMs: 120},
			{Action: "assistant_markdown", Text: "Counted 42 tokens in deploy.log"},
			{Action: "report", ReportType: "DONE", DID: "counted 42 tokens in deploy.log", Result: "42 tokens"},
			{Action: "render_idle"},
		},
	})
	delOut := env.RunCuriaExpectOK("Count tokens in deploy.log", nil,
		"delegate", "w-cc", "--name", "del-ok", "--agent", "cursor",
		"--ack", "read-only token count on local log", "--no-wait",
	)
	if !strings.Contains(delOut, "del-ok") {
		t.Fatalf("unexpected delegate output: %q", delOut)
	}
	waitOut := env.RunCuriaExpectOK("", nil, "wait", "del-ok", "--timeout", "10")
	if !strings.Contains(waitOut, "counted 42 tokens") || !strings.Contains(waitOut, "TYPE: DONE") {
		t.Fatalf("expected delegated DONE report from `curia wait`, got:\n%s", waitOut)
	}

	// 5. `curia budget` 85% soft warning & 100% hard freeze gate + concurrent `budget.lock` safety!
	// Pricing for `claude-opus-4-7` is $5/1M input, $25/1M output.
	// Start budget window at $1.00 USD (`--until +1h --usd 1.00`).
	budSetOut := env.RunCuriaExpectOK("", nil, "budget", "--until", "+1h", "--usd", "1.00")
	if !strings.Contains(budSetOut, "$1.0") && !strings.Contains(budSetOut, "1.0") {
		t.Fatalf("unexpected budget set output: %q", budSetOut)
	}

	// Append Claude transcript usage for `w-cc` right after budget start:
	// 36,000 output tokens at $25/1M = $0.90 (90% of $1.00 -> >= 85% soft threshold, < 100% hard cap!).
	time.Sleep(50 * time.Millisecond)
	ccTransPath := filepath.Join(env.ClaudeDir, "projects", simagent.SlugifyPath(env.WorkDir), "multi-cc-001.jsonl")
	appendClaudeUsage := func(msgID string, outTokens int) {
		t.Helper()
		rec := map[string]any{
			"type":      "assistant",
			"uuid":      msgID,
			"timestamp": time.Now().UTC().Format(time.RFC3339),
			"message": map[string]any{
				"id":      msgID,
				"model":   "claude-opus-4-7",
				"content": []map[string]any{{"type": "text", "text": "budget step " + msgID}},
				"usage": map[string]any{
					"input_tokens":  0,
					"output_tokens": outTokens,
				},
			},
		}
		b, _ := json.Marshal(rec)
		f, err := os.OpenFile(ccTransPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			t.Fatalf("open claude transcript %s: %v", ccTransPath, err)
		}
		_, _ = f.Write(append(b, '\n'))
		_ = f.Close()
	}
	appendClaudeUsage("msg-soft-85", 36000)

	// 5a. 85% soft warning gate: `worker-budget` returns `additionalContext` wrap-up notice (NOT deny)!
	bashHookIn := `{"tool_name":"Bash","tool_input":{"command":"ls"}}`
	softOut := env.RunCuriaExpectOK(bashHookIn, nil, "hook", "worker-budget", "w-cc")
	if !strings.Contains(softOut, `"additionalContext"`) || strings.Contains(softOut, `"deny"`) {
		t.Fatalf("expected 85%% soft warning additionalContext (no deny), got:\n%s", softOut)
	}

	// 5b. Push spend over 100% (+8,000 output tokens = +$0.20 -> total ~$1.10 >= $1.00) and hammer
	// `worker-budget` from 8 concurrent processes to validate `budget.lock` atomicity & freeze gate!
	appendClaudeUsage("msg-over-100", 8000)

	const conc = 8
	var lockWG sync.WaitGroup
	results := make([]string, conc)
	codes := make([]int, conc)
	for i := 0; i < conc; i++ {
		lockWG.Add(1)
		go func(idx int) {
			defer lockWG.Done()
			out, _, code := env.RunCuria(bashHookIn, nil, "hook", "worker-budget", "w-cc")
			results[idx] = out
			codes[idx] = code
		}(i)
	}
	lockWG.Wait()
	for i := 0; i < conc; i++ {
		if codes[i] != 0 || !strings.Contains(results[i], `"permissionDecision":"deny"`) {
			t.Fatalf("concurrent worker-budget[%d] expected deny (code=0), got code=%d out=%q", i, codes[i], results[i])
		}
	}

	// Verify budget.json remained valid JSON with frozen=true under concurrent writes!
	budBytes, err := os.ReadFile(filepath.Join(env.CuriaHome, "budget.json"))
	if err != nil {
		t.Fatalf("read budget.json: %v", err)
	}
	var budDoc map[string]any
	if err := json.Unmarshal(budBytes, &budDoc); err != nil || budDoc["frozen"] != true {
		t.Fatalf("expected valid frozen budget.json after concurrent lock stress, err=%v raw=%q", err, string(budBytes))
	}

	// SendMessage MUST still be permitted while frozen so the worker can send its BLOCKED report!
	smOut := env.RunCuriaExpectOK(`{"tool_name":"SendMessage"}`, nil, "hook", "worker-budget", "w-cc")
	if strings.Contains(smOut, `"deny"`) {
		t.Fatalf("SendMessage must remain allowed when budget is frozen, got: %q", smOut)
	}

	// Spawning a new worker while frozen MUST be refused!
	_, frozenSpawnErr, frozenSpawnCode := env.RunCuria("new task", nil, "spawn", "w-frozen-deny", "--no-wait")
	if frozenSpawnCode == 0 || !strings.Contains(strings.ToLower(frozenSpawnErr), "budget") && !strings.Contains(strings.ToLower(frozenSpawnErr), "frozen") {
		t.Fatalf("expected spawn refusal while budget frozen, code=%d err=%q", frozenSpawnCode, frozenSpawnErr)
	}

	// 5c. `curia budget --add 5` unfreezes the window and `curia cost` summarizes total spend!
	addOut := env.RunCuriaExpectOK("", nil, "budget", "--add", "5")
	if !strings.Contains(addOut, "$6") {
		t.Fatalf("expected updated $6.0 budget after --add 5, got: %q", addOut)
	}
	costOut := env.RunCuriaExpectOK("", nil, "cost")
	if !strings.Contains(costOut, "w-cc") || !strings.Contains(costOut, "$1.") {
		t.Fatalf("expected w-cc spend (~$1.10) in `curia cost` summary, got:\n%s", costOut)
	}

	// Clean up all workers.
	for _, n := range []string{"w-cc", "w-cdx", "w-agy", "del-ok"} {
		_, _, _ = env.RunCuria("", nil, "close", n, "--force")
	}
}
