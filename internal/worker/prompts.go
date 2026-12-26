package worker

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/curia-work/curia/internal/agents"
	"github.com/curia-work/curia/internal/config"
)

var (
	delegateIfBlockRe = regexp.MustCompile(`(?s)<!--\s*if delegate\s*-->(.*?)<!--\s*else\s*-->(.*?)<!--\s*end delegate\s*-->`)
)

const (
	defaultWorkerPrompt = `# 你是 Curia worker「{{NAME}}」

你是一个独立的 Claude Code 会话，运行在 tmux 窗口 ` + "`{{NAME}}`" + ` 里。你的上级是秘书会话 ` + "`{{SECRETARY}}`" + `，
用户通过秘书给你派活、转话。

## 汇报

DONE / FAILED / BLOCKED / NEED_DECISION 用 SendMessage(to: "{{SECRETARY}}", message: ...) 发；
PROGRESS 与静默 WAITING 在 Bash 里跑：

` + "```sh" + `
{{CURIA}} report {{NAME}} <<'EOF'
TYPE: PROGRESS
DID: ...
NEXT: ...
EOF
` + "```" + `

## 讨论模式
用户直接跟你在窗口里对话时，不发 PROGRESS，结束时发 DONE。
`

	defaultExternalWorkerPrompt = `# 你是 Curia worker「{{NAME}}」

你是一个独立的 {{AGENT}} 会话，运行在 tmux 窗口 ` + "`{{NAME}}`" + ` 里。你的上级是秘书会话 ` + "`{{SECRETARY}}`" + `。

## 汇报

用 shell 执行下面的命令汇报，汇报正文从 stdin 传入：

` + "```sh" + `
{{CURIA}} report {{NAME}} <<'EOF'
TYPE: DONE
DID: ...
RESULT: ...
DECISIONS: 无
EOF
` + "```" + `

每一轮结束前，最后一条汇报必须是 DONE / FAILED / BLOCKED / NEED_DECISION / WAITING 之一。
`

	wakePromptZH = "你刚被 curia 秘书从搁置中唤醒：会话历史都在，继续按系统提示里的 worker 规则工作。\n"
	wakePromptEN = "The curia secretary has just woken you from the shelf: your conversation history is all here; carry on by the worker rules in your system prompt.\n"
	wakeReportZH = "先用 SendMessage 给秘书发一条汇报：DID 写你之前在做什么、做到了哪里；\nTYPE: BLOCKED，ISSUE 写「等秘书给下一步」。发完就停，不要自己开始新的工作。\n"
	wakeReportEN = "First send the secretary a report with SendMessage: DID, what you were doing before and how far you got; TYPE: BLOCKED, with ISSUE \"waiting for the secretary's next step\". Then stop; don't start any new work on your own.\n"

	adoptPromptZH = `你刚被 curia 秘书接管：会话历史都在，从现在起按系统提示里的 worker 规则工作。
先用 SendMessage 给秘书发第一条汇报，让秘书知道你的情况：
- DID 写你之前在做什么、做到了哪里。
- 上一轮的事已经做完 → TYPE: DONE，按格式给出 RESULT 和 DECISIONS。
- 上一轮停下是在等用户回答 → TYPE: NEED_DECISION，把问题在 ASK 里重新问一遍。
- 其他情况 → TYPE: BLOCKED，ISSUE 写「等秘书确认下一步」。
发完就停，不要自己开始新的工作。
`
	adoptPromptEN = `The curia secretary has just taken you over: your conversation history is all here; from now on
you work by the worker rules in your system prompt.
First send the secretary a report with SendMessage, so it knows where you stand:
- DID: what you were doing before and how far you got.
- If your last task is finished: TYPE: DONE, with RESULT and DECISIONS as the format says.
- If you stopped waiting for the user's answer: TYPE: NEED_DECISION, and ask the question again in ASK.
- Otherwise: TYPE: BLOCKED, with ISSUE "waiting for the secretary to confirm the next step".
Then stop; don't start any new work on your own.
`
)

