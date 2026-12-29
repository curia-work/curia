package secretary

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestResolveDistillSpawnTarget(t *testing.T) {
	tests := []struct {
		name      string
		raw       map[string]any
		wantAgent string
		wantModel string
	}{
		{
			name:      "empty config",
			raw:       map[string]any{},
			wantAgent: "",
			wantModel: "",
		},
		{
			name: "unset distill_agent falls back to review_agent and review_model",
			raw: map[string]any{
				"review_agent": "claude",
				"review_model": "claude-opus-4-6",
			},
			wantAgent: "claude",
			wantModel: "claude-opus-4-6",
		},
		{
			name: "unset distill_agent and review_agent still falls back to review_model",
			raw: map[string]any{
				"review_model": "claude-opus-4-6",
			},
			wantAgent: "",
			wantModel: "claude-opus-4-6",
		},
		{
			name: "distill_agent differs from review_agent does NOT inherit review_model",
			raw: map[string]any{
				"distill_agent": "agy",
				"review_agent":  "claude",
				"review_model":  "claude-opus-4-6",
			},
			wantAgent: "agy",
			wantModel: "",
		},
		{
			name: "distill_agent set with empty review_agent does NOT inherit review_model",
			raw: map[string]any{
				"distill_agent": "agy",
				"review_model":  "claude-opus-4-6",
			},
			wantAgent: "agy",
			wantModel: "",
		},
		{
			name: "distill_agent matches review_agent (case-insensitive) inherits review_model",
			raw: map[string]any{
				"distill_agent": "Claude",
				"review_agent":  "claude",
				"review_model":  "claude-opus-4-6",
			},
			wantAgent: "Claude",
			wantModel: "claude-opus-4-6",
		},
		{
			name: "explicit distill_model always wins even across different agents",
			raw: map[string]any{
				"distill_agent": "agy",
				"distill_model": "gemini-3-pro",
				"review_agent":  "claude",
				"review_model":  "claude-opus-4-6",
			},
			wantAgent: "agy",
			wantModel: "gemini-3-pro",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotAgent, gotModel := resolveDistillSpawnTarget(tc.raw)
			if gotAgent != tc.wantAgent || gotModel != tc.wantModel {
				t.Errorf("resolveDistillSpawnTarget(%v) = (%q, %q), want (%q, %q)", tc.raw, gotAgent, gotModel, tc.wantAgent, tc.wantModel)
			}
		})
	}
}

func TestRunDistillDoesNotPassCrossAgentReviewModel(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	agyDir := filepath.Join(root, "agy")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	fixedNow := time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC)
	ts := fixedNow.Add(-2 * time.Hour)

	cfgBytes, _ := json.Marshal(map[string]any{
		"secretary_agent": "agy",
		"distill_agent":   "agy",
		"review_agent":    "claude",
		"review_model":    "claude-opus-4-6",
	})
	if err := os.WriteFile(filepath.Join(home, "config.json"), cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	secSessions, _ := json.Marshal(map[string]any{
		"sessions": map[string]any{"sec-agy-1": map[string]any{"injected_at": float64(ts.Unix())}},
	})
	if err := os.WriteFile(filepath.Join(home, "agy-secretary-sessions.json"), secSessions, 0o600); err != nil {
		t.Fatal(err)
	}
	logsDir := filepath.Join(agyDir, "brain", "sec-agy-1", ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	line1, _ := json.Marshal(map[string]any{
		"step_index": 0, "type": "USER_INPUT", "created_at": ts.Format(time.RFC3339),
		"content": "<USER_REQUEST>\n测试跨 agent 模型隔离\n</USER_REQUEST>",
	})
	if err := os.WriteFile(filepath.Join(logsDir, "transcript.jsonl"), append(line1, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}

	argsLog := filepath.Join(root, "spawn-args.txt")
	spyBin := filepath.Join(root, "fake-curia")
	spyScript := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + argsLog + "'\ncat >/dev/null\n"
	if err := os.WriteFile(spyBin, []byte(spyScript), 0o755); err != nil {
		t.Fatal(err)
	}

	var outBuf, errBuf bytes.Buffer
	ctrl := NewController(home)
	ctrl.SelfBin = spyBin
	ctrl.Out = &outBuf
	ctrl.ErrOut = &errBuf
	ctrl.NowFn = func() time.Time { return fixedNow }

	res, err := ctrl.RunDistill(DistillOptions{
		Since:     "7d",
		AgyDir:    agyDir,
		ClaudeDir: filepath.Join(root, "no-claude"),
	})
	if err != nil || !res.Spawned {
		t.Fatalf("RunDistill failed: spawned=%v err=%v stderr=%s", res != nil && res.Spawned, err, errBuf.String())
	}

	argsBytes, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("read argsLog: %v", err)
	}
	gotArgs := strings.Join(strings.Fields(string(argsBytes)), " ")
	if !strings.Contains(gotArgs, "--agent agy") {
		t.Errorf("expected --agent agy in spawn args, got %q", gotArgs)
	}
	if strings.Contains(gotArgs, "--model") || strings.Contains(gotArgs, "claude-opus-4-6") {
		t.Errorf("cross-agent review_model leaked into spawn args: %q", gotArgs)
	}
}
