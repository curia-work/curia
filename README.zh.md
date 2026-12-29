# Curia

[English](README.md) | 中文 | [curia.work](https://curia.work) | [GitHub](https://github.com/curia-work/curia)

运行在 tmux 里的 Agent 秘书 —— **纯 Go 单一静态二进制（`CGO_ENABLED=0`）**，**零 Python 运行时依赖**，内置统一 HTTP/WS/UDS 守护进程与零 Electron Workbench Web/PWA 工作台。

你只跟秘书说话；它把活派给 subagent 或独立 tmux 窗口里的本地 / 远端 SSH worker，收汇报、做总结、只在需要你时打断你，并沉淀可跨月追溯的历史与记忆。详细架构设计见 [DESIGN.md](DESIGN.md)。

## 架构概览

- **单一静态 Go 二进制（`cmd/curia`）**：集成 CLI、全量活跃 hook、状态栏（`curia-agy-statusline` 软链）、生命周期/watchdog、纯 Go SQLite UMB 事件库、BM25 记忆引擎、零 Python 远端 SSH 复用（`remote-mux` / `remote-agent`）以及统一 HTTP/WS/UDS Daemon。
- **内置 4 大核心引擎**：
  - `claude` — Claude Code (`claude`)
  - `agy` — Antigravity CLI (`agy`)
  - `codex` — OpenAI Codex CLI (`codex`)
  - `cursor` — Cursor Agent (`agent`)
- **外部插件扩展点（`curia.plugin.stdio.v1`）**：额外代理与外部集成（如 `curia-work/curia-plugins` 中的 `ttadk`、`telegram`、`calendar`、`rc`）独立放在 `~/.curia/plugins/`，通过权限受控的标准输入输出 JSON-RPC 协议接入，详见 [`docs/contracts/plugin-stdio-v1.md`](docs/contracts/plugin-stdio-v1.md)。
- **共用 Workbench Web/PWA 工作台（`desktop/`）**：React + Vite + TypeScript 前端，由 `curia daemon` / `curia ui` 直接托管（零 Electron）。

## 安装（新机器从零）

前置依赖：
- `tmux`
- 至少一个受支持的编程 Agent CLI（如 `claude`、`agy`、`codex` 或 `agent`）
- Go 工具链（仅源码编译时需要；**编译与运行全程零 Python 依赖**）

源码构建并安装：

```sh
git clone https://github.com/curia-work/curia.git && cd curia
./install.sh          # 编译 CGO_ENABLED=0 静态二进制并安装到 ~/.local/bin/curia（同时创建 curia-agy-statusline 软链）
curia init            # 可选：交互式初始化与环境体检
curia                 # 创建 ~/.curia/ 并打开包含秘书的 tmux session "curia"
```

如需将编译好的 Workbench Web UI 一并内嵌到二进制中：

```sh
./install.sh --with-ui
```

要英文界面的话，起之前先设语言（见[语言](#语言)）：

```sh
mkdir -p ~/.curia && echo '{"language": "en"}' > ~/.curia/config.json
```

第一次在新目录里起 worker 时，Claude Code 可能先问「信任这个目录吗」，到那个窗口里答一次就好。

## 配置 `~/.curia/config.json`

第一次运行时按默认值生成，未写字段保持默认；改完后运行 `curia --restart` 生效。

| 字段 | 默认 | 说明 |
|---|---|---|
| `secretary_agent` | `"claude"` | 秘书引擎：`"claude"` 或 `"agy"` |
| `secretary_model` | `null` | 秘书模型（`null` 跟随默认；建议固定以避免启动确认框） |
| `worker_model` | `"claude-sonnet-5-5"` | Claude Code worker 默认模型（`curia spawn --model` 可单独覆盖；`[1m]` 结尾自动配置 1M 上下文窗口） |
| `worker_permission_mode` | `"auto"` | worker 的 `--permission-mode` |
| `claude_args` | `["--dangerously-skip-permissions", "--allow-dangerously-skip-permissions"]` | Claude Code 会话额外参数（设为 `[]` 则不传） |
| `agy_worker_model` | `null` | `spawn --agent agy`（Antigravity CLI）默认模型 |
| `agy_max_running` | `4` | 本机并发 `agy` worker 上限（`0` 不限） |
| `codex_worker_model` | `null` | `spawn --agent codex` 默认模型（自动配置 `$CODEX_HOME/hooks.json`） |
| `codex_args` | `["--dangerously-bypass-approvals-and-sandbox"]` | Codex worker 额外参数 |
| `cursor_worker_model` | `"gemini-4-neon[context=1m,reasoning_effort=high]"` | `spawn --agent cursor` 默认模型（自动配置 `~/.cursor/hooks.json`；建议在 `~/.cursor/cli-config.json` 开启 `"network": {"useHttp1ForAgent": true}` 避免 HTTP/2 卡死） |
| `cursor_max_running` | CPU 核数的一半 | 本机活跃 Cursor worker 并发上限（`0` 不限） |
| `cursor_nice` | `10` | Cursor worker 的 `nice -n` 优先级（`0` 正常） |
| `delegate_agent` | `["cursor", "codex", "agy"]` | `curia delegate` 未传 `--agent` 时的候选顺序 |
| `delegate_model` | `null` | `curia delegate` 默认模型（`null` 用所选引擎默认） |
| `spawn_agent` / `spawn_model` | `null` / `null` | `curia spawn` 未传 `--agent` 时的默认引擎与模型（`null` 为 Claude Code + `worker_model`） |
| `review_agent` / `review_model` | `null` / `null` | `curia review` 使用的引擎与模型 |
| `distill_agent` / `distill_model` | `null` / `null` | `curia distill` 使用的引擎与模型（未设时回退 `review_agent` / `review_model`，再回退默认 `spawn`） |
| `claude` / `agy` / `codex` / `cursor` | `"auto"` | 各核心引擎开关（`"auto"` / `true` / `false`） |
| `stale_days` | `7` | `curia stale` 标记过期决策/待办的天数阈值（`0` 关闭） |
| `review_every_days` | `3` | 自动提示 `curia review` 复盘的间隔天数（`0` 不提示） |
| `idle_ask_minutes` | `[5, 15, 30]` | 秘书闲置提醒待问条目的时间点（`[]` 关闭） |
| `ask_overdue_minutes` | `30` | 「待问」超时漏问提示分钟数（`0` 关闭） |
| `runaway_pool_share` / `runaway_usd` / `runaway_quiet_minutes` | `0.3` / `20` / `60` | 未设独立额度 worker 的异常花费告警 |
| `stall_minutes` / `retry_stall_minutes` / `waiting_stall_minutes` / `stall_cooldown_minutes` | `6` / `3` / `0` / `30` | 后台 watchdog 卡死检测阈值（`0` 关闭） |
| `secretary_name` | `"secretary"` | 秘书会话名 |
| `tmux_session` | `"curia"` | 秘书和 worker 所在的 tmux session |
| `daemon_host` / `daemon_port` | `"127.0.0.1"` / `17830` | `curia daemon` 监听地址（仅回环） |
| `dashboard` | `true` | 秘书右侧四块 tmux 面板（`curia dashboard on|off`，`dashboard_side: "left"` 可放左侧） |
| `language` | 不设 | `"zh"` 或 `"en"`（见[语言](#语言)） |
| `claude_config_dir` | 自动 | `$CLAUDE_CONFIG_DIR` 覆盖路径 |

### 语言

面板、`curia status`、`curia queue`、告警与 hook 注入均支持中英文双语。
在 `~/.curia/config.json` 中设置 `"language": "en"`（或 `"zh"`）并执行 `curia --restart` 生效；不设时跟随 Claude Code `settings.json` 中的 `language`。

### 配合 `tmux-resurrect` / `continuum`

curia 会为自己的 tmux session 标记 `@resurrect-skip on`。在 `tmux.conf` 中直接使用内置 Go 子命令 `curia resurrect-hook`（无需 Python 脚本）：

```tmux
set -g @resurrect-processes 'claude agent codex cursor-agent'
set -g @resurrect-hook-post-save-layout 'curia resurrect-hook'
```

运行 `curia resurrect-hook --check` 可确认 curia 面板显示 `(not saved: @resurrect-skip)`。

### Shift+Enter 换行

`curia` 启动时会自动启用 tmux `extended-keys`（及 `xterm*` 的 `extkeys`）。kitty 用户在 `kitty.conf` 加入一行即可：

```conf
map shift+enter send_text all \x1b[13;2u
```

## 常用命令

```sh
curia                             # 切到 tmux session "curia"（不存在则创建，恢复上次秘书）
curia --new                       # 开启全新秘书会话
curia --restart                   # 重载秘书提示词与 hook，不影响在跑 worker
curia -d                          # 后台启动，不切换窗口
curia doctor                      # 检查状态目录、工具、核心引擎、插件与目录信任
curia daemon start|stop|status    # 管理统一 Go HTTP/WS/UDS Daemon 与内嵌 Workbench UI
curia ui                          # 在浏览器打开 Workbench Web/PWA 工作台
curia status [--all|--shelved]    # 查看在跑与搁置 worker
curia spawn NAME [options]        # 拉起本地或 --host 远端 worker
curia host list|add|check|sync    # 管理零 Python SSH 远端宿主机
curia budget --until 20:00 --usd 100  # 设置预算窗口
curia cost --today                # 查看今日花费
curia dashboard on|off            # 开关秘书 tmux 面板
curia notice add --from W "..."   # 登记待办事项
curia queue list|add|move|doctor  # 管理决策队列
curia memory search|doctor|brief  # BM25 记忆检索与项目简报
curia history search|tail|reindex # 检索按月分片的归档历史
curia review [--print]            # 3 天一次通用手册复盘与记忆整理
curia distill [--since 7d] [--dump-only] [--dry-run]  # 蒸馏纯台面对话，提炼个人 handbook.md 增量提案
curia sync [init|status|push|pull] # 通过私有 Git 仓库多设备同步个人手册、记忆与轻量状态
curia plugin list|info|doctor     # 管理 ~/.curia/plugins/ 外部插件
curia sim claude happy            # 启动零订阅纯 Go 模拟 worker
curia watchdog [--repair]         # 检查或修复后台 watchdog
```

## 进化与个人大脑闭环（`review` / `distill` / `sync`）

Curia 将**开源通用规则**、**私有个人工作手册**与**多设备同步**清晰分层，形成完整闭环：

| 命令 | 负责层级 | 作用 |
|---|---|---|
| `curia review` | 通用秘书手册（开源仓库 `prompts/secretary.md`） | 默认每 3 天复盘一次：整理 `memory/`，把对所有用户都适用的教训提成 `prompts/secretary.md` diff（经 `NEED_DECISION` 确认）。 |
| `curia distill [--since 7d]` | 个人工作手册（私有 `~/.curia/handbook.md`） | 纯 Go 零噪声抽取秘书主会话（支持 agy / Claude Code，彻底剥离 tool call/output、thinking、系统 hook，压缩比约 16x–20x / 去噪 95%），派独立 `distill-<YYYYMMDD>` worker 输出结构化报告 `~/.curia/reports/distill-<YYYYMMDD>.md` 并以 `NEED_DECISION` 提出 `[新增]`/`[合并]`/`[删旧]` 个人手册提案。**严禁未经确认擅自修改 `handbook.md`、`prompts/secretary.md` 或 `GEMINI.md`**。 |
| `curia sync` | 多设备个人大脑同步 | 通过私有 Git 仓库在多台设备间同步个人 `handbook.md`、`memory/` 等私有大脑状态。 |

常用示例（详见 [`docs/distill.md`](docs/distill.md)）：

```sh
curia distill --since 7d --dump-only              # 输出近 7 天零噪声纯台面对话流与压缩统计
curia distill --since 14d --dump-only -o out.md   # 将近 14 天纯对话流导出到指定文件
curia distill --since 7d --dry-run                # 预览抽取统计与 distill worker 任务书（不落盘、不派 worker）
curia distill --since 7d                          # 落盘 clean-dialog.md 并派发 distill-<YYYYMMDD> worker
```

## 多设备私有 Git 同步与个人工作手册

通过你自己的**私有 Git 仓库**在多台设备间同步个人工作手册、长期记忆、教训、笔记与轻量队列，本地优先、零云端托管（完整指南见 [`docs/git-sync.md`](docs/git-sync.md)）。

### 3 步快速上手

```sh
# 1. 在 GitHub / GitLab / 自建 Git 上新建一个空的私有仓库（例如 curia-memory）
# 2. 在 $CURIA_HOME 初始化同步（自动写入严格白名单 .gitignore）
curia sync init git@github.com:<you>/curia-memory.git
# 3. 先预演检查将要同步的文件，确认无误后一键双向同步
curia sync push --dry-run
curia sync
```

在第二台设备上执行 `curia sync init <remote-url>` 后运行 `curia sync pull` 即可安全拉取（本地 `config.json` 与凭据完全不受影响），日常统一执行 `curia sync` 即可双向同步。其他子命令：`curia sync status`、`curia sync push [-m "msg"] [--dry-run] [--force]`、`curia sync pull [--rebase|--no-rebase]`。

### 严格白名单与硬隔离边界

`$CURIA_HOME/.gitignore` 首行即为 `*`（默认忽略一切），仅显式放行白名单，并在每次 `push` 前执行内置敏感信息静态防呆扫描（检测私钥头 `BEGIN ... PRIVATE KEY` 与常见 API token 如 `ghp_` / `gho_` / `sk-` / `AKIA` 等，命中即中止提交并指出文件名与行号；`--force` 仅用于跳过确认误报，**绝不绕过白名单隔离**）：

| 同步白名单（仅同步这些文件） | 硬隔离目录/文件（绝不同步） |
|---|---|
| `handbook.md`、`memory/**/*.md`（含 `INDEX.md`）、`lessons.md`、`secretary-notes.md`、`queue.md`、`notices.md`、`history/INDEX.md`、`.gitignore` | `secrets/`、`*.env`、`*.token`、`*.key`、`*.pem`、`config.json`、`daemon.*`、`agy-quota.json`、`usage.json`、`workers/`、`work/`、`attachments/`、`backups/`、`logs/`、`reports/`、`reviews/`、`*.db`、`*.sqlite*` |

### 个人工作手册（`~/.curia/handbook.md`）分层优先级

- **生效优先级**：`$CURIA_HOME/handbook.md`（用户个人工作手册，私有同步） > 外部插件 prompt 注入 > 开源通用默认手册 `prompts/secretary.md`。
- **自动加载、零侵入**：当 `~/.curia/handbook.md` 存在且非空时，秘书启动与上下文注入（Claude Code 与 `agy` 均支持）自动附加并标注为高于通用默认值，**无需修改 `GEMINI.md`**；文件不存在或为空时零影响、零报错。更新 `handbook.md` 后运行 `curia --restart` 即可立即重载生效。
## 外部插件

可选外部集成与私有代理引擎已独立拆出（如 `curia-work/curia-plugins` 中的 `ttadk`、`telegram`、`calendar`、`rc`）。将可执行插件放到 `~/.curia/plugins/<name>`（或含 `plugin.json` 的 `~/.curia/plugins/<name>/run`），通过 `curia plugin list` / `doctor` / `grant` 管理。

协议规范见 [`docs/contracts/plugin-stdio-v1.md`](docs/contracts/plugin-stdio-v1.md)。

## 开发与验证

请在独立 git worktree 中改动并验证，避免影响正在运行的秘书：

```sh
git worktree add ../curia-dev -b feat/my-change
cd ../curia-dev
make check-zero-python   # 零 .py 文件与零 Python 依赖静态门禁
make test                # Go 单元测试（-race）
make test-e2e            # 层 1 九大领域黑盒 E2E + 层 2 Mock-LLM E2E + 零 Python 静态门禁
make bench               # 纯 Go curia-bench 性能基准测试
```

Workbench 前端验证（`desktop/`）：

```sh
cd desktop && npm ci && npm run typecheck && npm test && npm run build
```