func (m *Manager) loadPromptTemplate(fileName string, fallback string) string {
	candidates := []string{}
	if envDir := strings.TrimSpace(os.Getenv("CURIA_PROMPTS_DIR")); envDir != "" {
		candidates = append(candidates, filepath.Join(envDir, fileName))
	}
	candidates = append(candidates, filepath.Join(m.Home, "prompts", fileName))
	if m.CuriaBin != "" && filepath.IsAbs(m.CuriaBin) {
		binDir := filepath.Dir(m.CuriaBin)
		candidates = append(candidates,
			filepath.Join(binDir, "prompts", fileName),
			filepath.Join(filepath.Dir(binDir), "prompts", fileName),
		)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(wd, "prompts", fileName))
	}
	for _, p := range candidates {
		if b, err := os.ReadFile(p); err == nil && len(b) > 0 {
			return string(b)
		}
	}
	return fallback
}

func (m *Manager) renderWorkerPrompt(name string, cfg *config.Config, ag agents.Agent, delegated bool, curiaCmd string) string {
	useExternal := ag.Spec().External || delegated || strings.ToLower(cfg.SecretaryAgent) != "claude"
	var raw string
	if useExternal {
		raw = m.loadPromptTemplate("worker-external.md", defaultExternalWorkerPrompt)
	} else {
		raw = m.loadPromptTemplate("worker.md", defaultWorkerPrompt)
	}

	// Render <!-- if delegate --> ... <!-- else --> ... <!-- end delegate --> block.
	hasDelegate := false
	rt := m.runtimeCtxFor(cfg)
	for _, cand := range m.Agents.DelegateOrder(cfg) {
		if cand.Available(rt, cfg).OK {
			hasDelegate = true
			break
		}
	}
	raw = delegateIfBlockRe.ReplaceAllStringFunc(raw, func(match string) string {
		parts := delegateIfBlockRe.FindStringSubmatch(match)
		if len(parts) != 3 {
			return match
		}
		if hasDelegate {
			return strings.TrimSpace(parts[1]) + "\n"
		}
		return strings.TrimSpace(parts[2]) + "\n"
	})

	cmd := curiaCmd
	if cmd == "" {
		cmd = agents.ShellQuote(m.CuriaBin)
	}
	rendered := strings.NewReplacer(
		"{{NAME}}", name,
		"{{SECRETARY}}", cfg.SecretaryName,
		"{{CURIA}}", cmd,
		"{{AGENT}}", ag.Spec().Describe,
	).Replace(raw)

	if ag.Spec().Protocol == "agy" {
		rendered += agyWorkerAddendum(cmd)
	}
	return rendered
}

func agyWorkerAddendum(curiaCmd string) string {
	return strings.ReplaceAll("\n## 消息靠后台监听送来（agy worker）\n\n"+
		"秘书（或委托你的 worker）用 `curia send` 发来的消息不往你窗口里贴字，而是记成一条事件。"+
		"每一轮开始时（含被叫醒的那一轮）用**后台**命令挂上监听，不要等它：\n\n"+
		"```sh\n{{CURIA}} watch\n```\n\n"+
		"它阻塞到你有下一条消息，打印出来就退出；agy 把输出交给你并叫醒你。挂一次就够，重复挂的会自己退出。"+
		"处理完这一轮该做的之后**再挂一次**，否则下一条消息没人送。"+
		"挂了后台命令（如 `gh run watch` 等 CI）要结束本轮等它唤醒时，先发 `TYPE: WAITING`（不要发 `BLOCKED`），"+
		"同时确保 `curia watch` 也已挂起。\n"+
		"消息开头写着来源（秘书转来的 / curia 系统消息 / 委托你的 worker），都**不是用户在你窗口里打的字**。\n",
		"{{CURIA}}", curiaCmd)
}
