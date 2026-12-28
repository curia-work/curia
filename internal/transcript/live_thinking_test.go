package transcript

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLiveThinkingClearedOnCompletionAndNewRound(t *testing.T) {
	t.Run("agy clears on final reply, silent turn, and new user input", func(t *testing.T) {
		root := t.TempDir()
		logPath := filepath.Join(root, "transcript.jsonl")
		s := NewStreamer(StreamerOptions{StateDir: root, AgyDir: root})

		// 1. Tool-calling step preserves liveThinking while tool is executing.
		step1 := `{"step_index":0,"type":"USER_INPUT","created_at":"2026-12-28T10:00:00Z","content":"<USER_REQUEST>Check status</USER_REQUEST>"}` + "\n" +
			`{"step_index":1,"type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:01Z","thinking":"Reading logs first","tool_calls":[{"id":"tc-1","name":"read_file","args":{"Path":"/tmp/a.log"}}]}` + "\n"
		if err := os.WriteFile(logPath, []byte(step1), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := s.ReadTurns("agy", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns step1: %v", err)
		}
		if res.LiveThinking != "Reading logs first" {
			t.Fatalf("expected liveThinking during tool step, got %q", res.LiveThinking)
		}

		// 2. Final assistant reply (content, no tool calls) clears liveThinking even if reply carries thinking.
		step2 := `{"step_index":2,"type":"GENERIC","status":"DONE","tool_call_id":"tc-1","content":"ok"}` + "\n" +
			`{"step_index":3,"type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:03Z","thinking":"Ready to answer","content":"All green."}` + "\n"
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(step2)
		_ = f.Close()

		res, err = s.ReadTurns("agy", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns step2: %v", err)
		}
		if res.LiveThinking != "" {
			t.Fatalf("expected liveThinking cleared after final reply, got %q", res.LiveThinking)
		}

		// 3. Interrupted mid-tool round followed by a new USER_INPUT clears stale liveThinking.
		step3 := `{"step_index":4,"type":"PLANNER_RESPONSE","created_at":"2026-12-28T10:00:04Z","thinking":"Stale mid-round thought","tool_calls":[{"id":"tc-2","name":"run_command","args":{"CommandLine":"echo hi"}}]}` + "\n"
		f, err = os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(step3)
		_ = f.Close()

		res, err = s.ReadTurns("agy", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns step3: %v", err)
		}
		if res.LiveThinking != "Stale mid-round thought" {
			t.Fatalf("expected liveThinking set during step3, got %q", res.LiveThinking)
		}

		step4 := `{"step_index":5,"type":"USER_INPUT","created_at":"2026-12-28T10:00:06Z","content":"<USER_REQUEST>Next question</USER_REQUEST>"}` + "\n"
		f, err = os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(step4)
		_ = f.Close()

		res, err = s.ReadTurns("agy", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns step4: %v", err)
		}
		if res.LiveThinking != "" {
			t.Fatalf("expected liveThinking cleared on new USER_INPUT, got %q", res.LiveThinking)
		}

		// 4. RUNNING empty step preserves liveThinking, while non-RUNNING empty completion step clears it.
		step5 := `{"step_index":6,"type":"PLANNER_RESPONSE","status":"RUNNING","created_at":"2026-12-28T10:00:07Z","thinking":"Still streaming thought"}` + "\n"
		f, err = os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(step5)
		_ = f.Close()

		res, err = s.ReadTurns("agy", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns step5: %v", err)
		}
		if res.LiveThinking != "Still streaming thought" {
			t.Fatalf("expected RUNNING empty step to preserve liveThinking, got %q", res.LiveThinking)
		}

		step6 := `{"step_index":7,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-28T10:00:08Z","thinking":"Final empty completion"}` + "\n"
		f, err = os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(step6)
		_ = f.Close()

		res, err = s.ReadTurns("agy", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns step6: %v", err)
		}
		if res.LiveThinking != "" {
			t.Fatalf("expected non-RUNNING empty completion step to clear liveThinking, got %q", res.LiveThinking)
		}
	})

	t.Run("claude clears on end_turn and new user message while preserving across tool_result", func(t *testing.T) {
		root := t.TempDir()
		logPath := filepath.Join(root, "claude.jsonl")
		s := NewStreamer(StreamerOptions{StateDir: root, ClaudeDir: root})

		lines := `{"type":"user","uuid":"u-1","timestamp":"2026-12-28T10:00:00Z","message":{"role":"user","content":"Check tests"}}` + "\n" +
			`{"type":"assistant","uuid":"a-1","timestamp":"2026-12-28T10:00:01Z","message":{"role":"assistant","stop_reason":"tool_use","content":[{"type":"thinking","thinking":"Running test suite"},{"type":"tool_use","id":"tu-1","name":"Bash","input":{"command":"go test"}}]}}` + "\n" +
			`{"type":"user","uuid":"u-2","timestamp":"2026-12-28T10:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu-1","content":"PASS"}]}}` + "\n"
		if err := os.WriteFile(logPath, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := s.ReadTurns("claude", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns claude tool_result: %v", err)
		}
		if res.LiveThinking != "Running test suite" {
			t.Fatalf("expected liveThinking preserved across tool_result, got %q", res.LiveThinking)
		}

		// end_turn without tool_use clears liveThinking
		endLine := `{"type":"assistant","uuid":"a-2","timestamp":"2026-12-28T10:00:03Z","message":{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"All tests passed."}]}}` + "\n"
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(endLine)
		_ = f.Close()

		res, err = s.ReadTurns("claude", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns claude end_turn: %v", err)
		}
		if res.LiveThinking != "" {
			t.Fatalf("expected liveThinking cleared after claude end_turn, got %q", res.LiveThinking)
		}

		// New user text message also clears stale thinking
		staleAndNext := `{"type":"assistant","uuid":"a-3","timestamp":"2026-12-28T10:00:04Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"Unfinished thought"}]}}` + "\n" +
			`{"type":"user","uuid":"u-3","timestamp":"2026-12-28T10:00:05Z","message":{"role":"user","content":"New prompt"}}` + "\n"
		f, err = os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(staleAndNext)
		_ = f.Close()

		res, err = s.ReadTurns("claude", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns claude new user: %v", err)
		}
		if res.LiveThinking != "" {
			t.Fatalf("expected liveThinking cleared on new claude user message, got %q", res.LiveThinking)
		}
	})

	t.Run("codex clears on assistant message and new user message", func(t *testing.T) {
		root := t.TempDir()
		logPath := filepath.Join(root, "codex.jsonl")
		s := NewStreamer(StreamerOptions{StateDir: root, CodexDir: root})

		lines := `{"timestamp":"2026-12-28T10:00:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Hi"}]}}` + "\n" +
			`{"timestamp":"2026-12-28T10:00:01Z","type":"response_item","payload":{"type":"reasoning","summary":[{"type":"summary_text","text":"Thinking about greeting"}]}}` + "\n"
		if err := os.WriteFile(logPath, []byte(lines), 0o600); err != nil {
			t.Fatal(err)
		}
		res, err := s.ReadTurns("codex", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns codex reasoning: %v", err)
		}
		if res.LiveThinking != "Thinking about greeting" {
			t.Fatalf("expected codex liveThinking, got %q", res.LiveThinking)
		}

		// Intermediate commentary assistant message MUST NOT prematurely clear liveThinking.
		commentary := `{"timestamp":"2026-12-28T10:00:01.5Z","type":"response_item","payload":{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Working on it..."}]}}` + "\n" +
			`{"timestamp":"2026-12-28T10:00:01.8Z","type":"event_msg","payload":{"type":"agent_message","phase":"commentary","message":"Still checking..."}}` + "\n"
		f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(commentary)
		_ = f.Close()

		res, err = s.ReadTurns("codex", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns codex commentary: %v", err)
		}
		if res.LiveThinking != "Thinking about greeting" {
			t.Fatalf("expected codex commentary message to preserve liveThinking, got %q", res.LiveThinking)
		}

		reply := `{"timestamp":"2026-12-28T10:00:02Z","type":"response_item","payload":{"type":"message","role":"assistant","phase":"final_answer","content":[{"type":"output_text","text":"Hello!"}]}}` + "\n"
		f, err = os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(reply)
		_ = f.Close()

		res, err = s.ReadTurns("codex", logPath, ReadTurnsOptions{})
		if err != nil {
			t.Fatalf("ReadTurns codex reply: %v", err)
		}
		if res.LiveThinking != "" {
			t.Fatalf("expected codex liveThinking cleared after assistant reply, got %q", res.LiveThinking)
		}
	})
}
