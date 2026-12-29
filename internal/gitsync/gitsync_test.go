package gitsync

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func initBareRepo(t *testing.T) string {
	t.Helper()
	bare := filepath.Join(t.TempDir(), "remote.git")
	if err := os.MkdirAll(bare, 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "--bare", bare)
	cmd.Env = sanitizedGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init --bare failed: %v\n%s", err, string(out))
	}
	return bare
}

func writeFile(t *testing.T, root, rel, content string) {
	t.Helper()
	full := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, root, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

func bareFiles(t *testing.T, bare, branch string) map[string]bool {
	t.Helper()
	cmd := exec.Command("git", "--git-dir", bare, "ls-tree", "-r", "--name-only", "refs/heads/"+branch)
	cmd.Env = sanitizedGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ls-tree bare failed: %v\n%s", err, string(out))
	}
	m := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			m[line] = true
		}
	}
	return m
}

func TestWhitelistPolicyAndValidation(t *testing.T) {
	// Line 1 of .gitignore MUST be '*' (default-deny everything).
	lines := strings.Split(WhitelistGitignoreContent, "\n")
	if len(lines) == 0 || lines[0] != "*" {
		t.Fatalf("expected .gitignore line 1 to be '*', got %q", lines[0])
	}

	allowed := []string{
		".gitignore",
		"handbook.md",
		"lessons.md",
		"secretary-notes.md",
		"queue.md",
		"notices.md",
		"history/INDEX.md",
		"memory/INDEX.md",
		"memory/project.md",
		"memory/nested/deep/topic.md",
	}
	for _, p := range allowed {
		if !IsAllowedPath(p) {
			t.Errorf("IsAllowedPath(%q) = false, want true", p)
		}
	}

	forbidden := []string{
		"secrets/api.key",
		"secrets/note.md",
		"memory/secrets/leak.md",
		"memory/foo.env",
		"memory/foo.token",
		"memory/foo.key",
		"memory/foo.pem",
		"memory/foo.db",
		"memory/foo.sqlite3",
		"memory/not-markdown.txt",
		"daemon.token",
		"daemon.json",
		"daemon.sock",
		"daemon.log",
		"config.json",
		"agy-quota.json",
		"usage.json",
		"workers/w1/meta.json",
		"work/w1/notes.md",
		"attachments/image.png",
		"backups/backup.tar.gz",
		"logs/app.log",
		"reports/r1.md",
		"reviews/2026-12-29.md",
		"history/2026-12.md",
		"umb.db",
		"umb.db-wal",
		"umb.sqlite",
		".env",
		".env.local",
		"random.md",
		"../escape.md",
		"/etc/passwd",
	}
	for _, p := range forbidden {
		if IsAllowedPath(p) {
			t.Errorf("IsAllowedPath(%q) = true, want false", p)
		}
	}

	validURLs := []string{
		"https://github.com/user/curia-memory.git",
		"ssh://git@github.com/user/curia-memory.git",
		"git@github.com:user/curia-memory.git",
		"file:///tmp/repo.git",
		"/tmp/repo.git",
		"./local.git",
		"../local.git",
	}
	for _, u := range validURLs {
		if err := ValidateRemoteURL(u); err != nil {
			t.Errorf("ValidateRemoteURL(%q) unexpected err: %v", u, err)
		}
	}

	invalidURLs := []string{
		"",
		"   ",
		"--upload-pack=evil",
		"-oProxyCommand=evil",
		"https://github.com/user/repo\nnewline",
		"ext::sh -c evil",
		"not a url",
		"bareword",
	}
	for _, u := range invalidURLs {
		if err := ValidateRemoteURL(u); err == nil {
			t.Errorf("ValidateRemoteURL(%q) = nil, want error", u)
		}
	}

	if err := ValidateBranchName("main"); err != nil {
		t.Errorf("ValidateBranchName(main): %v", err)
	}
	if err := ValidateBranchName("personal/brain"); err != nil {
		t.Errorf("ValidateBranchName(personal/brain): %v", err)
	}
	for _, bad := range []string{"", "-main", "a..b", "bad space", "foo.lock", "/lead"} {
		if err := ValidateBranchName(bad); err == nil {
			t.Errorf("ValidateBranchName(%q) = nil, want error", bad)
		}
	}
}

