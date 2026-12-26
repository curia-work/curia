# Curia Workbench Web UI (`desktop/`)

零 Electron 的 **React + Vite + TypeScript** Web/PWA 工作台前端（由 Go `curia daemon` / `curia ui` 原生内嵌托管，同时兼容未来 Tauri 2 桌面外壳），统一管理本地与多台远端 `curia daemon`、重组高信噪比 Markdown 对话流、支持 **多处划词批注 + 持久化草稿箱打包发回**、**Dive into Workers 深度下钻**，以及按需滑出的 **`xterm.js` 原生终端抽屉**。

---

## 核心特性

- **零 Electron、Go Daemon 原生内嵌托管**：通过 `make build-go-ui` 将构建产物打包进 `curia` 单一静态二进制，执行 `curia ui` 即可在浏览器或 PWA 窗口直接打开。
- **Go 侧多服务器 SSH 隧道池（`internal/workbench/`）**：
  - 自动解析 `~/.ssh/config`（支持 `HostName`、`User`、`Port`、`IdentityFile`、多跳 `ProxyJump`、`Include` 与通配符继承）。
  - 自动探测远端 `~/.curia/daemon.json` 与 `daemon.token`，安全转发至本地随机回环端口 `127.0.0.1:<port>`。
  - 支持同时连接多台独立远端 Daemon 与单主秘书挂载的 `--host` 节点。
- **重组对话主视图 + 原生权限审批**：
  - 高可读 GFM Markdown 渲染、语法高亮代码块一键复制、可折叠 `tool_group` 工具步骤胶囊、可收起章节目录大纲。
  - `tui_state.prompt_dialog` 出现时在底部弹出审批横幅（点击即调 `POST /api/sessions/<name>/tui-action`）。
  - 按 `Cmd/Ctrl+J` 按需滑出或分屏 `xterm.js` 终端，关闭即断开 `/ws/pty/<name>` 触发后端 `%output:off` 节能。
- **多处划词批注 + 持久化草稿箱（`desktop/src/review/`）**：
  - 在 **重组对话块、关联 `.md` 报告、实时 Git Diff 代码行** 上划词即浮出 `[+ 批注 (C)]` `[立即单问]` `[复制引用]`。
  - 三层抗漂移锚点 `CommentAnchor` + W3C `TextQuoteSelector`，基于原生 **CSS Custom Highlights API（`CSS.highlights`）** 实现零 DOM 破坏高亮。
  - 草稿同步至 `localStorage` 与 `/api/reviews/drafts/<target>`，支持 **`发回当前 Agent (direct)`** 或 **`带批注转交秘书统筹 (via_secretary)`**。
- **开发模式离线演示工作台（`MockServerAdapter`）**：仅在 `npm run dev` 开发模式下按需可用，生产构建自动 tree-shake。

---

## 快速开始

### 1. 安装依赖

```bash
cd desktop
npm ci
```

### 2. 开发与联调

```bash
# 启动本地 Go Daemon（默认监听 127.0.0.1:17830）
curia daemon start

# 启动 Vite 前端热重载服务器（http://localhost:5173）
npm run dev
```

或直接运行 `curia ui` 打开 Go Daemon 内嵌托管的 Workbench。

---

## 构建与测试

```bash
# TypeScript 严格模式检查
npm run typecheck

# Vitest 单元测试与 UI 交互测试
npm test

# 构建生产静态产物（desktop/dist/）
npm run build
```

将构建产物内嵌至 Go 静态二进制：

```bash
# 在仓库根目录执行
make build-go-ui
```

---

## 目录结构

```text
desktop/
├── src/
│   ├── api/                  # 统一 Daemon v1 HTTP/WS 客户端 + Go Workbench API 桥接
│   ├── review/               # W3C TextQuoteSelector 抗漂移锚点 + CSS.highlights + 草稿箱 Store
│   ├── store/                # 全局工作台状态管理（多服、下钻栈、实时 WS 事件）
│   ├── components/           # BottomStatusBar、SessionSidebar、MainWorkspace、Diff/Report/Terminal、RightInspector
│   ├── styles/theme.css      # 深/浅双主题 Design Tokens 与 ::highlight(curia-review) 样式
│   └── types/                # Daemon v1 协议与 Workbench Bridge 类型定义
└── tests/                    # Vitest 单元与集成测试套件
```
