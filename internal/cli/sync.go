package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/curia-work/curia/internal/config"
	"github.com/curia-work/curia/internal/gitsync"
)

const syncHelpText = `usage: curia sync [action] [options]

Sync personal handbook, long-term memory, lessons, notes, and queues across devices
using your own private Git repository (strict whitelist; secrets and runtime state
are never synced).

Actions:
  (none)                                   bidirectional sync (pull then push), or onboarding guide if uninitialized
  init <remote-url> [--branch main]        initialize or update private Git sync repo in $CURIA_HOME
  status [--json]                          show sync remote, branch, ahead/behind, pending changes, and whitelist overview
  push [-m MSG] [--dry-run] [--force]      stage whitelisted changes, run secret guard, commit, and push
  pull [--rebase|--no-rebase]              safely fetch and integrate remote updates (default: --rebase --autostash)

Synced whitelist:
  handbook.md, memory/**/*.md (incl. INDEX.md), lessons.md, secretary-notes.md,
  queue.md, notices.md, history/INDEX.md, .gitignore

Always excluded:
  secrets/, *.env, *.token, *.key, *.pem, config.json, daemon.*, agy-quota.json,
  usage.json, workers/, work/, attachments/, backups/, logs/, reports/, reviews/, *.db, *.sqlite*
`

func runSync(args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "-h", "--help", "help":
			fmt.Print(syncHelpText)
			return 0
		case "init":
			return runSyncInit(args[1:])
		case "status":
			return runSyncStatus(args[1:])
		case "push":
			return runSyncPush(args[1:])
		case "pull":
			return runSyncPull(args[1:])
		default:
			if !strings.HasPrefix(args[0], "-") {
				fmt.Fprintf(os.Stderr, "sync: unknown action %q (expected init|status|push|pull)\n", args[0])
				return 2
			}
		}
	}
	return runSyncBidirectional(args)
}

func runSyncInit(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"json": true},
		map[string]bool{"branch": true},
		map[string]string{"-b": "branch"},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sync init: %v\n", err)
		return 2
	}
	if pa.bools["help"] || len(pa.pos) == 0 {
		fmt.Println("usage: curia sync init <remote-url> [--branch main] [--json]")
		if pa.bools["help"] {
			return 0
		}
		return 2
	}
	if len(pa.pos) > 1 {
		fmt.Fprintf(os.Stderr, "sync init: unexpected extra argument %q\n", pa.pos[1])
		return 2
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	mgr := gitsync.NewManager(home)

	res, err := mgr.Init(context.Background(), gitsync.InitOptions{
		RemoteURL: pa.pos[0],
		Branch:    pa.values["branch"],
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "sync init: %v\n", err)
		return 1
	}
	if pa.bools["json"] {
		printSyncJSON(res)
		return 0
	}

	if res.CreatedRepo {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("已初始化私有 Git 同步仓库：%s（分支：%s）", res.Home, res.Branch),
			fmt.Sprintf("Initialized private Git sync repo in %s (branch: %s)", res.Home, res.Branch),
		))
	} else {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("已更新私有 Git 同步配置：%s（分支：%s）", res.Home, res.Branch),
			fmt.Sprintf("Updated private Git sync config in %s (branch: %s)", res.Home, res.Branch),
		))
	}
	fmt.Printf("  remote: %s\n", res.RemoteURL)
	fmt.Println(cfg.Tr(
		"  策略:   严格白名单 .gitignore（首行 * 默认全忽略，仅同步工作手册/记忆/教训/笔记/队列/历史索引）",
		"  policy: strict whitelist .gitignore (line 1 '*' default-deny; handbook/memory/lessons/notes/queues/history index only)",
	))
	if res.RemoteWarning != "" {
		fmt.Fprintf(os.Stderr, cfg.Tr(
			"警告：暂时无法连接远端（%s）；请检查网络或 SSH/HTTPS 凭据后再执行同步。\n",
			"Warning: could not reach remote (%s); verify network or SSH/HTTPS credentials before syncing.\n",
		), res.RemoteWarning)
	}
	if res.NeedsPull {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("提示：远端分支 %q 已有提交，本地尚无提交。请先运行 `curia sync pull` 安全拉取远端数据，避免覆盖。", res.Branch),
			fmt.Sprintf("Hint: remote branch %q already has commits while local has none. Run `curia sync pull` first to fetch existing data safely.", res.Branch),
		))
	} else if !res.HasLocalCommits {
		fmt.Println(cfg.Tr(
			"下一步：运行 `curia sync push` 推送首次同步，或运行 `curia sync` 一键双向同步。",
			"Next: run `curia sync push` for the initial push, or `curia sync` for bidirectional sync.",
		))
	}
	return 0
}