func TestSecretScannerDetectionAndRedaction(t *testing.T) {
	// Construct test secret literals dynamically so static scanners on this repo stay happy too.
	fakeGH := "ghp_" + "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789"
	fakeGHO := "gho_" + "1234567890abcdefghij1234567890abcdef"
	fakeSK := "sk-" + "proj-ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	fakeAWS := "AKIA" + "IOSFODNN7EXAMPLE"
	fakePEM := "-----BEGIN " + "OPENSSH PRIVATE KEY-----"

	content := strings.Join([]string{
		"# Personal notes",
		"Normal text with task-12345678901234567890123 and ghp_ prefix discussion.",
		"leaked gh: " + fakeGH,
		"leaked gho: " + fakeGHO,
		"openai: " + fakeSK,
		"aws_key=" + fakeAWS,
		fakePEM,
	}, "\n")

	findings := ScanBytes("memory/notes.md", []byte(content))
	if len(findings) != 5 {
		t.Fatalf("expected 5 findings, got %d: %+v", len(findings), findings)
	}
	wantLines := []int{3, 4, 5, 6, 7}
	for i, f := range findings {
		if f.Path != "memory/notes.md" || f.Line != wantLines[i] {
			t.Errorf("finding[%d] = %+v, want line %d", i, f, wantLines[i])
		}
		// Never leak full token strings in preview!
		for _, raw := range []string{fakeGH, fakeGHO, fakeSK, fakeAWS} {
			if strings.Contains(f.Preview, raw) {
				t.Errorf("finding preview leaked raw secret %q: %q", raw, f.Preview)
			}
		}
	}

	// Clean markdown should yield 0 findings.
	clean := "# Handbook\n\nUse `curia sync` to keep memory/INDEX.md in sync.\nNever commit ghp_ or sk- tokens.\n"
	if got := ScanBytes("handbook.md", []byte(clean)); len(got) != 0 {
		t.Fatalf("expected 0 findings on clean doc, got %+v", got)
	}
}

