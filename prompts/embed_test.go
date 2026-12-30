package prompts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmbeddedPromptsMatchDiskFiles(t *testing.T) {
	expected := []string{
		"distill.md",
		"review.md",
		"secretary.md",
		"worker-external.md",
		"worker.md",
	}

	gotNames := EmbeddedNames()
	if len(gotNames) < len(expected) {
		t.Fatalf("EmbeddedNames() = %v, want at least %v", gotNames, expected)
	}

	for _, name := range expected {
		diskBytes, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("read disk %s: %v", name, err)
		}
		res := Resolve("", "", name)
		if !res.OK() || res.Source != SourceEmbedded || res.Path != "" {
			t.Fatalf("Resolve(%q) = {Source:%q Path:%q len:%d}, want embedded", name, res.Source, res.Path, len(res.Content))
		}
		if res.Content != string(diskBytes) {
			t.Fatalf("embedded %s differs from disk file (embedded=%d B, disk=%d B)", name, len(res.Content), len(diskBytes))
		}
	}

	sec, ok := Load("", "", "secretary.md")
	if !ok || len(sec) < 20_000 || !strings.Contains(sec, "你是 Curia 秘书") {
		t.Fatalf("embedded secretary.md looks truncated/invalid: ok=%v len=%d", ok, len(sec))
	}
}

func TestResolvePriorityAndEmptyOverrideFallthrough(t *testing.T) {
	home := t.TempDir()
	promptsDir := t.TempDir()

	// 1. Neither home override nor promptsDir file -> embedded fallback.
	r1 := Resolve(home, "", "secretary.md")
	if r1.Source != SourceEmbedded || !r1.OK() {
		t.Fatalf("step 1: got %+v, want SourceEmbedded", r1)
	}

	// 2. promptsDir file present, no home override -> promptsDir wins over embedded.
	dirContent := "# Prompts Dir Secretary\nFrom repo dir.\n"
	if err := os.WriteFile(filepath.Join(promptsDir, "secretary.md"), []byte(dirContent), 0o600); err != nil {
		t.Fatal(err)
	}
	r2 := Resolve(home, promptsDir, "secretary.md")
	if r2.Source != SourcePromptsDir || r2.Content != dirContent || !strings.HasSuffix(r2.Path, "secretary.md") {
		t.Fatalf("step 2: got %+v, want SourcePromptsDir", r2)
	}

	// 3. Home override present and non-empty -> wins over BOTH promptsDir and embedded.
	homePromptsDir := filepath.Join(home, "prompts")
	if err := os.MkdirAll(homePromptsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	homeContent := "# Home Override Secretary\nCustom user rule.\n"
	if err := os.WriteFile(filepath.Join(homePromptsDir, "secretary.md"), []byte(homeContent), 0o600); err != nil {
		t.Fatal(err)
	}
	r3 := Resolve(home, promptsDir, "secretary.md")
	if r3.Source != SourceHomeOverride || r3.Content != homeContent || r3.Path != filepath.Join(homePromptsDir, "secretary.md") {
		t.Fatalf("step 3: got %+v, want SourceHomeOverride", r3)
	}

	// 4. Whitespace-only home override must NOT blank out the prompt; falls through cleanly.
	if err := os.WriteFile(filepath.Join(homePromptsDir, "secretary.md"), []byte("   \n\t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	r4 := Resolve(home, promptsDir, "secretary.md")
	if r4.Source != SourcePromptsDir || r4.Content != dirContent {
		t.Fatalf("step 4 (empty override -> promptsDir): got %+v", r4)
	}
	r4b := Resolve(home, "", "secretary.md")
	if r4b.Source != SourceEmbedded || len(r4b.Content) < 20_000 {
		t.Fatalf("step 4b (empty override -> embedded): got source=%q len=%d", r4b.Source, len(r4b.Content))
	}

	// 5. Unknown prompt returns SourceNone / ok=false.
	if content, ok := Load(home, promptsDir, "does-not-exist.md"); ok || content != "" {
		t.Fatalf("step 5: expected not found, got ok=%v content=%q", ok, content)
	}
}

func TestFindDirSingleBinaryReturnsEmpty(t *testing.T) {
	emptyCwd := t.TempDir()
	t.Chdir(emptyCwd)

	binDir := filepath.Join(t.TempDir(), "local", "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeBin := filepath.Join(binDir, "curia")

	if got := FindDir("", fakeBin); got != "" {
		t.Fatalf("FindDir in isolated single-binary layout = %q, want empty", got)
	}

	// Env override wins when pointing to an existing directory.
	envDir := t.TempDir()
	if got := FindDir(envDir, fakeBin); got != envDir {
		t.Fatalf("FindDir with envDir = %q, want %q", got, envDir)
	}
}