func runSyncStatus(args []string) int {
	pa, err := parseFlexArgs(args, map[string]bool{"json": true}, nil, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sync status: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia sync status [--json]")
		return 0
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	mgr := gitsync.NewManager(home)

	st, err := mgr.Status(context.Background())
	if err != nil {
		fmt.Fprintf(os.Stderr, "sync status: %v\n", err)
		return 1
	}
	if pa.bools["json"] {
		printSyncJSON(st)
		return 0
	}
	if !st.Initialized {
		printSyncOnboarding(cfg, home, st)
		return 0
	}

	fmt.Printf("sync: %s\n", st.Home)
	fmt.Printf("  remote:   %s\n", st.RemoteURL)
	fmt.Printf("  branch:   %s\n", st.Branch)
	if st.HasRemoteBranch {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("  提交差异: 领先远端 %d，落后远端 %d", st.Ahead, st.Behind),
			fmt.Sprintf("  commits:  ahead %d, behind %d", st.Ahead, st.Behind),
		))
	} else if st.HasLocalCommits {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("  提交差异: 本地有 %d 个未推送提交（远端分支尚未建立）", st.Ahead),
			fmt.Sprintf("  commits:  %d local commit(s) not yet pushed (remote branch not created)", st.Ahead),
		))
	} else {
		fmt.Println(cfg.Tr(
			"  提交差异: 尚无本地提交",
			"  commits:  no local commits yet",
		))
	}

	if st.InConflict {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("  冲突状态: 进行中（%s），冲突文件：%s", st.ConflictMode, strings.Join(st.ConflictFiles, ", ")),
			fmt.Sprintf("  conflict: active (%s) in %s", st.ConflictMode, strings.Join(st.ConflictFiles, ", ")),
		))
	}
	if len(st.ForbiddenTracked) > 0 {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("  安全告警: 发现非白名单/禁止路径被 Git 跟踪：%s", strings.Join(st.ForbiddenTracked, ", ")),
			fmt.Sprintf("  WARNING:  forbidden/non-whitelist paths tracked in git: %s", strings.Join(st.ForbiddenTracked, ", ")),
		))
	}

	if len(st.PendingChanges) == 0 {
		fmt.Println(cfg.Tr("  待同步改动: 无（工作区干净）", "  pending:  none (clean)"))
	} else {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("  待同步改动（%d 个文件）：", len(st.PendingChanges)),
			fmt.Sprintf("  pending changes (%d file(s)):", len(st.PendingChanges)),
		))
		for _, ch := range st.PendingChanges {
			fmt.Printf("    %s  %s\n", ch.Status, ch.Path)
		}
	}

	hbNote := cfg.Tr("未创建", "not present")
	if st.HandbookPresent {
		hbNote = cfg.Tr("已启用（自动加载，优先于通用默认值）", "active (auto-loaded, overrides defaults)")
	}
	fmt.Println(cfg.Tr(
		fmt.Sprintf("  白名单概况: 共 %d 个文件（memory/*.md: %d，handbook.md: %s）", len(st.WhitelistFiles), st.MemoryFileCount, hbNote),
		fmt.Sprintf("  whitelist: %d file(s) (memory/*.md: %d, handbook.md: %s)", len(st.WhitelistFiles), st.MemoryFileCount, hbNote),
	))
	for _, f := range st.WhitelistFiles {
		fmt.Printf("    %-32s %s\n", f.Path, formatSyncBytes(f.Size))
	}
	return 0
}