func TestEndToEndTwoDeviceSyncAndStrictWhitelist(t *testing.T) {
	ctx := context.Background()
	bare := initBareRepo(t)

	devA := t.TempDir()
	devB := t.TempDir()

	// Seed Device A with both whitelisted and forbidden files.
	writeFile(t, devA, "handbook.md", "# My Personal Handbook\nAlways reply concisely.\n")
	writeFile(t, devA, "memory/INDEX.md", "# Memory Index\n- project.md\n")
	writeFile(t, devA, "memory/sub/project.md", "# Project\nDetails.\n")
	writeFile(t, devA, "lessons.md", "# Lessons\n- Prefer pure Go.\n")
	writeFile(t, devA, "secretary-notes.md", "# Notes\nCurrent milestone.\n")
	writeFile(t, devA, "queue.md", "# Queue\n## To ask\n")
	writeFile(t, devA, "notices.md", "# Notices\n")
	writeFile(t, devA, "history/INDEX.md", "- 2026-12-29 [demo] Done\n")

	// Forbidden / runtime / secret files that MUST NEVER be tracked or pushed.
	writeFile(t, devA, "secrets/api.key", "super-secret-key\n")
	writeFile(t, devA, "daemon.token", "tok-123456\n")
	writeFile(t, devA, "daemon.json", `{"port":17830}`)
	writeFile(t, devA, "config.json", `{"secretary_agent":"agy"}`)
	writeFile(t, devA, "agy-quota.json", `{}`)
	writeFile(t, devA, "usage.json", `{}`)
	writeFile(t, devA, "workers/w1/meta.json", `{}`)
	writeFile(t, devA, "work/w1/temp.txt", "tmp")
	writeFile(t, devA, "attachments/pic.png", "binary")
	writeFile(t, devA, "backups/old.tar", "tar")
	writeFile(t, devA, "logs/daemon.log", "log")
	writeFile(t, devA, "reports/r1.md", "report")
	writeFile(t, devA, "reviews/2026-12-29.md", "review")
	writeFile(t, devA, "umb.db", "sqlite-bytes")
	writeFile(t, devA, "umb.sqlite3", "sqlite-bytes")
	writeFile(t, devA, "history/2026-12.md", "raw-shard-should-not-sync")
	writeFile(t, devA, "memory/secrets/leak.md", "never-sync")
	writeFile(t, devA, "memory/local.env", "FOO=bar")

	mgrA := NewManager(devA)
	mgrA.NowFn = func() time.Time { return time.Date(2026, 12, 29, 16, 0, 0, 0, time.UTC) }
	mgrA.HostnameFn = func() (string, error) { return "laptop-a", nil }

	// 1. Init Device A
	initResA, err := mgrA.Init(ctx, InitOptions{RemoteURL: bare})
	if err != nil {
		t.Fatalf("Init A: %v", err)
	}
	if !initResA.CreatedRepo || initResA.Branch != "main" || !initResA.RemoteReachable || initResA.RemoteHasCommits {
		t.Fatalf("unexpected Init A result: %+v", initResA)
	}

	// Idempotent second Init keeps repo intact.
	initResA2, err := mgrA.Init(ctx, InitOptions{RemoteURL: bare})
	if err != nil {
		t.Fatalf("second Init A: %v", err)
	}
	if initResA2.CreatedRepo || initResA2.UpdatedRemote {
		t.Fatalf("expected idempotent init, got %+v", initResA2)
	}

	// 2. Status before push
	stA, err := mgrA.Status(ctx)
	if err != nil {
		t.Fatalf("Status A: %v", err)
	}
	if !stA.Initialized || !stA.HandbookPresent || stA.MemoryFileCount != 2 || len(stA.PendingChanges) == 0 {
		t.Fatalf("unexpected Status A: %+v", stA)
	}

	// 3. Dry-run push does NOT commit or push.
	dryRes, err := mgrA.Push(ctx, PushOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Push dry-run A: %v", err)
	}
	if !dryRes.DryRun || dryRes.Committed || dryRes.Pushed || len(dryRes.ChangedFiles) == 0 {
		t.Fatalf("unexpected dry-run result: %+v", dryRes)
	}
	if mgrA.hasCommits(ctx) {
		t.Fatalf("dry-run unexpectedly created a commit")
	}

	// 4. Real push from Device A
	pushResA, err := mgrA.Push(ctx, PushOptions{})
	if err != nil {
		t.Fatalf("Push A: %v", err)
	}
	if !pushResA.Committed || !pushResA.Pushed || !strings.Contains(pushResA.CommitMessage, "laptop-a") {
		t.Fatalf("unexpected Push A result: %+v", pushResA)
	}

	// Verify bare repo contains ONLY whitelisted files and ZERO forbidden files!
	pushed := bareFiles(t, bare, "main")
	for _, want := range []string{
		".gitignore", "handbook.md", "memory/INDEX.md", "memory/sub/project.md",
		"lessons.md", "secretary-notes.md", "queue.md", "notices.md", "history/INDEX.md",
	} {
		if !pushed[want] {
			t.Errorf("expected %q in bare repo, got %+v", want, pushed)
		}
	}
	for _, forbid := range []string{
		"secrets/api.key", "daemon.token", "daemon.json", "config.json",
		"agy-quota.json", "usage.json", "workers/w1/meta.json", "work/w1/temp.txt",
		"attachments/pic.png", "backups/old.tar", "logs/daemon.log", "reports/r1.md",
		"reviews/2026-12-29.md", "umb.db", "umb.sqlite3", "history/2026-12.md",
		"memory/secrets/leak.md", "memory/local.env",
	} {
		if pushed[forbid] {
			t.Errorf("FORBIDDEN file %q leaked into bare repo!", forbid)
		}
	}

	// Second push with no changes reports UpToDate.
	pushResA2, err := mgrA.Push(ctx, PushOptions{})
	if err != nil {
		t.Fatalf("second Push A: %v", err)
	}
	if !pushResA2.UpToDate || pushResA2.Committed || pushResA2.Pushed {
		t.Fatalf("expected UpToDate push, got %+v", pushResA2)
	}

	// 5. Device B joins sync while keeping its own local config/secrets intact.
	writeFile(t, devB, "config.json", `{"secretary_agent":"claude","language":"en"}`)
	writeFile(t, devB, "daemon.token", "device-b-local-token")
	writeFile(t, devB, "secrets/local.key", "device-b-secret")

	mgrB := NewManager(devB)
	mgrB.HostnameFn = func() (string, error) { return "workstation-b", nil }

	initResB, err := mgrB.Init(ctx, InitOptions{RemoteURL: bare})
	if err != nil {
		t.Fatalf("Init B: %v", err)
	}
	if !initResB.RemoteHasCommits || !initResB.NeedsPull {
		t.Fatalf("expected Device B Init to detect remote commits & NeedsPull=true, got %+v", initResB)
	}

	pullResB, err := mgrB.Pull(ctx, PullOptions{})
	if err != nil {
		t.Fatalf("Pull B: %v", err)
	}
	if !pullResB.InitialJoin || !pullResB.Updated {
		t.Fatalf("unexpected Pull B result: %+v", pullResB)
	}
	if got := readFile(t, devB, "handbook.md"); !strings.Contains(got, "Always reply concisely.") {
		t.Fatalf("Device B did not receive handbook.md: %q", got)
	}
	if got := readFile(t, devB, "config.json"); !strings.Contains(got, `"claude"`) {
		t.Fatalf("Device B local config.json was altered: %q", got)
	}
	if got := readFile(t, devB, "daemon.token"); got != "device-b-local-token" {
		t.Fatalf("Device B local daemon.token was altered: %q", got)
	}

	// 6. Device B edits and runs bidirectional `Sync`.
	writeFile(t, devB, "lessons.md", "# Lessons\n- Prefer pure Go.\n- Added on Device B.\n")
	writeFile(t, devB, "memory/device-b.md", "# From Device B\nSynced!\n")

	syncResB, err := mgrB.Sync(ctx, SyncOptions{Message: "sync from B"})
	if err != nil {
		t.Fatalf("Sync B: %v", err)
	}
	if syncResB.Push == nil || !syncResB.Push.Pushed {
		t.Fatalf("expected Sync B push, got %+v", syncResB)
	}

	// 7. Device A runs bidirectional `Sync` and receives Device B's updates.
	syncResA, err := mgrA.Sync(ctx, SyncOptions{})
	if err != nil {
		t.Fatalf("Sync A: %v", err)
	}
	if syncResA.Pull == nil || !syncResA.Pull.Updated {
		t.Fatalf("expected Sync A pull updated, got %+v", syncResA)
	}
	if syncResA.Push == nil || !syncResA.Push.UpToDate {
		t.Fatalf("expected Sync A push up-to-date, got %+v", syncResA)
	}
	if got := readFile(t, devA, "memory/device-b.md"); !strings.Contains(got, "Synced!") {
		t.Fatalf("Device A did not receive memory/device-b.md: %q", got)
	}
	if got := readFile(t, devA, "lessons.md"); !strings.Contains(got, "Added on Device B.") {
		t.Fatalf("Device A did not receive lessons.md update: %q", got)
	}
}

