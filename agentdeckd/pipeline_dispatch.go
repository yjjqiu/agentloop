package main

// 阶段派发：为每个阶段开独立 PTY、注入阶段指令、判断能否复用原终端。

import (
	"fmt"
	"sort"
	"strings"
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

func (m *PipelineManager) dispatch(run *pipelineRun, stage string, gen int64) error {
	// 过期循环（run 被替换 / stop 推进代次）不得再派发新终端。
	if gen != 0 && !run.loopCurrent(gen) {
		return nil
	}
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
	// 与应用其他部分一致地解析生效参数：CliOverride.Args > 模式（pickMode）> 静态默认，
	// 再追加阶段级参数；不能直接启动 agents.json 里危险的默认 bypass 参数。
	def.Args = effectiveAgentArgs(def, ov, sa.Args)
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
	// 写失败必须让调用方停止推进，不能拉起一个状态文件尚未反映的终端。
	if statePath != "" {
		if err := m.patchRunState(run, gen, statePath, func(mp map[string]any) {
			setStageStatus(mp, stage, "running")
			mp["updated_at"] = time.Now().Format(time.RFC3339)
		}); err != nil {
			return err
		}
	}

	// 驱动模式：每次阶段派发都是独立进程，角色身份靠启动参数和交接文件成立。
	// 唯一的复用场景是同一阶段被打回后还在跑的终端（继续同一角色的修复）。
	// 复用前重新占位（keepSessions 收尾时释放过槽位）；占不到位也不强杀正在跑的进程。
	if id, ok := m.reuseSession(run, stage); ok {
		m.acquireSlot(run, stage, cfg.maxLiveTerminals())
		run.setSession(stage, id)
		run.clearWaiting()
		m.app.sessions.SetTitle(id, title)
		m.app.sessions.SetAgent(id, agentID)
		m.injectAsync(run, stage, id, prompt, false, gen)
		return nil
	}

	// 内存准入：可用内存太低时先不开新终端，避免把 4G 机器拖进 swap。
	if err := memoryAdmissionError(); err != nil {
		run.noteWaiting()
		run.set("waiting", err.Error())
		return nil
	}
	// 终端槽位：小内存机器上限制同时存活的阶段终端数，超出就等上一阶段收尾。
	limit := cfg.maxLiveTerminals()
	if !m.acquireSlot(run, stage, limit) {
		run.noteWaiting()
		run.set("waiting", fmt.Sprintf("等待空闲终端（上限 %d 个）", limit))
		return nil
	}
	// 占到位后、真正启动前再校验一次代次，避免 stop / 替换夹在中间时多开一个终端。
	if gen != 0 && !run.loopCurrent(gen) {
		m.releaseSlot(run, stage)
		return nil
	}

	command := buildAgentCommand(def, binPath, prompt)
	session, err := m.app.sessions.Start(command, run.root)
	if err != nil {
		m.releaseSlot(run, stage)
		return fmt.Errorf("启动 %s 失败: %w", def.Name, err)
	}
	// 终端启动期间 run 可能已被 Stop / 替换；此时新进程不再属于任何 run，
	// 必须立刻关闭并从槽位里摘掉，否则就是无人回收的孤儿 PTY。
	if gen != 0 && !run.loopCurrent(gen) {
		m.app.sessions.Close(session.ID)
		m.releaseSlot(run, stage)
		return nil
	}
	run.setSession(stage, session.ID)
	run.clearWaiting()
	session.SetTitle(title)
	session.SetAgent(agentID)

	if def.Prompt != "positional" {
		m.injectAsync(run, stage, session.ID, prompt, true, gen)
	}
	return nil
}

// effectiveAgentArgs 计算派发时真正使用的启动参数。
// 与 DetectAgentsWith 保持一致：显式 Args 覆盖模式参数，否则按 pickMode 选模式；最后追加阶段参数。
func effectiveAgentArgs(def AgentDef, ov CliOverride, stageArgs []string) []string {
	args := def.Args
	if len(ov.Args) > 0 {
		args = ov.Args
	} else if mode, ok := pickMode(def, ov.Mode); ok {
		args = mode.Args
	}
	args = append([]string(nil), args...)
	if len(stageArgs) > 0 {
		args = append(args, stageArgs...)
	}
	return args
}

// liveStageNames 返回当前占用槽位的阶段名，等待超时时用于提示是谁堵住了。
func (m *PipelineManager) liveStageNames() []string {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	out := make([]string, 0, len(m.live))
	for key := range m.live {
		if i := strings.LastIndex(key, "|"); i >= 0 {
			out = append(out, key[i+1:])
		} else {
			out = append(out, key)
		}
	}
	sort.Strings(out)
	return out
}

// checkWaitingDeadline：内存 / 槽位等待超过上限后转 paused，并带上当前内存与槽位持有者。
func (m *PipelineManager) checkWaitingDeadline(run *pipelineRun) bool {
	waited, waiting := run.waitingFor()
	if !waiting || waited < waitingDeadline {
		return false
	}
	stage := run.currentStage()
	if meta, ok := stageMeta[stage]; ok {
		stage = fmt.Sprintf("%s（%s）", stage, meta.Label)
	}
	if stage == "" {
		stage = "当前阶段"
	}
	holders := m.liveStageNames()
	holderText := "无"
	if len(holders) > 0 {
		holderText = strings.Join(holders, " / ")
	}
	avail := availableMemory()
	run.clearWaiting()
	run.set("paused", fmt.Sprintf(
		"%s 等待终端资源超过 %d 分钟（可用内存 %dMB，占用槽位的阶段：%s），已暂停，请人工处理",
		stage, int(waited.Minutes()), avail>>20, holderText))
	return true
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

// injectAsync 在后台注入指令，失败时把 run 暂停并回收终端，不能默默当作派发成功。
func (m *PipelineManager) injectAsync(run *pipelineRun, stage, id, prompt string, fresh bool, gen int64) {
	go func() {
		if err := m.injectPrompt(id, prompt, fresh); err != nil {
			m.promptFailed(run, stage, id, err, gen)
		}
	}()
}

// promptFailed 只在 run 仍属于当前循环、且绑定的仍是同一个终端时收尾。
// Stop 的语义是保留 PTY 并释放租约；延迟到达的注入失败不能反过来杀终端 / 改状态。
func (m *PipelineManager) promptFailed(run *pipelineRun, stage, id string, err error, gen int64) {
	if gen != 0 && !run.loopCurrent(gen) {
		return
	}
	// “是否已停止”和收尾动作必须在同一临界区：Stop 也持有 lifecycleMu，
	// Stop 一旦生效，这里看到的必然是终态，绝不再关闭应保留的 PTY 或覆盖 stopped。
	m.lifecycleMu.Lock()
	defer m.lifecycleMu.Unlock()
	if gen != 0 && !run.loopCurrent(gen) {
		return
	}
	if isTerminalStatus(run.state()) {
		return
	}
	if run.session(stage) != id {
		return
	}
	m.finishStageForce(run, stage, "prompt")
	run.resetAttempt(stage)
	run.set("paused", fmt.Sprintf("%s 启动指令注入失败（%v），终端已回收；点继续重试", stage, err))
}

// injectPrompt 把阶段指令打进 CLI 的 TUI。文本和回车必须分开发，
// 一起写时正在初始化的 TUI 会把回车吞掉。TUI 的转圈动画让“等待静止”
// 不可靠，所以新会话按固定启动时间等，复用会话直接输入。
// 超时、会话提前退出、写入失败都返回 error，交给 dispatch 暂停并回收终端。
func (m *PipelineManager) injectPrompt(id, prompt string, fresh bool) error {
	text := oneLine(prompt)
	if fresh {
		if !m.waitStarted(id, 45*time.Second) {
			if !m.sessionRunning(id) {
				return fmt.Errorf("终端在启动指令注入前已退出")
			}
			return fmt.Errorf("CLI 在 45 秒内没有输出，可能没有正常启动")
		}
		time.Sleep(3 * time.Second)
	} else {
		time.Sleep(500 * time.Millisecond)
	}
	if !m.sessionRunning(id) {
		return fmt.Errorf("终端已退出，未能注入启动指令")
	}
	if err := m.app.sessions.Write(id, []byte(text)); err != nil {
		return fmt.Errorf("写入启动指令失败: %w", err)
	}
	time.Sleep(700 * time.Millisecond)
	if err := m.app.sessions.Write(id, []byte("\r")); err != nil {
		return fmt.Errorf("写入回车失败: %w", err)
	}
	// 再补一次回车：空输入时回车是无害的，能兜住第一次被吞的情况。
	time.Sleep(1500 * time.Millisecond)
	if m.sessionRunning(id) {
		if err := m.app.sessions.Write(id, []byte("\r")); err != nil {
			return fmt.Errorf("补发回车失败: %w", err)
		}
	}
	return nil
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