func runSyncPush(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"dry-run": true, "force": true, "json": true},
		map[string]bool{"message": true},
		map[string]string{"-m": "message", "-n": "dry-run", "-f": "force"},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sync push: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia sync push [-m \"message\"] [--dry-run] [--force] [--json]")
		return 0
	}

	home := config.DefaultHome()
	cfg := config.Load(home)
	mgr := gitsync.NewManager(home)

	res, err := mgr.Push(context.Background(), gitsync.PushOptions{
		Message: pa.values["message"],
		DryRun:  pa.bools["dry-run"],
		Force:   pa.bools["force"],
	})
	if err != nil {
		if pa.bools["json"] {
			printSyncErrorJSON(err)
			return 1
		}
		printSyncError(cfg, "sync push", err)
		return 1
	}
	if pa.bools["json"] {
		printSyncJSON(res)
		return 0
	}
	printPushResult(cfg, res)
	return 0
}

func runSyncPull(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"rebase": true, "no-rebase": true, "json": true},
		nil,
		nil,
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sync pull: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Println("usage: curia sync pull [--rebase|--no-rebase] [--json]")
		return 0
	}
	if pa.bools["rebase"] && pa.bools["no-rebase"] {
		fmt.Fprintln(os.Stderr, "sync pull: cannot combine --rebase and --no-rebase")
		return 2
	}

	useRebase := !pa.bools["no-rebase"]
	home := config.DefaultHome()
	cfg := config.Load(home)
	mgr := gitsync.NewManager(home)

	res, err := mgr.Pull(context.Background(), gitsync.PullOptions{Rebase: &useRebase})
	if err != nil {
		if pa.bools["json"] {
			printSyncErrorJSON(err)
			return 1
		}
		printSyncError(cfg, "sync pull", err)
		return 1
	}
	if pa.bools["json"] {
		printSyncJSON(res)
		return 0
	}
	printPullResult(cfg, res)
	return 0
}

func runSyncBidirectional(args []string) int {
	pa, err := parseFlexArgs(args,
		map[string]bool{"dry-run": true, "force": true, "rebase": true, "no-rebase": true, "json": true},
		map[string]bool{"message": true},
		map[string]string{"-m": "message", "-n": "dry-run", "-f": "force"},
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "sync: %v\n", err)
		return 2
	}
	if pa.bools["help"] {
		fmt.Print(syncHelpText)
		return 0
	}
	if pa.bools["rebase"] && pa.bools["no-rebase"] {
		fmt.Fprintln(os.Stderr, "sync: cannot combine --rebase and --no-rebase")
		return 2
	}

	home := config.DefaultHome()
	cfg := config.Load(home)

	if pa.bools["dry-run"] {
		err := errors.New(cfg.Tr(
			"`--dry-run` 仅支持 `curia sync push --dry-run`（双向 `curia sync` 会先执行 pull 修改工作区，不支持 dry-run）。",
			"--dry-run is only supported for `curia sync push --dry-run` (bidirectional `curia sync` pulls into the working tree and cannot dry-run).",
		))
		if pa.bools["json"] {
			printSyncErrorJSON(err)
			return 2
		}
		fmt.Fprintf(os.Stderr, "sync: %v\n", err)
		return 2
	}

	mgr := gitsync.NewManager(home)

	if !mgr.IsInitialized(context.Background()) {
		st, _ := mgr.Status(context.Background())
		if pa.bools["json"] {
			printSyncJSON(st)
			return 0
		}
		printSyncOnboarding(cfg, home, st)
		return 0
	}

	useRebase := !pa.bools["no-rebase"]
	res, err := mgr.Sync(context.Background(), gitsync.SyncOptions{
		Message: pa.values["message"],
		DryRun:  pa.bools["dry-run"],
		Force:   pa.bools["force"],
		Rebase:  &useRebase,
	})
	if err != nil {
		if pa.bools["json"] {
			printSyncErrorJSON(err)
			return 1
		}
		if res != nil && res.Pull != nil && !res.Pull.UpToDate {
			printPullResult(cfg, res.Pull)
		}
		printSyncError(cfg, "sync", err)
		return 1
	}
	if pa.bools["json"] {
		printSyncJSON(res)
		return 0
	}
	if res.Pull != nil {
		printPullResult(cfg, res.Pull)
	}
	if res.Push != nil {
		printPushResult(cfg, res.Push)
	}
	return 0
}

