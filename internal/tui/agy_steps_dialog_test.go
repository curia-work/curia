package tui

import (
	"strings"
	"testing"
)

func TestAgyUpdateStepsNeverMisclassifiedAsDialog(t *testing.T) {
	proj := NewProjector()

	cases := []struct {
		name           string
		screen         string
		wantStatus     string
		wantNotWaiting bool
	}{
		{
			name: "exact_bug_report_snippet_with_prompt_box_and_esc_to_cancel",
			screen: strings.Join([]string{
				"● Ran 2 commands (+1 · git status && git branch -a && git log -n 5 --oneline)",
				"✓ Fix consecutive desktop messages display bug",
				"● Add sidebar status dot i18n tooltips",
				"○ Hide curia silent turns in Workbench",
				"○ Remove reply button on user bubbles",
				"⋮ 2 more",
				"────────────────────────────────────────────────────────────────────────────────",
				">",
				"────────────────────────────────────────────────────────────────────────────────",
				"esc to cancel                                            Gemini Neon · high · 1 task(s) · /tasks",
			}, "\n"),
			wantStatus: "thinking",
		},
		{
			name: "exact_bug_report_inline_2_more_and_prompt_box",
			screen: strings.Join([]string{
				"● Ran 2 commands (+1 · git status && git branch -a && git log -n 5 --oneline)",
				"✓ Fix consecutive desktop messages display bug",
				"● Add sidebar status dot i18n tooltips",
				"○ Hide curia silent turns in Workbench",
				"○ Remove reply button on user bubbles : 2 more",
				"────────────────────────────────────────────────────────────────────────────────",
				">",
				"────────────────────────────────────────────────────────────────────────────────",
				"esc to cancel                                            Gemini Neon · high · 1 task(s) · /tasks",
			}, "\n"),
			wantStatus: "thinking",
		},
		{
			name: "agy_165_live_spinner_tree_with_overflow_and_failed_x_step",
			screen: strings.Join([]string{
				"● Ran 2 commands (+1 · git status && git branch -a && git log -n 5 --oneline)",
				"⡿ 2/6 steps · Running command...",
				"  ⎿  ✓ Fix consecutive desktop messages display bug",
				"     ✕ Reproduce stale cache edge case",
				"     ● Add sidebar status dot i18n tooltips with a longer title",
				"       that soft-wraps onto a continuation line",
				"     ○ Hide curia silent turns in Workbench",
				"     … 2 more",
				"────────────────────────────────────────────────────────────────────────────────",
				">",
				"────────────────────────────────────────────────────────────────────────────────",
				"esc to cancel                                            Gemini Neon · high · 1 task(s) · /tasks",
			}, "\n"),
			wantStatus: "thinking",
		},
		{
			name: "agy_steps_with_auto_mode_placeholder_and_2line_statusbar",
			screen: strings.Join([]string{
				"● Updated steps",
				"  ⎿  ✓ Fix consecutive desktop messages display bug",
				"     ● Add sidebar status dot i18n tooltips",
				"     ○ Hide curia silent turns in Workbench",
				"     ○ Remove reply button on user bubbles",
				"     ⋮ 2 more",
				"────────────────────────────────────────",
				"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)",
				"────────────────────────────────────────",
				"esc to cancel",
				"auto · Gemini 4 Neon (High) │ ctx 34% │ ⛁ 85%",
				"5h ▰▰▰▰▰▰▱▱ 71% ⟳3h19m │ 7d ▰▰▰▰▰▱▱▱ 58% ⟳6d12h",
			}, "\n"),
			wantStatus: "thinking",
		},
		{
			name: "agy_steps_with_dialog_like_words_in_step_titles_while_busy",
			screen: strings.Join([]string{
				"● Ran 2 commands (+1 · go test ./internal/tui/...)",
				"  ⎿  ✓ Fix Do you trust this folder confirmation flow",
				"     ● Fix Approve button in tool call banner",
				"     ○ Verify Enter to confirm regression tests",
				"     ⋮ 2 more",
				"────────────────────────────────────────",
				">",
				"────────────────────────────────────────",
				"esc to cancel                                            Gemini Neon · high · 1 task(s) · /tasks",
			}, "\n"),
			wantStatus: "thinking",
		},
		{
			name: "agy_steps_unboxed_esc_to_cancel_above_unrecognized_footer_lines",
			screen: strings.Join([]string{
				"● Ran 2 commands (+1 · git status && git branch -a && git log -n 5 --oneline)",
				"✓ Fix consecutive desktop messages display bug",
				"● Add sidebar status dot i18n tooltips",
				"○ Hide curia silent turns in Workbench",
				"○ Remove reply button on user bubbles : 2 more",
				"esc to cancel",
				"custom status widget line 1",
				"custom status widget line 2",
			}, "\n"),
			wantNotWaiting: true,
		},
		{
			name: "agy_steps_idle_with_shortcuts_footer",
			screen: strings.Join([]string{
				"● Ran 2 commands (+1 · git status && git branch -a && git log -n 5 --oneline)",
				"  ⎿  ✓ Fix consecutive desktop messages display bug",
				"     ✓ Add sidebar status dot i18n tooltips",
				"     ✓ Hide curia silent turns in Workbench",
				"     ✓ Remove reply button on user bubbles",
				"────────────────────────────────────────",
				"> Auto mode: edits & safe commands auto-approved (shift+tab to cycle)",
				"────────────────────────────────────────",
				"? for shortcuts",
			}, "\n"),
			wantStatus: "idle",
		},
		{
			name: "agy_steps_with_bg_watch_strip_and_esc_to_cancel",
			screen: strings.Join([]string{
				"● Ran 2 commands (+1 · git status)",
				"  ✓ Fix consecutive desktop messages display bug",
				"  ● Add sidebar status dot i18n tooltips",
				"  ○ Hide curia silent turns in Workbench",
				"  ⋮ 2 more",
				"────────────────────────────────────────",
				">",
				"────────────────────────────────────────",
				"  ● [19:25:27] curia watch running",
				"────────────────────────────────────────",
				"esc to cancel                                            Gemini Neon · high · 1 task(s) · /tasks",
			}, "\n"),
			wantStatus: "thinking",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := proj.Project(tc.screen, "agy")
			if st.PromptDialog != nil {
				t.Fatalf("expected NO prompt dialog for agy update_steps screen, got kind=%q title=%q detail=%q options=%+v",
					st.PromptDialog.Kind, st.PromptDialog.Title, st.PromptDialog.CommandOrDetail, st.PromptDialog.Options)
			}
			if st.Status == "waiting_permission" {
				t.Fatalf("expected status != waiting_permission, got %q", st.Status)
			}
			if tc.wantStatus != "" && st.Status != tc.wantStatus {
				t.Fatalf("expected status=%q, got %q", tc.wantStatus, st.Status)
			}
		})
	}
}

