package main

// project_chat.go：「项目对话」入口。在项目根目录直接开一个 CLI 终端，只读项目现状，
// 不写 artifacts、不碰流水线状态，和阶段开发互不干扰。

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// maxChatPrompt 限制一次启动提示词的大小，避免误贴整份文件。
const maxChatPrompt = 32 << 10

// projectChatPrompt 是项目对话的第一条指令：先看再答，明确禁止直接改代码。
const projectChatPrompt = "先不要修改任何代码。请通读这个项目的现状并汇报：" +
	"1) artifacts/ 下每个任务的 workflow-state.json 现在做到哪个阶段、卡在哪里；" +
	"2) README 和 docs 里的功能清单，整理成功能树（已完成 / 进行中 / 计划）；" +
	"3) git 最近提交和未提交改动说明当前在做什么；" +
	"4) 你建议的下一步。用简洁中文分条回答，不要贴大段代码。"

// resolveChatPrompt 把「这次发不发」的明确选择翻译成要发送的内容。
// sendPrompt 为 nil 且没给自定义内容时 needChoice=true，表示调用方还没选。
func resolveChatPrompt(sendPrompt *bool, custom string) (prompt string, needChoice bool) {
	custom = strings.TrimSpace(custom)
	if sendPrompt == nil {
		if custom == "" {
			return "", true
		}
		return custom, false
	}
	if !*sendPrompt {
		return "", false
	}
	if custom != "" {
		return custom, false
	}
	return projectChatPrompt, false
}