func printSyncOnboarding(cfg *config.Config, home string, st *gitsync.StatusResult) {
	if cfg.IsZh() {
		fmt.Printf("Curia 尚未配置私有 Git 同步（目录：%s）。\n\n", home)
		fmt.Println("快速上手（3 步）：")
		fmt.Println("  1. 在你的 GitHub / GitLab / 自建 Git 上创建一个**私有仓库**（例如 curia-memory）")
		fmt.Println("  2. 初始化同步：curia sync init git@github.com:<you>/curia-memory.git")
		fmt.Println("  3. 先预演再同步：curia sync push --dry-run && curia sync")
		fmt.Println()
		fmt.Println("同步范围（严格白名单，默认忽略一切）：")
		fmt.Println("  ✓ 同步：handbook.md、memory/**/*.md、lessons.md、secretary-notes.md、queue.md、notices.md、history/INDEX.md")
		fmt.Println("  ✗ 绝不同步：secrets/、*.env、*.token、*.key、*.pem、config.json、daemon.*、workers/、attachments/、*.db")
	} else {
		fmt.Printf("Curia private Git sync is not initialized yet (%s).\n\n", home)
		fmt.Println("Quick start (3 steps):")
		fmt.Println("  1. Create a **private** Git repository (e.g. curia-memory on GitHub/GitLab/self-hosted)")
		fmt.Println("  2. Initialize sync: curia sync init git@github.com:<you>/curia-memory.git")
		fmt.Println("  3. Preview & sync:  curia sync push --dry-run && curia sync")
		fmt.Println()
		fmt.Println("Sync scope (strict whitelist; everything else ignored by default):")
		fmt.Println("  + Synced: handbook.md, memory/**/*.md, lessons.md, secretary-notes.md, queue.md, notices.md, history/INDEX.md")
		fmt.Println("  - Never synced: secrets/, *.env, *.token, *.key, *.pem, config.json, daemon.*, workers/, attachments/, *.db")
	}
	if st != nil && len(st.WhitelistFiles) > 0 {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("\n当前本地已有 %d 个可同步白名单文件。", len(st.WhitelistFiles)),
			fmt.Sprintf("\nDetected %d local whitelisted file(s) ready to sync.", len(st.WhitelistFiles)),
		))
	}
}

func printPullResult(cfg *config.Config, res *gitsync.PullResult) {
	if res.RemoteEmpty {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("拉取完成：远端分支 %q 尚为空，无需拉取。", res.Branch),
			fmt.Sprintf("pull: remote branch %q is empty; nothing to pull.", res.Branch),
		))
		return
	}
	if res.InitialJoin {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("已从远端拉取初始数据（分支 %s @ %s）。", res.Branch, res.AfterHash),
			fmt.Sprintf("pull: synced initial data from remote (branch %s @ %s).", res.Branch, res.AfterHash),
		))
		return
	}
	if res.UpToDate {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("拉取完成：本地已是最新（%s @ %s）。", res.Branch, res.AfterHash),
			fmt.Sprintf("pull: already up to date (%s @ %s).", res.Branch, res.AfterHash),
		))
		return
	}
	fmt.Println(cfg.Tr(
		fmt.Sprintf("已拉取远端更新（%s: %s → %s）。", res.Branch, res.BeforeHash, res.AfterHash),
		fmt.Sprintf("pull: updated %s (%s -> %s).", res.Branch, res.BeforeHash, res.AfterHash),
	))
}