func TestRealDialogsStillDetectedEvenWithPriorStepsInScrollback(t *testing.T) {
	proj := NewProjector()

	t.Run("agy_permission_dialog_after_update_steps", func(t *testing.T) {
		screen := strings.Join([]string{
			"● Updated steps",
			"  ⎿  ✓ Inspect repository",
			"     ● Run deployment script",
			"     ○ Verify health checks",
			"",
			"Run shell command?",
			"  rm -rf /tmp/staging-cache",
			"",
			"> 1. Allow once",
			"  2. Always allow",
			"  3. Deny",
			"",
			"↑/↓ Navigate · enter Confirm · esc Cancel",
			"esc to cancel                                            Gemini Neon · high · 1 task(s) · /tasks",
		}, "\n")
		st := proj.Project(screen, "agy")
		if st.Status != "waiting_permission" || st.PromptDialog == nil {
			t.Fatalf("expected waiting_permission dialog, got status=%q dlg=%+v", st.Status, st.PromptDialog)
		}
		if st.PromptDialog.Kind != "permission" {
			t.Fatalf("expected kind=permission, got %q", st.PromptDialog.Kind)
		}
		if len(st.PromptDialog.Options) != 3 {
			t.Fatalf("expected 3 options, got %d (%+v)", len(st.PromptDialog.Options), st.PromptDialog.Options)
		}
	})

	t.Run("agy_workspace_trust_dialog_with_statusbar", func(t *testing.T) {
		screen := strings.Join([]string{
			"Accessing workspace:",
			"/home/dev/github/curia-wt-prompt-fix",
			"",
			"Do you trust the contents of this project?",
			"",
			"> 1. Yes, I trust this folder",
			"  2. No, exit",
			"",
			"↑/↓ Navigate · enter Confirm",
			"auto · Gemini 4 Neon (High) │ ctx 6%",
			"5h ▰▰▰▰▰▰▱▱ 71% ⟳3h19m │ 7d ▰▰▰▰▰▱▱▱ 58% ⟳6d12h",
		}, "\n")
		st := proj.Project(screen, "agy")
		if st.Status != "waiting_permission" || st.PromptDialog == nil {
			t.Fatalf("expected trust dialog, got status=%q dlg=%+v", st.Status, st.PromptDialog)
		}
		if st.PromptDialog.Kind != "trust" || !st.PromptDialog.WorkspaceTrust {
			t.Fatalf("expected workspace trust dialog, got %+v", st.PromptDialog)
		}
	})

	t.Run("agy_ask_question_after_update_steps", func(t *testing.T) {
		screen := strings.Join([]string{
			"● Ran 2 commands (+1 · git status)",
			"  ⎿  ✓ Inspect repository",
			"     ● Clarify requirements",
			"     ○ Implement changes",
			"",
			"Question",
			"────────────────────────────────────────────────────────────",
			"Question 1/1: Which rollout strategy do you prefer?",
			"",
			"> 1. (Recommended) Canary 10%",
			"  2. Full rollout",
			"  3. Write-in...",
			"",
			"  ↑/↓ Navigate · enter Select · esc Skip",
			"esc to cancel                                            Gemini Neon · high · 1 task(s) · /tasks",
		}, "\n")
		st := proj.Project(screen, "agy")
		if st.Status != "waiting_permission" || st.PromptDialog == nil {
			t.Fatalf("expected ask_question dialog, got status=%q dlg=%+v", st.Status, st.PromptDialog)
		}
		if st.PromptDialog.Kind != "question" || len(st.PromptDialog.Options) != 3 {
			t.Fatalf("expected question dialog with 3 options, got %+v", st.PromptDialog)
		}
	})

	t.Run("framed_arrow_choice_with_strong_confirm_footer", func(t *testing.T) {
		screen := strings.Join([]string{
			"Model billing notice",
			"────────────────────────────────────────",
			"❯ Continue with current model",
			"  Switch to fallback model",
			"────────────────────────────────────────",
			"Enter to confirm · Esc to cancel",
		}, "\n")
		st := proj.Project(screen, "claude")
		if st.Status != "waiting_permission" || st.PromptDialog == nil {
			t.Fatalf("expected choice dialog, got status=%q dlg=%+v", st.Status, st.PromptDialog)
		}
		if st.PromptDialog.Kind != "choice" || len(st.PromptDialog.Options) != 2 {
			t.Fatalf("expected choice dialog with 2 options, got %+v", st.PromptDialog)
		}
	})

	t.Run("optionless_press_enter_to_continue_still_works", func(t *testing.T) {
		screen := strings.Join([]string{
			"Configuration migrated successfully.",
			"Press enter to continue",
		}, "\n")
		st := proj.Project(screen, "claude")
		if st.Status != "waiting_permission" || st.PromptDialog == nil {
			t.Fatalf("expected press-enter confirmation dialog, got status=%q dlg=%+v", st.Status, st.PromptDialog)
		}
		if len(st.PromptDialog.Options) != 1 || st.PromptDialog.Options[0].Keys != "Enter" {
			t.Fatalf("expected single Enter option, got %+v", st.PromptDialog.Options)
		}
	})

	t.Run("agy_arrow_choice_after_update_steps_still_detected", func(t *testing.T) {
		screen := strings.Join([]string{
			"● Ran 2 commands (+1 · git status)",
			"  ✓ Step 1",
			"  ● Step 2",
			"",
			"Fable 5.1 now uses usage credits",
			"  Switch to Opus 5.5 and continue",
			"❯ Continue with Fable 5.1",
			"",
			"Enter to confirm · Esc to cancel",
		}, "\n")
		st := proj.Project(screen, "agy")
		if st.Status != "waiting_permission" || st.PromptDialog == nil {
			t.Fatalf("expected choice dialog, got status=%q dlg=%+v", st.Status, st.PromptDialog)
		}
		if st.PromptDialog.Kind != "choice" || len(st.PromptDialog.Options) != 2 {
			t.Fatalf("expected choice dialog with 2 options, got %+v", st.PromptDialog)
		}
	})
}