// registerChatRoutes 注册项目对话入口（开对话 + 读写该项目的对话偏好）。
func (a *App) registerChatRoutes(mux *http.ServeMux) {
	// GET：读该项目的对话偏好，界面用它回填 CLI / 启动模式下拉。
	mux.HandleFunc("GET /api/v1/projects/chat/config", func(w http.ResponseWriter, r *http.Request) {
		root, err := a.projectRoot(r.URL.Query().Get("root"))
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		pref := a.config.ChatPrefFor(root)
		writeJSON(w, http.StatusOK, map[string]any{
			"root":       root,
			"agent":      pref.Agent,
			"mode":       pref.Mode,
			"sendPrompt": pref.SendPrompt, // null 表示还没选过（旧字段，仅兼容）
			"prompt":     projectChatPrompt,
		})
	})

	// POST /config：只保存偏好，不开对话（下拉改完立即落盘，下次新对话生效）。
	mux.HandleFunc("POST /api/v1/projects/chat/config", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Root       string `json:"root"`
			Agent      string `json:"agent"`
			Mode       string `json:"mode"`
			SendPrompt *bool  `json:"sendPrompt"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, "请求体不是 JSON")
			return
		}
		root, err := a.projectRoot(body.Root)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		pref := a.config.ChatPrefFor(root)
		pref.Agent = strings.TrimSpace(body.Agent)
		pref.Mode = strings.TrimSpace(body.Mode)
		if body.SendPrompt != nil {
			pref.SendPrompt = body.SendPrompt
		}
		if err := a.config.SetChatPref(root, pref); err != nil {
			writeError(w, http.StatusInternalServerError, "保存配置失败："+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok": true, "root": root, "agent": pref.Agent, "mode": pref.Mode, "sendPrompt": pref.SendPrompt,
		})
	})

	// POST /prompt/reset：清掉所有项目记住的选择，下次打开重新问。
	mux.HandleFunc("POST /api/v1/projects/chat/prompt/reset", func(w http.ResponseWriter, r *http.Request) {
		if err := a.config.ClearChatPromptChoice(); err != nil {
			writeError(w, http.StatusInternalServerError, "保存配置失败："+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("POST /api/v1/projects/chat", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Root       string `json:"root"`
			Agent      string `json:"agent"`
			Mode       string `json:"mode"`
			SendPrompt *bool  `json:"sendPrompt"` // 这次发不发提示词，必须由调用方明确指定
			Prompt     string `json:"prompt"`     // 这次发送的内容；空串表示用内置现状提示词
			Fresh      bool   `json:"fresh"`      // 开一段全新对话，丢弃上次的恢复点
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.Root) == "" {
			writeError(w, http.StatusBadRequest, "缺少 root")
			return
		}
		if len(body.Prompt) > maxChatPrompt {
			writeError(w, http.StatusBadRequest, "提示词太长（上限 32KB）")
			return
		}
		root, err := a.projectRoot(body.Root)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		pref := a.config.ChatPrefFor(root)
		// 「发不发」只认本次请求的明确选择，不再沿用项目记忆：
		// 从选择页点进终端时，不该被悄悄塞一段话。
		prompt, needChoice := resolveChatPrompt(body.SendPrompt, body.Prompt)
		if needChoice {
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":         false,
				"needChoice": true,
				"prompt":     projectChatPrompt,
			})
			return
		}
		agent, ok := a.pickChatAgent(root, strings.TrimSpace(body.Agent))
		if !ok {
			writeError(w, http.StatusBadRequest, "没有可用的 CLI，请先在设置里安装或指定路径")
			return
		}
		def, mode := chatCommandDef(a.config.CliOverridesSnapshot(), agent, strings.TrimSpace(body.Mode))
		// 上一段 Claude 对话还在磁盘上时接着聊：更新 daemon 不该把上下文一起清掉。
		resumeID := ""
		if !body.Fresh && canResumeClaude(agent.ID, pref.ResumeID, root) {
			resumeID = pref.ResumeID
			prompt = "" // 恢复已有对话时不再重发现状提示词
			def.Args = append(def.Args, "--resume", resumeID)
		}
		command := buildAgentCommand(def, agent.Path, prompt)
		started := time.Now()
		session, err := a.sessions.Start(command, root)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		session.SetAgent(agent.ID)
		session.SetTitle("项目对话 · " + baseName(root))
		// 记住这次用的 CLI / 模式，但提示词选择只对本次生效。
		pref.Agent, pref.Mode = agent.ID, mode
		if body.Fresh {
			pref.ResumeID = ""
		}
		if err := a.config.SetChatPref(root, pref); err != nil {
			// 偏好没保存成功就不能留下一个已启动、却没人管理的终端。
			a.sessions.Close(session.ID)
			writeError(w, http.StatusInternalServerError, "保存配置失败："+err.Error())
			return
		}
		// 记下这次 Claude 的会话 id，daemon 重启后好接着聊。
		if agent.ID == "claude-code" {
			go a.rememberClaudeChat(root, started)
		}
		// 位置参数型 CLI 直接把提示词带进命令行；其余等 TUI 起来后再输入。
		if prompt != "" && agent.Prompt != "positional" {
			go a.pipes.injectPrompt(session.ID, prompt, true)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":         true,
			"agent":      agent.ID,
			"mode":       mode,
			"sendPrompt": prompt != "",
			"resumed":    resumeID != "",
			"session":    session.Snapshot(),
		})
	})
}

// —— 对话恢复 ——
// Claude Code 把对话写在 ~/.claude/projects/<munged-cwd>/<session-id>.jsonl。
// 更新 daemon 只会杀掉 PTY，不会删这些文件，所以可以用 --resume <id> 接着聊。

var claudeSessionIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// canResumeClaude 判断这个项目有没有可恢复的 Claude 对话。
func canResumeClaude(agentID, sessionID, root string) bool {
	if agentID != "claude-code" || !claudeSessionIDPattern.MatchString(sessionID) {
		return false
	}
	_, err := os.Stat(claudeTranscriptPath(root, sessionID))
	return err == nil
}

func claudeTranscriptPath(root, sessionID string) string {
	return filepath.Join(homeDir(), ".claude", "projects", mungeProjectDir(root), sessionID+".jsonl")
}

// rememberClaudeChat 在对话启动后把新会话 id 记到这个项目上。
// 会话文件由 Claude 自己创建，可能要等几秒才出现。
func (a *App) rememberClaudeChat(root string, started time.Time) {
	dir := filepath.Join(homeDir(), ".claude", "projects", mungeProjectDir(root))
	for attempt := 0; attempt < 30; attempt++ {
		id := newestClaudeSession(dir, started)
		if id != "" {
			pref := a.config.ChatPrefFor(root)
			if pref.ResumeID != id {
				pref.ResumeID = id
				_ = a.config.SetChatPref(root, pref)
			}
			return
		}
		time.Sleep(2 * time.Second)
	}
}

// newestClaudeSession 返回 started 之后还在写的最新会话 id。
func newestClaudeSession(dir string, started time.Time) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	floor := started.Add(-2 * time.Second)
	var newest string
	var newestMod time.Time
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		name := strings.TrimSuffix(entry.Name(), ".jsonl")
		// 只认 UUID 命名的会话文件，别把项目里其它 jsonl 当成对话。
		if !claudeSessionIDPattern.MatchString(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().Before(floor) {
			continue
		}
		if info.ModTime().After(newestMod) {
			newest = name
			newestMod = info.ModTime()
		}
	}
	return newest
}

// chatCommandDef 按「项目对话」选定的启动模式重算参数：
// 用户给该 CLI 手填过参数时以手填为准，模式不再覆盖。
func chatCommandDef(overrides map[string]CliOverride, agent AgentStatus, want string) (AgentDef, string) {
	def := agent.AgentDef
	mode := agent.Mode
	want = strings.TrimSpace(want)
	if want == "" || want == mode {
		return def, mode
	}
	if len(overrides[agent.ID].Args) > 0 {
		return def, mode
	}
	if m, ok := pickMode(def, want); ok {
		def.Args = m.Args
		return def, m.ID
	}
	return def, mode
}

// pickChatAgent 选项目对话用的 CLI：指定 > 该项目 TASK-01 配置 > Claude Code > 第一个可用。
func (a *App) pickChatAgent(root, want string) (AgentStatus, bool) {
	agents := DetectAgentsWith(a.config.CliOverridesSnapshot())
	byID := make(map[string]AgentStatus, len(agents))
	for _, agent := range agents {
		byID[agent.ID] = agent
	}
	usable := func(id string) (AgentStatus, bool) {
		agent, exists := byID[id]
		if !exists || !agent.Installed || !agent.Enabled {
			return AgentStatus{}, false
		}
		return agent, true
	}
	if want != "" {
		if agent, ok := usable(want); ok {
			return agent, true
		}
	}
	if stage, ok := a.pipes.configFor(root).StageAgents["TASK-01"]; ok {
		if agent, ok := usable(stage.Agent); ok {
			return agent, true
		}
	}
	if agent, ok := usable("claude-code"); ok {
		return agent, true
	}
	for _, agent := range agents {
		if agent.Installed && agent.Enabled {
			return agent, true
		}
	}
	return AgentStatus{}, false
}

// baseName 取目录名，空路径返回「项目」。
func baseName(path string) string {
	trimmed := strings.TrimRight(strings.TrimRight(path, "/"), "\\")
	if idx := strings.LastIndexAny(trimmed, "/\\"); idx >= 0 {
		trimmed = trimmed[idx+1:]
	}
	if trimmed == "" {
		return "项目"
	}
	return trimmed
}