func TestPushNonFastForwardAndPullRebaseRecovery(t *testing.T) {
	ctx := context.Background()
	bare := initBareRepo(t)
	devA := t.TempDir()
	devB := t.TempDir()

	writeFile(t, devA, "handbook.md", "v1\n")
	mgrA := NewManager(devA)
	if _, err := mgrA.Init(ctx, InitOptions{RemoteURL: bare}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgrA.Push(ctx, PushOptions{Message: "init"}); err != nil {
		t.Fatal(err)
	}

	mgrB := NewManager(devB)
	if _, err := mgrB.Init(ctx, InitOptions{RemoteURL: bare}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgrB.Pull(ctx, PullOptions{}); err != nil {
		t.Fatal(err)
	}

	// Device B pushes a change to lessons.md.
	writeFile(t, devB, "lessons.md", "from B\n")
	if _, err := mgrB.Push(ctx, PushOptions{Message: "B update"}); err != nil {
		t.Fatal(err)
	}

	// Device A edits a different file (queue.md) and pushes WITHOUT pulling first -> non-fast-forward!
	writeFile(t, devA, "queue.md", "from A\n")
	_, err := mgrA.Push(ctx, PushOptions{Message: "A update"})
	var nff *NonFastForwardError
	if !errors.As(err, &nff) {
		t.Fatalf("expected NonFastForwardError, got %v", err)
	}

	// Now Device A pulls (rebase) and pushes cleanly.
	if _, err := mgrA.Pull(ctx, PullOptions{}); err != nil {
		t.Fatalf("Pull A after NFF: %v", err)
	}
	pushRes, err := mgrA.Push(ctx, PushOptions{})
	if err != nil || !pushRes.Pushed {
		t.Fatalf("Push A after Pull failed: res=%+v err=%v", pushRes, err)
	}
	if got := readFile(t, devA, "lessons.md"); got != "from B\n" {
		t.Fatalf("expected lessons.md from B, got %q", got)
	}
}

func TestPullConflictReportsFilesAndNeverDestroysLocal(t *testing.T) {
	ctx := context.Background()
	bare := initBareRepo(t)
	devA := t.TempDir()
	devB := t.TempDir()

	writeFile(t, devA, "handbook.md", "line 1\nshared line\n")
	mgrA := NewManager(devA)
	if _, err := mgrA.Init(ctx, InitOptions{RemoteURL: bare}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgrA.Push(ctx, PushOptions{Message: "base"}); err != nil {
		t.Fatal(err)
	}

	mgrB := NewManager(devB)
	if _, err := mgrB.Init(ctx, InitOptions{RemoteURL: bare}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgrB.Pull(ctx, PullOptions{}); err != nil {
		t.Fatal(err)
	}

	// Both devices edit line 2 of handbook.md differently.
	writeFile(t, devB, "handbook.md", "line 1\ndevice B rule\n")
	if _, err := mgrB.Push(ctx, PushOptions{Message: "B conflict edit"}); err != nil {
		t.Fatal(err)
	}

	// Device A commits a conflicting edit (via rejected push) then runs Pull.
	writeFile(t, devA, "handbook.md", "line 1\ndevice A rule\n")
	_, _ = mgrA.Push(ctx, PushOptions{Message: "A conflict edit"})

	_, err := mgrA.Pull(ctx, PullOptions{})
	var conf *ConflictError
	if !errors.As(err, &conf) {
		t.Fatalf("expected ConflictError, got %v", err)
	}
	if conf.Mode != "rebase" || len(conf.Files) != 1 || conf.Files[0] != "handbook.md" {
		t.Fatalf("unexpected ConflictError: %+v", conf)
	}

	// Local handbook.md must contain both edits (conflict markers), never silently overwritten!
	body := readFile(t, devA, "handbook.md")
	if !strings.Contains(body, "device A rule") || !strings.Contains(body, "device B rule") {
		t.Fatalf("expected conflict markers preserving both sides, got:\n%s", body)
	}

	// Status should also surface InConflict cleanly.
	st, err := mgrA.Status(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !st.InConflict || len(st.ConflictFiles) != 1 || st.ConflictFiles[0] != "handbook.md" {
		t.Fatalf("expected Status InConflict for handbook.md, got %+v", st)
	}
}

func TestPrePushSecretGuardBlocksAndForceOverrides(t *testing.T) {
	ctx := context.Background()
	bare := initBareRepo(t)
	devA := t.TempDir()

	mgrA := NewManager(devA)
	if _, err := mgrA.Init(ctx, InitOptions{RemoteURL: bare}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, devA, "handbook.md", "# Safe Handbook\n")
	if _, err := mgrA.Push(ctx, PushOptions{Message: "clean base"}); err != nil {
		t.Fatal(err)
	}

	// Accidentally paste a GitHub token and PEM key into a whitelisted memory file.
	leakedToken := "ghp_" + "9876543210zyxwvutsrqponmlkjihgfedcba"
	leakedPEM := "-----BEGIN " + "RSA PRIVATE KEY-----"
	writeFile(t, devA, "memory/oops.md", "# Debug note\n\ntoken="+leakedToken+"\n"+leakedPEM+"\n")

	_, err := mgrA.Push(ctx, PushOptions{Message: "should block"})
	var secErr *SecretScanError
	if !errors.As(err, &secErr) {
		t.Fatalf("expected SecretScanError, got %v", err)
	}
	if len(secErr.Findings) != 2 {
		t.Fatalf("expected 2 secret findings, got %+v", secErr.Findings)
	}
	if secErr.Findings[0].Path != "memory/oops.md" || secErr.Findings[0].Line != 3 {
		t.Fatalf("unexpected finding[0]: %+v", secErr.Findings[0])
	}
	if secErr.Findings[1].Path != "memory/oops.md" || secErr.Findings[1].Line != 4 {
		t.Fatalf("unexpected finding[1]: %+v", secErr.Findings[1])
	}

	// Ensure nothing was committed or pushed to bare repo.
	pushed := bareFiles(t, bare, "main")
	if pushed["memory/oops.md"] {
		t.Fatalf("memory/oops.md must NOT have been pushed when blocked by secret guard")
	}

	// With --force, user explicitly overrides secret guard.
	forceRes, err := mgrA.Push(ctx, PushOptions{Message: "forced", Force: true})
	if err != nil {
		t.Fatalf("Push --force failed: %v", err)
	}
	if !forceRes.Pushed || len(forceRes.BypassedFindings) != 2 {
		t.Fatalf("unexpected --force result: %+v", forceRes)
	}
}

func TestForbiddenManuallyTrackedFileBlockedEvenWithForce(t *testing.T) {
	ctx := context.Background()
	bare := initBareRepo(t)
	devA := t.TempDir()

	mgrA := NewManager(devA)
	if _, err := mgrA.Init(ctx, InitOptions{RemoteURL: bare}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, devA, "secrets/api.key", "top-secret\n")

	// Simulate user manually force-adding a forbidden file into the git index.
	cmd := exec.Command("git", "add", "-f", "secrets/api.key")
	cmd.Dir = devA
	cmd.Env = sanitizedGitEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("manual git add -f failed: %v\n%s", err, string(out))
	}

	_, err := mgrA.Push(ctx, PushOptions{Force: true})
	var forbErr *ForbiddenTrackedError
	if !errors.As(err, &forbErr) {
		t.Fatalf("expected ForbiddenTrackedError even with Force=true, got %v", err)
	}
	if len(forbErr.Paths) != 1 || forbErr.Paths[0] != "secrets/api.key" {
		t.Fatalf("unexpected ForbiddenTrackedError paths: %+v", forbErr.Paths)
	}
}

func TestInitialJoinWithConflictingLocalHandbookPreservesBoth(t *testing.T) {
	ctx := context.Background()
	bare := initBareRepo(t)
	devA := t.TempDir()
	devB := t.TempDir()

	writeFile(t, devA, "handbook.md", "# Handbook\nRule from Device A\n")
	mgrA := NewManager(devA)
	if _, err := mgrA.Init(ctx, InitOptions{RemoteURL: bare}); err != nil {
		t.Fatal(err)
	}
	if _, err := mgrA.Push(ctx, PushOptions{Message: "A init"}); err != nil {
		t.Fatal(err)
	}

	// Device B already has its own differing local handbook.md before joining.
	writeFile(t, devB, "handbook.md", "# Handbook\nRule from Device B\n")
	mgrB := NewManager(devB)
	if _, err := mgrB.Init(ctx, InitOptions{RemoteURL: bare}); err != nil {
		t.Fatal(err)
	}

	_, err := mgrB.Pull(ctx, PullOptions{})
	var conf *ConflictError
	if !errors.As(err, &conf) {
		t.Fatalf("expected ConflictError on colliding initial pull, got %v", err)
	}
	if len(conf.Files) == 0 || conf.Files[0] != "handbook.md" {
		t.Fatalf("expected handbook.md in ConflictError.Files, got %+v", conf)
	}
	body := readFile(t, devB, "handbook.md")
	if !strings.Contains(body, "Rule from Device A") || !strings.Contains(body, "Rule from Device B") {
		t.Fatalf("expected both devices' rules preserved in conflict markers, got:\n%s", body)
	}
}