func printPushResult(cfg *config.Config, res *gitsync.PushResult) {
	if len(res.BypassedFindings) > 0 {
		fmt.Fprintf(os.Stderr, cfg.Tr(
			"警告：已通过 --force 跳过 %d 条敏感信息检测告警！\n",
			"Warning: bypassed %d secret-guard finding(s) due to --force.\n",
		), len(res.BypassedFindings))
	}
	if len(res.BypassedSizes) > 0 {
		fmt.Fprintf(os.Stderr, cfg.Tr(
			"警告：已通过 --force 跳过 %d 个超大文件告警！\n",
			"Warning: bypassed %d oversized-file warning(s) due to --force.\n",
		), len(res.BypassedSizes))
	}
	if res.DryRun {
		if res.UpToDate {
			fmt.Println(cfg.Tr(
				"预演（--dry-run）：已是最新，没有需要提交或推送的改动。",
				"dry-run: already up to date; nothing to commit or push.",
			))
			return
		}
		fmt.Println(cfg.Tr(
			fmt.Sprintf("预演（--dry-run）：分支 %s 将提交 %d 个文件（另有 %d 个未推送提交）：", res.Branch, len(res.ChangedFiles), res.AheadCommits),
			fmt.Sprintf("dry-run: branch %s would commit %d file(s) (%d unpushed commit(s)):", res.Branch, len(res.ChangedFiles), res.AheadCommits),
		))
		for _, ch := range res.ChangedFiles {
			fmt.Printf("  %s  %s\n", ch.Status, ch.Path)
		}
		return
	}
	if res.UpToDate {
		fmt.Println(cfg.Tr("推送跳过：已是最新，没有需要同步的改动。", "push: already up to date; no changes to sync."))
		return
	}
	if res.Committed {
		fmt.Println(cfg.Tr(
			fmt.Sprintf("已提交并推送到远端（%s @ %s，共 %d 个文件）：%s", res.Branch, res.CommitHash, len(res.ChangedFiles), res.CommitMessage),
			fmt.Sprintf("pushed %s @ %s (%d file(s)): %s", res.Branch, res.CommitHash, len(res.ChangedFiles), res.CommitMessage),
		))
		return
	}
	fmt.Println(cfg.Tr(
		fmt.Sprintf("已将本地提交推送到远端（%s @ %s）。", res.Branch, res.CommitHash),
		fmt.Sprintf("pushed local commits to remote (%s @ %s).", res.Branch, res.CommitHash),
	))
}

