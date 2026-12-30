package hooks

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/curia-work/curia/internal/queue"
	"github.com/curia-work/curia/internal/umb"
)

func setupAgyAskTestEngine(t *testing.T, lang string) (*Engine, string) {
	t.Helper()
	eng, home := newTestEngine(t, lang)
	cfg := `{"language":"` + lang + `","secretary_agent":"agy"}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "user-seen.date"), []byte(time.Now().Format("2006-01-02")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "secretary-prompt.md"), []byte("# RULES"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Pre-create ask-told so tests verify the user-turn gate directly (not the one-time UI heads-up).
	if err := os.WriteFile(filepath.Join(home, AskToldFile), []byte(time.Now().Format(time.RFC3339)), 0o644); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"CURIA_SECRETARY": "1"}
	eng.EnvLookupFn = func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	eng.AgyUserTurnFn = func(data, st map[string]any) (bool, map[string]any) { return false, map[string]any{} }
	return eng, home
}

func agyPromptPayload(conv string, invNum, steps int, lastUserInput string) map[string]any {
	return map[string]any{
		"conversationId":     conv,
		"rootConversationId": conv,
		"invocationNum":      invNum,
		"initialNumSteps":    steps,
		"lastUserInput":      lastUserInput,
	}
}

func agyAskPayload(conv, question string) map[string]any {
	return map[string]any{
		"conversationId":     conv,
		"rootConversationId": conv,
		"toolCall": map[string]any{
			"name": "ask_question",
			"args": map[string]any{
				"questions": []any{
					map[string]any{
						"question": question,
						"options":  []string{"是", "否"},
					},
				},
			},
		},
	}
}

func agyStopPayload(conv, reason string) map[string]any {
	return map[string]any{
		"conversationId":     conv,
		"rootConversationId": conv,
		"terminationReason":  reason,
		"executionNum":       0,
		"continuationActive": false,
	}
}

func TestDesktopUserMessageViaWatchAllowsAskQuestion(t *testing.T) {
	t.Run("UMBOnlyDesktopUserSources", func(t *testing.T) {
		cases := []struct {
			name   string
			source string
			kind   string
			text   string
		}{
			{"workbench_chat", "user:workbench", "user_message", "帮我确认一下发版方案"},
			{"session_send_api", "user:api", "user_message", "先看下这个 PR"},
			{"review_submit", "user:review", "review_bundle", "代码审查意见汇总"},
			{"decision_reply", "user:daemon", "notice", "[Decision #1] 采用方案 A"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				eng, home := setupAgyAskTestEngine(t, "zh")
				conv := "conv-" + tc.name
				q := queue.NewStore(home)
				if _, err := q.AddQueueItem("[w1] 发版确认？", queue.AddQueueOptions{Section: "todo"}); err != nil {
					t.Fatal(err)
				}

				// Publish UMB-only event (WriteLegacyFile: false, matching internal/daemon/handlers.go).
				st, err := umb.Open(home)
				if err != nil {
					t.Fatal(err)
				}
				ev, _, err := st.Publish(tc.text, umb.PublishOptions{
					Source:     tc.source,
					Target:     "secretary",
					Kind:       tc.kind,
					WakePolicy: "immediate",
				})
				if err != nil {
					st.Close()
					t.Fatal(err)
				}
				// Simulate curia watch consuming and marking the event delivered, then exiting.
				if n, err := st.MarkDeliveredForOwner("secretary", []int64{ev.ID}, conv); err != nil || n != 1 {
					st.Close()
					t.Fatalf("MarkDeliveredForOwner: n=%d err=%v", n, err)
				}
				st.Close()

				// Watch just exited before PreInvocation runs.
				eng.WatcherArmedFn = func(string, string) bool { return false }

				invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 10, ""))
				if !fileExists(filepath.Join(home, UserTurnFile)) {
					t.Fatalf("expected UserTurnFile to be created for desktop user event (%s/%s)", tc.source, tc.kind)
				}

				_, askOut := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "#1 发版确认？"))
				if askOut["decision"] != "allow" {
					t.Fatalf("expected ask_question allow for desktop user message, got %+v", askOut)
				}
				if sec := eng.queueItemSection("1"); sec != "doing" {
					t.Fatalf("expected #1 moved to doing on allowed ask_question, got %q", sec)
				}

				// Follow-up step in the same turn (firstInTurn=false) continues to allow ask_question.
				invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 1, 10, ""))
				_, askOut2 := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "补充确认？"))
				if askOut2["decision"] != "allow" {
					t.Fatalf("expected ask_question allow in same turn step 2, got %+v", askOut2)
				}

				// Stop clears UserTurnFile and acks the UMB event so it cannot bleed into later turns.
				eng.WatcherArmedFn = func(string, string) bool { return true }
				invokeJSON(t, eng, "agy-secretary-stop", "", agyStopPayload(conv, "NO_TOOL_CALL"))
				if fileExists(filepath.Join(home, UserTurnFile)) {
					t.Fatalf("expected UserTurnFile removed on stop")
				}

				st, err = umb.Open(home)
				if err != nil {
					t.Fatal(err)
				}
				evs, err := st.ListEvents("secretary", nil, 0, 10)
				st.Close()
				if err != nil || len(evs) != 1 || evs[0].Status != "acked" {
					t.Fatalf("expected UMB event acked on stop, got %+v err=%v", evs, err)
				}
			})
		}
	})

	t.Run("CoalescedBatchWithWorkerReportAndDesktopUser", func(t *testing.T) {
		eng, home := setupAgyAskTestEngine(t, "zh")
		conv := "conv-coalesce"

		st, err := umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		evWorker, _, err := st.Publish("worker w1 TYPE: DONE", umb.PublishOptions{
			Source: "worker:w1", Target: "secretary", Kind: "notice",
		})
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		evUser, _, err := st.Publish("接下来做什么？", umb.PublishOptions{
			Source: "user:workbench", Target: "secretary", Kind: "user_message",
		})
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		if _, err := st.MarkDeliveredForOwner("secretary", []int64{evWorker.ID, evUser.ID}, conv); err != nil {
			st.Close()
			t.Fatal(err)
		}
		st.Close()

		eng.WatcherArmedFn = func(string, string) bool { return false }
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 12, ""))
		_, askOut := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "要合并 PR 吗？"))
		if askOut["decision"] != "allow" {
			t.Fatalf("expected allow when batch contains desktop user message, got %+v", askOut)
		}
	})

	t.Run("MidTurnDesktopUserMessagePromotesTurn", func(t *testing.T) {
		eng, home := setupAgyAskTestEngine(t, "zh")
		conv := "conv-midturn"

		st, err := umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		evReport, _, err := st.Publish("worker w1 TYPE: DONE", umb.PublishOptions{
			Source: "worker:w1", Target: "secretary", Kind: "notice",
		})
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		_, _ = st.MarkDeliveredForOwner("secretary", []int64{evReport.ID}, conv)
		st.Close()

		// Step 0: woken solely by worker report -> ask_question denied.
		eng.WatcherArmedFn = func(string, string) bool { return true }
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 20, ""))
		_, denied := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "合并吗？"))
		if denied["decision"] != "deny" {
			t.Fatalf("expected deny on worker-report turn before desktop message, got %+v", denied)
		}

		// Mid-turn: desktop user sends message consumed by curia watch.
		st, err = umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		evUser, _, err := st.Publish("你弹个框让我选吧", umb.PublishOptions{
			Source: "user:workbench", Target: "secretary", Kind: "user_message",
		})
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		_, _ = st.MarkDeliveredForOwner("secretary", []int64{evUser.ID}, conv)
		st.Close()

		// Step 1 of same turn (firstInTurn=false): claims newly delivered desktop user message -> allows ask_question!
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 1, 20, ""))
		_, allowed := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "合并吗？"))
		if allowed["decision"] != "allow" {
			t.Fatalf("expected allow after mid-turn desktop user message, got %+v", allowed)
		}

		// Stop cleans up and acks both events.
		invokeJSON(t, eng, "agy-secretary-stop", "", agyStopPayload(conv, "NO_TOOL_CALL"))
		if fileExists(filepath.Join(home, UserTurnFile)) {
			t.Fatalf("expected UserTurnFile removed on stop")
		}
	})

	t.Run("LegacyDualWriteDesktopUserMessage", func(t *testing.T) {
		eng, home := setupAgyAskTestEngine(t, "zh")
		conv := "conv-legacy-user"

		st, err := umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		ev, _, err := st.Publish("桌面端双写消息", umb.PublishOptions{
			Source:          "user:desktop",
			Target:          "secretary",
			Kind:            "user_message",
			WriteLegacyFile: true,
		})
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		_, _ = st.MarkDeliveredForOwner("secretary", []int64{ev.ID}, conv)
		st.Close()

		eng.WatcherArmedFn = func(string, string) bool { return false }
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 5, ""))
		_, askOut := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "选哪个？"))
		if askOut["decision"] != "allow" {
			t.Fatalf("expected allow for legacy dual-write desktop message, got %+v", askOut)
		}

		eng.WatcherArmedFn = func(string, string) bool { return true }
		invokeJSON(t, eng, "agy-secretary-stop", "", agyStopPayload(conv, "NO_TOOL_CALL"))
		evs := eng.AllEvents("")
		if len(evs) != 1 || evs[0].Status() != "acked" {
			t.Fatalf("expected legacy desktop event acked, got %+v", evs)
		}
	})

	t.Run("UnarmedWatchTakeNewDesktopUserMessage", func(t *testing.T) {
		eng, home := setupAgyAskTestEngine(t, "zh")
		conv := "conv-unarmed"

		st, err := umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		_, _, err = st.Publish("监听未挂时的桌面消息", umb.PublishOptions{
			Source: "user:workbench", Target: "secretary", Kind: "user_message",
		})
		st.Close()
		if err != nil {
			t.Fatal(err)
		}

		eng.WatcherArmedFn = func(string, string) bool { return false }
		_, pOut := invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 6, ""))
		injected := extractInjectText(pOut)
		if !strings.Contains(injected, "用户从桌面端发来的消息") {
			t.Fatalf("expected desktop user heading in leaked turn context, got %q", injected)
		}
		if strings.Contains(injected, "这些轮次不弹") {
			t.Fatalf("desktop user leaked turn context should not forbid ask_question: %q", injected)
		}

		_, askOut := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "确认？"))
		if askOut["decision"] != "allow" {
			t.Fatalf("expected allow when unarmed turn takes new desktop user message, got %+v", askOut)
		}
	})
}

func TestNonUserWatchEventsStillDenyAskQuestion(t *testing.T) {
	cases := []struct {
		name            string
		source          string
		kind            string
		subtype         string
		text            string
		writeLegacyFile bool
	}{
		{"worker_done_umb", "worker:w1", "notice", "", "worker w1 TYPE: DONE\nDID: finished", false},
		{"worker_done_dual", "worker:w1", "notice", "", "worker w1 TYPE: DONE\nDID: finished", true},
		{"worker_blocked", "worker:w2", "notice", "", "worker w2 TYPE: BLOCKED\nISSUE: need creds", true},
		{"worker_need_decision", "worker:w3", "notice", "", "worker w3 TYPE: NEED_DECISION\nASK: A or B?", false},
		{"watchdog_alert", "system", "error", "", "[curia 异常] worker w4 卡住了", true},
		{"scheduled_reminder", "system:lifecycle", "notice", "reminder", "[定时任务 r1] 检查晚间构建", false},
		{"plugin_notice", "plugin", "notice", "", "plugin check completed", false},
		{"system_spoofed_kind", "system", "user_message", "", "not really from user", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng, home := setupAgyAskTestEngine(t, "zh")
			conv := "conv-" + tc.name

			st, err := umb.Open(home)
			if err != nil {
				t.Fatal(err)
			}
			ev, _, err := st.Publish(tc.text, umb.PublishOptions{
				Source:          tc.source,
				Target:          "secretary",
				Kind:            tc.kind,
				Subtype:         tc.subtype,
				WriteLegacyFile: tc.writeLegacyFile,
			})
			if err != nil {
				st.Close()
				t.Fatal(err)
			}
			if _, err := st.MarkDeliveredForOwner("secretary", []int64{ev.ID}, conv); err != nil {
				st.Close()
				t.Fatal(err)
			}
			st.Close()

			eng.WatcherArmedFn = func(string, string) bool { return false }
			invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 15, ""))
			if fileExists(filepath.Join(home, UserTurnFile)) {
				t.Fatalf("UserTurnFile must NOT exist for non-user event (%s/%s)", tc.source, tc.kind)
			}

			_, askOut := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "要处理吗？"))
			if askOut["decision"] != "deny" {
				t.Fatalf("expected deny for non-user event (%s/%s), got %+v", tc.source, tc.kind, askOut)
			}
			if !strings.Contains(asStr(askOut["reason"]), "这一轮不是用户刚说话开的") {
				t.Fatalf("unexpected deny reason: %q", asStr(askOut["reason"]))
			}
		})
	}
}

func TestDesktopUserTurnDoesNotLeakIntoNextWorkerReportTurn(t *testing.T) {
	t.Run("NormalStopBoundary", func(t *testing.T) {
		eng, home := setupAgyAskTestEngine(t, "zh")
		conv := "conv-boundary"

		// Turn 1: desktop user message via curia watch -> ask_question allowed.
		st, err := umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		evUser, _, err := st.Publish("帮我问个问题", umb.PublishOptions{
			Source: "user:workbench", Target: "secretary", Kind: "user_message",
		})
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		_, _ = st.MarkDeliveredForOwner("secretary", []int64{evUser.ID}, conv)
		st.Close()

		eng.WatcherArmedFn = func(string, string) bool { return false }
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 10, ""))
		_, ask1 := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "方案 A 还是 B？"))
		if ask1["decision"] != "allow" {
			t.Fatalf("turn 1: expected allow, got %+v", ask1)
		}

		// End Turn 1.
		eng.WatcherArmedFn = func(string, string) bool { return true }
		invokeJSON(t, eng, "agy-secretary-stop", "", agyStopPayload(conv, "NO_TOOL_CALL"))

		// Turn 2: pure worker report via curia watch -> ask_question MUST be denied.
		st, err = umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		evWorker, _, err := st.Publish("worker w1 TYPE: NEED_DECISION\nASK: 合并吗？", umb.PublishOptions{
			Source: "worker:w1", Target: "secretary", Kind: "notice",
		})
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		_, _ = st.MarkDeliveredForOwner("secretary", []int64{evWorker.ID}, conv)
		st.Close()

		eng.WatcherArmedFn = func(string, string) bool { return false }
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 14, ""))
		_, ask2 := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "合并吗？"))
		if ask2["decision"] != "deny" {
			t.Fatalf("turn 2 (worker report after desktop user turn): expected deny, got %+v", ask2)
		}
	})

	t.Run("StaleUserTurnFileClearedWhenStopMissed", func(t *testing.T) {
		eng, home := setupAgyAskTestEngine(t, "zh")
		conv := "conv-missed-stop"

		// Simulate leftover UserTurnFile from a previous turn whose Stop hook didn't run.
		if err := os.WriteFile(filepath.Join(home, UserTurnFile), []byte(time.Now().Format(time.RFC3339)), 0o644); err != nil {
			t.Fatal(err)
		}
		eng.UpdateAgySecretaryState(map[string]any{"status": "idle", "last_turn_key": "10:old"})

		st, err := umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		evWorker, _, err := st.Publish("worker w2 TYPE: DONE", umb.PublishOptions{
			Source: "worker:w2", Target: "secretary", Kind: "notice",
		})
		if err != nil {
			st.Close()
			t.Fatal(err)
		}
		_, _ = st.MarkDeliveredForOwner("secretary", []int64{evWorker.ID}, conv)
		st.Close()

		eng.WatcherArmedFn = func(string, string) bool { return false }
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 20, ""))
		if fileExists(filepath.Join(home, UserTurnFile)) {
			t.Fatalf("expected stale UserTurnFile removed on non-user firstInTurn")
		}
		_, askOut := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "要继续吗？"))
		if askOut["decision"] != "deny" {
			t.Fatalf("expected deny after stale UserTurnFile cleared, got %+v", askOut)
		}
	})

	t.Run("DesktopMessageArrivingBeforePreviousTurnStopPreservedForNextTurn", func(t *testing.T) {
		eng, home := setupAgyAskTestEngine(t, "zh")
		conv := "conv-overlap"

		// Turn 1 starts with a worker report.
		st, err := umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		ev1, _, _ := st.Publish("worker w1 TYPE: DONE", umb.PublishOptions{
			Source: "worker:w1", Target: "secretary", Kind: "notice",
		})
		_, _ = st.MarkDeliveredForOwner("secretary", []int64{ev1.ID}, conv)
		st.Close()

		eng.WatcherArmedFn = func(string, string) bool { return true }
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 30, ""))

		// Before Turn 1 stops, a re-armed curia watch delivers a desktop user message!
		st, err = umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		evUser, _, _ := st.Publish("帮我选下方案", umb.PublishOptions{
			Source: "user:workbench", Target: "secretary", Kind: "user_message",
		})
		_, _ = st.MarkDeliveredForOwner("secretary", []int64{evUser.ID}, conv)
		st.Close()

		// Turn 1 stops: must ack ev1 ONLY and release evUser for Turn 2!
		invokeJSON(t, eng, "agy-secretary-stop", "", agyStopPayload(conv, "NO_TOOL_CALL"))

		// Turn 2 starts: claims released evUser -> allows ask_question!
		eng.WatcherArmedFn = func(string, string) bool { return false }
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 34, ""))
		_, ask2 := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "选哪个？"))
		if ask2["decision"] != "allow" {
			t.Fatalf("turn 2: expected allow for desktop user message released across turn 1 stop, got %+v", ask2)
		}

		// Turn 2 stops -> Turn 3 pure worker report MUST deny.
		eng.WatcherArmedFn = func(string, string) bool { return true }
		invokeJSON(t, eng, "agy-secretary-stop", "", agyStopPayload(conv, "NO_TOOL_CALL"))

		st, err = umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		ev3, _, _ := st.Publish("worker w3 TYPE: DONE", umb.PublishOptions{
			Source: "worker:w3", Target: "secretary", Kind: "notice",
		})
		_, _ = st.MarkDeliveredForOwner("secretary", []int64{ev3.ID}, conv)
		st.Close()

		eng.WatcherArmedFn = func(string, string) bool { return false }
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 38, ""))
		_, ask3 := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "继续？"))
		if ask3["decision"] != "deny" {
			t.Fatalf("turn 3: expected deny on pure worker report, got %+v", ask3)
		}
	})

	t.Run("ExpiredAbandonedDesktopMessageDoesNotUnlockLaterWorkerTurn", func(t *testing.T) {
		eng, home := setupAgyAskTestEngine(t, "zh")
		conv := "conv-expired"
		now := time.Now()
		eng.NowFn = func() time.Time { return now }

		st, err := umb.Open(home)
		if err != nil {
			t.Fatal(err)
		}
		evOld, _, _ := st.Publish("很久以前未消费的桌面消息", umb.PublishOptions{
			Source: "user:workbench", Target: "secretary", Kind: "user_message",
		})
		_, _ = st.MarkDeliveredForOwner("secretary", []int64{evOld.ID}, conv)
		st.Close()

		// Advance engine clock well past UMBWatchClaimWindowSec while a watcher is armed.
		eng.NowFn = func() time.Time { return now.Add((UMBWatchClaimWindowSec + 30) * time.Second) }
		eng.WatcherArmedFn = func(string, string) bool { return true }

		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 50, ""))
		_, askOut := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "要问吗？"))
		if askOut["decision"] != "deny" {
			t.Fatalf("expected deny when abandoned desktop message expired, got %+v", askOut)
		}
	})
}

func TestTerminalUserInputStillAllowsAskQuestion(t *testing.T) {
	t.Run("AgyDirectTerminalInput", func(t *testing.T) {
		eng, home := setupAgyAskTestEngine(t, "zh")
		conv := "conv-terminal"
		eng.AgyUserTurnFn = func(data, st map[string]any) (bool, map[string]any) {
			return true, map[string]any{}
		}
		eng.WatcherArmedFn = func(string, string) bool { return true }

		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 1, "帮我选一下方案"))
		if !fileExists(filepath.Join(home, UserTurnFile)) {
			t.Fatalf("expected UserTurnFile on direct terminal user input")
		}
		_, askOut := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "选哪个？"))
		if askOut["decision"] != "allow" {
			t.Fatalf("expected allow on direct terminal input, got %+v", askOut)
		}

		// After stop, next non-user turn denies ask_question.
		invokeJSON(t, eng, "agy-secretary-stop", "", agyStopPayload(conv, "NO_TOOL_CALL"))
		eng.AgyUserTurnFn = func(data, st map[string]any) (bool, map[string]any) {
			return false, map[string]any{}
		}
		invokeJSON(t, eng, "agy-secretary-prompt", "", agyPromptPayload(conv, 0, 5, ""))
		_, askDenied := invokeJSON(t, eng, "agy-secretary-ask", "", agyAskPayload(conv, "再问？"))
		if askDenied["decision"] != "deny" {
			t.Fatalf("expected deny on subsequent non-user turn, got %+v", askDenied)
		}
	})

	t.Run("ClaudeSecretaryDirectAndDesktopPromptPrefix", func(t *testing.T) {
		eng, home := newTestEngine(t, "zh")
		if err := os.WriteFile(filepath.Join(home, AskToldFile), []byte(time.Now().Format(time.RFC3339)), 0o644); err != nil {
			t.Fatal(err)
		}
		qPayload := map[string]any{
			"tool_input": map[string]any{
				"questions": []any{
					map[string]any{"header": "#1", "question": "开 PR 吗？", "options": []map[string]any{{"label": "开"}}},
				},
			},
		}

		// 1) Direct user prompt -> allows AskUserQuestion.
		invokeJSON(t, eng, "secretary-prompt", "", map[string]any{"prompt": "你好"})
		_, allow1 := invokeJSON(t, eng, "secretary-ask", "", qPayload)
		if len(allow1) != 0 {
			t.Fatalf("expected allow on direct Claude user prompt, got %+v", allow1)
		}

		// 2) Non-user prompt clears stale UserTurnFile even without Stop -> denies AskUserQuestion.
		invokeJSON(t, eng, "secretary-prompt", "", map[string]any{"prompt": `<cross-session-message from="w1">TYPE: DONE`})
		_, deny2 := invokeJSON(t, eng, "secretary-ask", "", qPayload)
		if deny2["hookSpecificOutput"].(map[string]any)["permissionDecision"] != "deny" {
			t.Fatalf("expected deny on non-user prompt clearing stale UserTurnFile, got %+v", deny2)
		}

		// 3) Desktop user prompt prefix -> allows AskUserQuestion.
		invokeJSON(t, eng, "secretary-prompt", "", map[string]any{"prompt": "[curia] 用户从桌面端发来的消息：\n帮我确认一下"})
		_, allow3 := invokeJSON(t, eng, "secretary-ask", "", qPayload)
		if len(allow3) != 0 {
			t.Fatalf("expected allow on desktop user prompt prefix, got %+v", allow3)
		}
	})
}
