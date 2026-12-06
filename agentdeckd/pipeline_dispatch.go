package main

// 阶段派发：为每个阶段开独立 PTY、注入阶段指令、判断能否复用原终端。

import (
	"fmt"
	"time"
)

func (r *pipelineRun) sessionAlive(m *PipelineManager, stage string) bool {
	id := r.session(stage)
	if id == "" {
		return false
	}
	session := m.app.sessions.get(id)
	return session != nil && session.State() == "running"
}

func (m *PipelineManager) dispatch(run *pipelineRun, stage string) error {
	// 新一轮派发必须重新获得完整的门禁宽限期，不能继承上一轮残留的计时。
	run.clearGateFailStage(stage)
	cfg := m.configFor(run.root)
	sa := cfg.stageAgent(stage)
	agentID := sa.Agent
	def, ok := agentByID(agentID)
	if !ok {
		run.set("error", fmt.Sprintf("未知的 agent: %s", agentID))
		return nil
	}
	ov := m.app.config.GetCliOverride(agentID)
	if ov.Enabled != nil && !*ov.Enabled {
		run.set("paused", fmt.Sprintf("%s 已在 CLI 设置里停用", def.Name))
		return nil
	}
	if len(ov.Args) > 0 {
		def.Args = append([]string{}, ov.Args...)
	}
	if len(sa.Args) > 0 {
		def.Args = append(append([]string{}, def.Args...), sa.Args...)
	}
	binPath := resolveAgentWith(def, ov)
	if binPath == "" {
		if ov.Path != "" {
			run.set("paused", fmt.Sprintf("%s 的路径不可用：%s", def.Name, ov.Path))
		} else {
			run.set("paused", fmt.Sprintf("%s 没有安装（%s）", def.Name, def.Bin))
		}
		return nil
	}

	state, statePath, _ := readState(run.root, run.slug)
	prompt := m.stagePrompt(run, stage, state)
	title := fmt.Sprintf("%s · %s", stageMeta[stage].Label, run.slug)

	// 派发前把阶段标成 running：既清掉上一次失败留下的终态，也让黑板反映真实进度。
	if statePath != "" {
		_ = patchState(statePath, func(mp map[string]any) {
			setStageStatus(mp, stage, "running")
			mp["updated_at"] = time.Now().Format(time.RFC3339)
		})
	}

	// 驱动模式：每次阶段派发都是独立进程，角色身份靠启动参数和交接文件成立。
	// 唯一的复用场景是同一阶段被打回后还在跑的终端（继续同一角色的修复）。
	// 复用前重新占位（keepSessions 收尾时释放过槽位）；占不到位也不强杀正在跑的进程。
	if id, ok := m.reuseSession(run, stage); ok {
		m.acquireSlot(run, stage, cfg.maxLiveTerminals())
		run.setSession(stage, id)
		m.app.sessions.SetTitle(id, title)
		m.app.sessions.SetAgent(id, agentID)
		go m.injectPrompt(id, prompt, false)
		return nil
	}

	// 内存准入：可用内存太低时先不开新终端，避免把 4G 机器拖进 swap。
	if avail := availableMemory(); avail > 0 && avail < 512<<20 {
		run.set("waiting", fmt.Sprintf("可用内存不足（%dMB），暂缓启动终端", avail>>20))
		return nil
	}
	// 终端槽位：小内存机器上限制同时存活的阶段终端数，超出就等上一阶段收尾。
	limit := cfg.maxLiveTerminals()
	if !m.acquireSlot(run, stage, limit) {
		run.set("waiting", fmt.Sprintf("等待空闲终端（上限 %d 个）", limit))
		return nil
	}

	command := buildAgentCommand(def, binPath, prompt)
	session, err := m.app.sessions.Start(command, run.root)
	if err != nil {
		m.releaseSlot(run, stage)
		return fmt.Errorf("启动 %s 失败: %w", def.Name, err)
	}
	run.setSession(stage, session.ID)
	session.SetTitle(title)
	session.SetAgent(agentID)

	if def.Prompt != "positional" {
		go m.injectPrompt(session.ID, prompt, true)
	}
	return nil
}

// reuseSession 只复用「同一阶段返工」的原终端；跨角色一律新开进程。
func (m *PipelineManager) reuseSession(run *pipelineRun, stage string) (string, bool) {
	if run.reworkCount(stage) == 0 {
		return "", false
	}
	id := run.session(stage)
	if id == "" || !m.sessionRunning(id) {
		return "", false
	}
	return id, true
}

// injectPrompt 把阶段指令打进 CLI 的 TUI。文本和回车必须分开发，
// 一起写时正在初始化的 TUI 会把回车吞掉。TUI 的转圈动画让“等待静止”
// 不可靠，所以新会话按固定启动时间等，复用会话直接输入。
func (m *PipelineManager) injectPrompt(id, prompt string, fresh bool) {
	text := oneLine(prompt)
	if fresh {
		if !m.waitStarted(id, 45*time.Second) {
			return
		}
		time.Sleep(3 * time.Second)
	} else {
		time.Sleep(500 * time.Millisecond)
	}
	if !m.sessionRunning(id) {
		return
	}
	_ = m.app.sessions.Write(id, []byte(text))
	time.Sleep(700 * time.Millisecond)
	_ = m.app.sessions.Write(id, []byte("\r"))
	// 再补一次回车：空输入时回车是无害的，能兜住第一次被吞的情况。
	time.Sleep(1500 * time.Millisecond)
	if m.sessionRunning(id) {
		_ = m.app.sessions.Write(id, []byte("\r"))
	}
}

// waitStarted 等 CLI 画出第一屏。
func (m *PipelineManager) waitStarted(id string, limit time.Duration) bool {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if size, _ := m.outputSig(id); size > 0 {
			return true
		}
		if !m.sessionRunning(id) {
			return false
		}
		time.Sleep(300 * time.Millisecond)
	}
	return false
}

func (m *PipelineManager) outputSig(id string) (int, time.Time) {
	if s := m.app.sessions.get(id); s != nil {
		return s.OutputSig()
	}
	return 0, time.Time{}
}

func (m *PipelineManager) sessionRunning(id string) bool {
	s := m.app.sessions.get(id)
	return s != nil && s.State() == "running"
}