func printSyncError(cfg *config.Config, prefix string, err error) {
	var notInit *gitsync.NotInitializedError
	if errors.As(err, &notInit) {
		fmt.Fprintln(os.Stderr, cfg.Tr(
			fmt.Sprintf("%s: 尚未初始化同步仓库（%s），请先运行 `curia sync init <remote-url>`。", prefix, notInit.Home),
			fmt.Sprintf("%s: sync not initialized in %s; run `curia sync init <remote-url>` first.", prefix, notInit.Home),
		))
		return
	}

	var forbidden *gitsync.ForbiddenTrackedError
	if errors.As(err, &forbidden) {
		if forbidden.Reason != "" {
			fmt.Fprintln(os.Stderr, cfg.Tr(
				fmt.Sprintf("%s: 安全拦截（%s）——拒绝同步以下路径：", prefix, forbidden.Reason),
				fmt.Sprintf("%s: security block (%s) — refusing to sync:", prefix, forbidden.Reason),
			))
		} else {
			fmt.Fprintln(os.Stderr, cfg.Tr(
				fmt.Sprintf("%s: 安全拦截——以下非白名单/敏感路径已被 Git 跟踪或暂存，拒绝推送：", prefix),
				fmt.Sprintf("%s: security block — forbidden/non-whitelist paths are tracked or staged in git:", prefix),
			))
		}
		for _, p := range forbidden.Paths {
			fmt.Fprintf(os.Stderr, "  - %s\n", p)
		}
		if strings.Contains(strings.ToLower(forbidden.Reason), "symlink") {
			fmt.Fprintln(os.Stderr, cfg.Tr(
				"符号链接（symlink / mode 120000）被永久禁止同步（即使使用 --force 也不可绕过）。请移除符号链接或改用普通文件后重试。",
				"Symlinks (mode 120000) are permanently blocked from sync (cannot be bypassed with --force). Remove or replace the symlink(s) with regular files and retry.",
			))
		} else {
			fmt.Fprintf(os.Stderr, cfg.Tr(
				"请先取消跟踪（不会删除本地文件）：\n  git -C %s rm --cached %s\n",
				"Untrack them first (keeps local files intact):\n  git -C %s rm --cached %s\n",
			), forbidden.Home, strings.Join(forbidden.Paths, " "))
		}
		return
	}

	var secretErr *gitsync.SecretScanError
	if errors.As(err, &secretErr) {
		fmt.Fprintln(os.Stderr, cfg.Tr(
			fmt.Sprintf("%s: 推送前密钥防呆检测命中 %d 处疑似敏感信息，已中止提交/推送：", prefix, len(secretErr.Findings)),
			fmt.Sprintf("%s: pre-push secret guard found %d potential secret(s); push aborted:", prefix, len(secretErr.Findings)),
		))
		for _, f := range secretErr.Findings {
			if f.Commit != "" {
				fmt.Fprintf(os.Stderr, "  - %s:%d (commit %s) [%s] %s\n", f.Path, f.Line, f.Commit, f.Rule, f.Preview)
			} else {
				fmt.Fprintf(os.Stderr, "  - %s:%d [%s] %s\n", f.Path, f.Line, f.Rule, f.Preview)
			}
		}
		fmt.Fprintln(os.Stderr, cfg.Tr(
			"请先清理上述敏感内容（若存在于未推送的历史提交，需改写该提交）后重试；若确认是误报，可显式使用 `curia sync push --force` 跳过。",
			"Remove the sensitive content (and rewrite any unpushed commit containing it) and retry; if confirmed a false positive, pass `--force` to override.",
		))
		return
	}

	var sizeErr *gitsync.OversizedFileError
	if errors.As(err, &sizeErr) {
		fmt.Fprintln(os.Stderr, cfg.Tr(
			fmt.Sprintf("%s: 以下文件超过单文件同步大小限制（%s），已中止提交：", prefix, formatSyncBytes(gitsync.MaxSyncedFileBytes)),
			fmt.Sprintf("%s: file(s) exceed single-file sync limit (%s); commit aborted:", prefix, formatSyncBytes(gitsync.MaxSyncedFileBytes)),
		))
		for _, f := range sizeErr.Files {
			fmt.Fprintf(os.Stderr, "  - %s (%s)\n", f.Path, formatSyncBytes(f.Size))
		}
		fmt.Fprintln(os.Stderr, cfg.Tr(
			"请先精简文件或确认必要时使用 `curia sync push --force` 跳过。",
			"Trim the file or pass `--force` if intentionally syncing a large file.",
		))
		return
	}

	var nff *gitsync.NonFastForwardError
	if errors.As(err, &nff) {
		fmt.Fprintln(os.Stderr, cfg.Tr(
			fmt.Sprintf("%s: 远端分支 %q 有更新（non-fast-forward），推送被拒绝。请先执行 `curia sync pull`，再执行 `curia sync push`。", prefix, nff.Branch),
			fmt.Sprintf("%s: remote branch %q has newer commits (non-fast-forward). Run `curia sync pull` first, then `curia sync push`.", prefix, nff.Branch),
		))
		return
	}

	var conf *gitsync.ConflictError
	if errors.As(err, &conf) {
		fmt.Fprintln(os.Stderr, cfg.Tr(
			fmt.Sprintf("%s: 拉取合并时存在冲突（模式：%s），未静默覆盖任何本地文件！", prefix, conf.Mode),
			fmt.Sprintf("%s: conflict during sync (%s); no local files were silently overwritten!", prefix, conf.Mode),
		))
		if len(conf.Files) > 0 {
			fmt.Fprintln(os.Stderr, cfg.Tr("冲突文件：", "Conflicted files:"))
			for _, f := range conf.Files {
				fmt.Fprintf(os.Stderr, "  - %s\n", f)
			}
		}
		switch conf.Mode {
		case "rebase":
			fmt.Fprintf(os.Stderr, cfg.Tr(
				"解决步骤：\n  1. 手动编辑冲突文件并保存\n  2. git -C %s add <文件> && git -C %s rebase --continue\n回退本次拉取：\n  git -C %s rebase --abort\n",
				"To resolve:\n  1. Edit and save the conflicted file(s)\n  2. git -C %s add <files> && git -C %s rebase --continue\nTo abort and roll back:\n  git -C %s rebase --abort\n",
			), conf.Home, conf.Home, conf.Home)
		case "merge":
			fmt.Fprintf(os.Stderr, cfg.Tr(
				"解决步骤：\n  1. 手动编辑冲突文件并保存\n  2. git -C %s add <文件> && git -C %s commit\n回退本次合并：\n  git -C %s merge --abort\n",
				"To resolve:\n  1. Edit and save the conflicted file(s)\n  2. git -C %s add <files> && git -C %s commit\nTo abort and roll back:\n  git -C %s merge --abort\n",
			), conf.Home, conf.Home, conf.Home)
		case "autostash":
			fmt.Fprintf(os.Stderr, cfg.Tr(
				"解决步骤（autostash 恢复冲突）：\n  1. 手动编辑冲突文件解决冲突标记并保存\n  2. 标记冲突已解决：git -C %s add <文件>\n  3. 检查备份：git -C %s stash list（确认无误后可 git -C %s stash drop）\n",
				"To resolve (autostash apply conflict):\n  1. Edit conflicted file(s) to resolve conflict markers\n  2. Mark resolved: git -C %s add <files>\n  3. Original local diff is preserved in `git -C %s stash list` (drop with `git -C %s stash drop` once resolved)\n",
			), conf.Home, conf.Home, conf.Home)
		default:
			fmt.Fprintf(os.Stderr, cfg.Tr(
				"本地未跟踪文件与远端同名文件冲突，请先备份/合并后重试：\n  %s\n",
				"Untracked local file(s) collide with incoming remote files; back up or merge them before retrying:\n  %s\n",
			), conf.Detail)
		}
		return
	}

	fmt.Fprintf(os.Stderr, "%s: %v\n", prefix, err)
}

