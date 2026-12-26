package tui

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestExactWorkspaceTrustPathMatchLocalAndRemote(t *testing.T) {
	base := t.TempDir()
	workDir := filepath.Join(base, "work", "w1")
	evilPrefix := filepath.Join(base, "work", "w1-evil")
	subDir := filepath.Join(workDir, "subdir")
	linkDir := filepath.Join(base, "link-w1")
	for _, d := range []string{workDir, evilPrefix, subDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(workDir, linkDir); err != nil {
		t.Fatal(err)
	}

	localCases := []struct {
		name      string
		trustPath string
		regDir    string
		want      bool
	}{
		{"exact_match", workDir, workDir, true},
		{"trailing_slash_normalized", workDir + "/", workDir, true},
		{"redundant_slashes", filepath.Join(base, "work") + "//w1", workDir, true},
		{"symlink_resolves_to_exact_dir", linkDir, workDir, true},
		{"prefix_bypass_rejected", evilPrefix, workDir, false},
		{"subdir_rejected", subDir, workDir, false},
		{"parent_dir_rejected", filepath.Dir(workDir), workDir, false},
		{"different_dir_rejected", "/etc/ssh", workDir, false},
		{"traversal_rejected", workDir + "/../w1", workDir, false},
		{"truncated_dots_rejected", workDir + "...", workDir, false},
		{"truncated_ellipsis_rejected", workDir + "…", workDir, false},
		{"empty_trust_path_rejected", "", workDir, false},
		{"empty_reg_dir_rejected", workDir, "", false},
		{"bare_root_rejected", "/", "/", false},
		{"bare_home_rejected", "~", "~", false},
	}
	for _, tc := range localCases {
		t.Run("local/"+tc.name, func(t *testing.T) {
			if got := ExactWorkspaceTrustPathMatch(tc.trustPath, tc.regDir, false); got != tc.want {
				t.Fatalf("ExactWorkspaceTrustPathMatch(%q, %q, false) = %v, want %v", tc.trustPath, tc.regDir, got, tc.want)
			}
		})
	}

	remoteCases := []struct {
		name      string
		trustPath string
		regDir    string
		want      bool
	}{
		{"exact_abs", "/home/dev/.curia-remote/work/w-rem", "/home/dev/.curia-remote/work/w-rem", true},
		{"exact_trailing_slash", "/home/dev/.curia-remote/work/w-rem/", "/home/dev/.curia-remote/work/w-rem", true},
		{"tilde_to_abs_same_suffix", "~/.curia-remote/work/w-rem", "/home/dev/.curia-remote/work/w-rem", true},
		{"abs_to_tilde_same_suffix", "/home/dev/.curia-remote/work/w-rem", "~/.curia-remote/work/w-rem", true},
		{"different_remote_users_rejected", "/home/alice/.curia-remote/work/w-rem", "/home/bob/.curia-remote/work/w-rem", false},
		{"prefix_bypass_rejected", "/home/dev/.curia-remote/work/w-rem-2", "/home/dev/.curia-remote/work/w-rem", false},
		{"subdir_rejected", "/home/dev/.curia-remote/work/w-rem/sub", "/home/dev/.curia-remote/work/w-rem", false},
		{"parent_rejected", "/home/dev/.curia-remote/work", "/home/dev/.curia-remote/work/w-rem", false},
		{"sensitive_tilde_rejected", "~/.ssh", "/home/dev/.curia-remote/work/w-rem", false},
		{"traversal_rejected", "/home/dev/.curia-remote/work/w-rem/../other", "/home/dev/.curia-remote/work/w-rem", false},
		{"truncated_rejected", "/home/dev/.curia-remote/work/w-r...", "/home/dev/.curia-remote/work/w-rem", false},
		{"bare_remote_home_rejected", "/home/dev", "/home/dev", false},
		{"bare_root_rejected", "/", "/", false},
	}
	for _, tc := range remoteCases {
		t.Run("remote/"+tc.name, func(t *testing.T) {
			if got := ExactWorkspaceTrustPathMatch(tc.trustPath, tc.regDir, true); got != tc.want {
				t.Fatalf("ExactWorkspaceTrustPathMatch(%q, %q, true) = %v, want %v", tc.trustPath, tc.regDir, got, tc.want)
			}
		})
	}
}

func TestTrustConfirmKeysByAgent(t *testing.T) {
	proj := NewProjector()

	agyScreen := "Accessing workspace:\n/tmp/work/w1\nDo you trust the contents of this project?\n> 1. Yes, I trust this folder\n  2. No, exit\n↑/↓ Navigate · enter Confirm\n"
	agyDlg := proj.Project(agyScreen, "agy").PromptDialog
	if agyDlg == nil {
		t.Fatalf("expected agy trust dialog")
	}
	keys, ok := TrustConfirmKeys("agy", agyDlg, agyScreen)
	if !ok || !reflect.DeepEqual(keys, []string{"Enter"}) {
		t.Fatalf("agy keys = (%v, %v), want ([Enter], true)", keys, ok)
	}

	agyNoScreen := "Accessing workspace:\n/tmp/work/w1\nDo you trust the contents of this project?\n  1. Yes, I trust this folder\n> 2. No, exit\n↑/↓ Navigate · enter Confirm\n"
	if keys, ok := TrustConfirmKeys("agy", agyDlg, agyNoScreen); ok || len(keys) > 0 {
		t.Fatalf("expected agy with No selected to refuse confirm, got (%v, %v)", keys, ok)
	}

	claudeScreen := "Accessing workspace: /tmp/work/w1\nDo you trust the files in this folder?\n❯ 1. Yes, I trust this folder\n  2. No, exit\nEnter to confirm · Esc to cancel\n"
	claudeDlg := proj.Project(claudeScreen, "claude").PromptDialog
	if claudeDlg == nil {
		t.Fatalf("expected claude trust dialog")
	}
	keys, ok = TrustConfirmKeys("claude", claudeDlg, claudeScreen)
	if !ok || !reflect.DeepEqual(keys, []string{"1", "Enter"}) {
		t.Fatalf("claude keys = (%v, %v), want ([1 Enter], true)", keys, ok)
	}

	codexScreen := "Accessing workspace: /tmp/work/w1\nDo you trust the contents of this directory?\n1. Yes, continue\n2. No, quit\nEnter to confirm\n"
	codexDlg := proj.Project(codexScreen, "codex").PromptDialog
	if codexDlg == nil {
		t.Fatalf("expected codex trust dialog")
	}
	keys, ok = TrustConfirmKeys("codex", codexDlg, codexScreen)
	if !ok || !reflect.DeepEqual(keys, []string{"1"}) {
		t.Fatalf("codex keys = (%v, %v), want ([1], true)", keys, ok)
	}

	permScreen := "Do you want to proceed?\nBash(rm -rf /tmp/foo)\n❯ 1. Yes\n  2. No\nEnter to confirm\n"
	permDlg := proj.Project(permScreen, "claude").PromptDialog
	if permDlg == nil {
		t.Fatalf("expected permission dialog")
	}
	if keys, ok := TrustConfirmKeys("claude", permDlg, permScreen); ok || len(keys) > 0 {
		t.Fatalf("permission dialog must NEVER return trust confirm keys, got (%v, %v)", keys, ok)
	}
}