func printSyncJSON(v any) {
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func printSyncErrorJSON(err error) {
	payload := map[string]any{
		"ok":    false,
		"error": err.Error(),
	}
	var secretErr *gitsync.SecretScanError
	if errors.As(err, &secretErr) {
		payload["code"] = "secret_guard"
		payload["findings"] = secretErr.Findings
	}
	var sizeErr *gitsync.OversizedFileError
	if errors.As(err, &sizeErr) {
		payload["code"] = "oversized_file"
		payload["files"] = sizeErr.Files
		payload["max_bytes"] = gitsync.MaxSyncedFileBytes
	}
	var forbidden *gitsync.ForbiddenTrackedError
	if errors.As(err, &forbidden) {
		payload["code"] = "forbidden_tracked"
		payload["paths"] = forbidden.Paths
		if forbidden.Reason != "" {
			payload["reason"] = forbidden.Reason
		}
	}
	var conf *gitsync.ConflictError
	if errors.As(err, &conf) {
		payload["code"] = "conflict"
		payload["mode"] = conf.Mode
		payload["files"] = conf.Files
	}
	var nff *gitsync.NonFastForwardError
	if errors.As(err, &nff) {
		payload["code"] = "non_fast_forward"
		payload["branch"] = nff.Branch
	}
	var notInit *gitsync.NotInitializedError
	if errors.As(err, &notInit) {
		payload["code"] = "not_initialized"
	}
	printSyncJSON(payload)
}

func formatSyncBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/float64(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(n)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", n)
	}
}
