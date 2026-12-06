package main

// 流水线核心：阶段定义、运行态模型、调度循环和阶段推进（step）。

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// stageOrder 是 LoopForge classic 流程里 runner 负责的阶段顺序。
var stageOrder = []string{"TASK-01", "TASK-02", "TASK-03", "CODE-REVIEW", "TASK-04", "TASK-05"}

// stageMeta 描述阶段的展示信息、执行角色和对应的命令文件。
var stageMeta = map[string]struct {
	Label    string
	Executor string
	Command  string
	Dir      string
}{
	"TASK-01":     {"需求", "analyst", "analyze-requirement", "01-requirement"},
	"TASK-02":     {"方案", "architect", "design-solution", "02-design"},
	"TASK-03":     {"开发", "developer", "develop-code", "03-code"},
	"CODE-REVIEW": {"审查", "code-reviewer", "review-code", "03-code"},
	"TASK-04":     {"测试", "test-engineer", "run-tests", "04-e2e"},
	"TASK-05":     {"沉淀", "knowledge-engineer", "distill-knowledge", "05-knowledge"},
}

// gateStages 是默认的人工确认点。
var gateStages = map[string]bool{"TASK-02": true, "CODE-REVIEW": true, "TASK-04": true}

// gateGracePeriod 是门禁失败后的宽限期：agent 可能先写 state 再落盘产物。
const gateGracePeriod = 2 * time.Minute

// StageAgent 是某个阶段用哪款 CLI 执行，以及只属于这个阶段的额外参数。
// 旧配置里直接写字符串（"claude-code"），StageAgent 的 UnmarshalJSON 会兼容。
type StageAgent struct {
	Agent string   `json:"agent"`
	Args  []string `json:"args,omitempty"` // 阶段级启停参数，例如审查阶段的只读 / sandbox 参数
}

// UnmarshalJSON 兼容旧格式（字符串）和新格式（{agent,args}）。
func (s *StageAgent) UnmarshalJSON(data []byte) error {
	data = bytes.TrimSpace(data)
	if len(data) > 0 && data[0] == '"' {
		var id string
		if err := json.Unmarshal(data, &id); err != nil {
			return err
		}
		s.Agent = id
		s.Args = nil
		return nil
	}
	type plain struct {
		Agent string   `json:"agent"`
		Args  []string `json:"args"`
	}
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	s.Agent = p.Agent
	s.Args = p.Args
	return nil
}

// PipelineConfig 是某个项目配置的阶段→CLI 映射。
type PipelineConfig struct {
	StageAgents  map[string]StageAgent `json:"stageAgents"`
	Auto         bool                  `json:"auto"`
	MaxReworks   int                   `json:"maxReworks,omitempty"`   // 审查 / 测试打回的上限，默认 2
	KeepSessions bool                  `json:"keepSessions,omitempty"` // 阶段结束后保留终端进程，默认归档后关闭
	// MaxLiveTerminals 是同一时刻允许运行的流水线终端数；0 表示按内存自动
	// （4G 机器 1 个，8G 左右 2 个）。内存小的服务器靠它把峰值压到一个 CLI。
	MaxLiveTerminals int `json:"maxLiveTerminals,omitempty"`
	// IdleRecycleMin 是 waiting 状态下回收终端的空闲分钟数；
	// 0 表示默认 30 分钟，负数表示不回收。
	IdleRecycleMin int `json:"idleRecycleMin,omitempty"`
	// StageTimeoutMin 是单个阶段从派发起的硬超时分钟数；
	// 0 表示默认 120 分钟，负数表示不限制。CLI 空转刷屏时靠它兜底。
	StageTimeoutMin int `json:"stageTimeoutMin,omitempty"`
}

// maxLiveTerminals 返回同时允许活跃的阶段终端数。
func (c PipelineConfig) maxLiveTerminals() int {
	if c.MaxLiveTerminals > 0 {
		return c.MaxLiveTerminals
	}
	total, _ := readMemInfo()
	switch {
	case total == 0:
		return 1
	case total < 6<<30:
		return 1
	case total < 12<<30:
		return 2
	default:
		return 4
	}
}

// stageTimeout 返回单个阶段从派发起算的硬超时；0 表示不限制。
func (c PipelineConfig) stageTimeout() time.Duration {
	switch {
	case c.StageTimeoutMin < 0:
		return 0
	case c.StageTimeoutMin == 0:
		return 120 * time.Minute
	default:
		return time.Duration(c.StageTimeoutMin) * time.Minute
	}
}

// idleRecycle 返回 waiting 状态下回收终端的空闲时长；0 表示不回收。
func (c PipelineConfig) idleRecycle() time.Duration {
	switch {
	case c.IdleRecycleMin < 0:
		return 0
	case c.IdleRecycleMin == 0:
		return 30 * time.Minute
	default:
		return time.Duration(c.IdleRecycleMin) * time.Minute
	}
}

// availableMemory 返回可用内存字节数；平台读不到时返回 0。
func availableMemory() uint64 {
	_, avail := readMemInfo()
	return avail
}

func (c PipelineConfig) stageAgent(stage string) StageAgent {
	a := c.StageAgents[stage]
	if a.Agent == "" {
		a.Agent = "claude-code"
	}
	return a
}

func (c PipelineConfig) maxReworks() int {
	if c.MaxReworks <= 0 {
		return 2
	}
	return c.MaxReworks
}

// PipelineRunView 是返回给前端的运行状态。
type PipelineRunView struct {
	Root      string            `json:"root"`
	Slug      string            `json:"slug"`
	Status    string            `json:"status"`
	Message   string            `json:"message"`
	Stage     string            `json:"stage"`
	Sessions  map[string]string `json:"sessions"`
	StartedAt string            `json:"startedAt"`
	UpdatedAt string            `json:"updatedAt"`
	Mode      string            `json:"mode"`               // driven：每次阶段派发独立进程
	Editions  map[string]string `json:"editions,omitempty"` // 宿主 → classic / portable
	Reworks   map[string]int    `json:"reworks,omitempty"`  // 被退回的阶段 → 轮次
}

// pipelineRun 是内存里的调度状态，不持久化。
type pipelineRun struct {
	mu            sync.Mutex
	root          string
	slug          string
	status        string
	message       string
	stage         string
	sessions      map[string]string
	attempts      map[string]int
	dispatched    map[string]time.Time
	confirmed     map[string]bool
	reworks       map[string]int
	editions      map[string]string
	stateMtime    time.Time
	stateChanged  time.Time
	leaseAt       time.Time
	startedAt     time.Time
	gateStage     string    // 门禁连续失败对应的阶段
	gateFailSince time.Time // 该阶段门禁首次失败时间，用于宽限期复检
	cancel        chan struct{}
	cancelOnce    sync.Once
}

func (r *pipelineRun) view() PipelineRunView {
	r.mu.Lock()
	defer r.mu.Unlock()
	sessions := make(map[string]string, len(r.sessions))
	for k, v := range r.sessions {
		sessions[k] = v
	}
	reworks := make(map[string]int, len(r.reworks))
	for k, v := range r.reworks {
		reworks[k] = v
	}
	editions := make(map[string]string, len(r.editions))
	for k, v := range r.editions {
		editions[k] = v
	}
	return PipelineRunView{
		Root:      r.root,
		Slug:      r.slug,
		Status:    r.status,
		Message:   r.message,
		Stage:     r.stage,
		Sessions:  sessions,
		StartedAt: r.startedAt.Format(time.RFC3339),
		UpdatedAt: time.Now().Format(time.RFC3339),
		Mode:      "driven",
		Editions:  editions,
		Reworks:   reworks,
	}
}

func (r *pipelineRun) set(status, message string) {
	r.mu.Lock()
	r.status = status
	r.message = message
	r.mu.Unlock()
}

func (r *pipelineRun) setStage(stage string) {
	r.mu.Lock()
	r.stage = stage
	r.mu.Unlock()
}

func (r *pipelineRun) setSession(stage, id string) {
	r.mu.Lock()
	r.sessions[stage] = id
	r.dispatched[stage] = time.Now()
	r.attempts[stage]++
	r.stateChanged = time.Now()
	r.mu.Unlock()
}

func (r *pipelineRun) attempt(stage string) (int, time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.attempts[stage], r.dispatched[stage]
}

// dispatchedAt 返回本轮阶段终端的启动时间，用于校验产物是不是本轮新写的。
func (r *pipelineRun) dispatchedAt(stage string) (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	at, ok := r.dispatched[stage]
	return at, ok && !at.IsZero()
}

// clearSession 断开阶段与会话的绑定，供归档并关闭终端后使用。
func (r *pipelineRun) clearSession(stage string) {
	r.mu.Lock()
	delete(r.sessions, stage)
	r.mu.Unlock()
}

// resetAttempt 让返工后的阶段重新拥有正常的启动重试额度。
func (r *pipelineRun) resetAttempt(stage string) {
	r.mu.Lock()
	delete(r.attempts, stage)
	delete(r.dispatched, stage)
	r.mu.Unlock()
}

// bumpRework 记录某个阶段被打回的轮次，返回本轮序号。
func (r *pipelineRun) bumpRework(stage string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reworks[stage]++
	return r.reworks[stage]
}

func (r *pipelineRun) reworkCount(stage string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reworks[stage]
}

// editionFor 返回该阶段所用宿主安装的 LoopForge edition。
func (r *pipelineRun) editionFor(stage string, agentID string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.editions[agentHost[agentID]]
}

func (r *pipelineRun) session(stage string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessions[stage]
}

// sessionStages 返回当前仍绑定着终端的阶段快照。
func (r *pipelineRun) sessionStages() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, 0, len(r.sessions))
	for stage := range r.sessions {
		out = append(out, stage)
	}
	return out
}

func (r *pipelineRun) state() (status string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

// noteGateFail 记录门禁首次失败时间；同一阶段连续失败时返回已等待的时长。
// 阶段切换后重新计时，避免上一阶段的失败时间影响新阶段。
func (r *pipelineRun) noteGateFail(stage string) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.gateStage != stage || r.gateFailSince.IsZero() {
		r.gateStage = stage
		r.gateFailSince = time.Now()
	}
	return time.Since(r.gateFailSince)
}

// clearGateFail 清掉门禁失败标记：门禁通过或阶段切换时调用。
func (r *pipelineRun) clearGateFail() {
	r.mu.Lock()
	r.gateStage = ""
	r.gateFailSince = time.Time{}
	r.mu.Unlock()
}

// clearGateFailStage 只清掉指定阶段的门禁失败标记；阶段重新派发时调用，
// 保证新一轮派发重新获得完整的宽限期，而不是继承上一轮的计时。
func (r *pipelineRun) clearGateFailStage(stage string) {
	r.mu.Lock()
	if r.gateStage == stage {
		r.gateStage = ""
		r.gateFailSince = time.Time{}
	}
	r.mu.Unlock()
}

// noteState 记录 workflow-state.json 的修改时间，返回距上次变化过了多久。
func (r *pipelineRun) noteState(mtime time.Time) time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stateChanged.IsZero() || !mtime.Equal(r.stateMtime) {
		r.stateMtime = mtime
		r.stateChanged = time.Now()
	}
	return time.Since(r.stateChanged)
}

// PipelineManager 负责按阶段把 CLI 拉起来并推进 workflow-state.json。
type PipelineManager struct {
	app        *App
	mu         sync.Mutex
	runs       map[string]*pipelineRun
	instanceID string

	// live 记录当前占用终端的阶段（runKey|stage）。内存小的机器靠它把并发压住：
	// 阶段收尾时必须 release，否则槽位泄漏会让后面的阶段一直排队。
	liveMu sync.Mutex
	live   map[string]struct{}
}

// NewPipelineManager 创建流水线管理器。
func NewPipelineManager(app *App) *PipelineManager {
	host, _ := os.Hostname()
	return &PipelineManager{
		app:        app,
		runs:       make(map[string]*pipelineRun),
		instanceID: fmt.Sprintf("%s:%d:%d", host, os.Getpid(), time.Now().UnixNano()),
		live:       make(map[string]struct{}),
	}
}

func pipeKey(root, slug string) string {
	return filepath.Clean(root) + "|" + slug
}

// slotKey 是某次运行里某个阶段的终端槽位。
func slotKey(run *pipelineRun, stage string) string {
	return pipeKey(run.root, run.slug) + "|" + stage
}

// acquireSlot 申请一个阶段终端槽位；同阶段重复申请是幂等的。
func (m *PipelineManager) acquireSlot(run *pipelineRun, stage string, limit int) bool {
	if limit <= 0 {
		limit = 1
	}
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	key := slotKey(run, stage)
	if _, ok := m.live[key]; ok {
		return true
	}
	if len(m.live) >= limit {
		return false
	}
	m.live[key] = struct{}{}
	return true
}

// releaseSlot 归还阶段终端槽位；阶段收尾、进程退出、启动失败都要调用。
func (m *PipelineManager) releaseSlot(run *pipelineRun, stage string) {
	m.liveMu.Lock()
	delete(m.live, slotKey(run, stage))
	m.liveMu.Unlock()
}

// liveCount 返回当前占用的流水线终端槽位数。
func (m *PipelineManager) liveCount() int {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	return len(m.live)
}

// —— 运行租约 ——

type leaseDoc struct {
	Owner     string `json:"owner"`
	Host      string `json:"host"`
	PID       int    `json:"pid"`
	Slug      string `json:"slug"`
	UpdatedAt string `json:"updated_at"`
	ExpiresAt string `json:"expires_at"`
}

func (m *PipelineManager) configFor(root string) PipelineConfig {
	m.app.config.mu.RLock()
	defer m.app.config.mu.RUnlock()
	cfg, ok := m.app.config.Pipelines[filepath.Clean(root)]
	if !ok {
		return PipelineConfig{StageAgents: map[string]StageAgent{}, Auto: true}
	}
	if cfg.StageAgents == nil {
		cfg.StageAgents = map[string]StageAgent{}
	}
	return cfg
}

// SetConfig 保存某个项目的阶段 → CLI 映射。
func (m *PipelineManager) SetConfig(root string, cfg PipelineConfig) {
	m.app.config.SetPipeline(root, cfg)
}

// Snapshot 返回该项目所有正在跑（或跑过）的流水线。
func (m *PipelineManager) Snapshot(root string) []PipelineRunView {
	m.mu.Lock()
	runs := make([]*pipelineRun, 0, len(m.runs))
	for _, r := range m.runs {
		if filepath.Clean(r.root) == filepath.Clean(root) {
			runs = append(runs, r)
		}
	}
	m.mu.Unlock()

	out := make([]PipelineRunView, 0, len(runs))
	for _, r := range runs {
		out = append(out, r.view())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Slug < out[j].Slug })
	return out
}

func (m *PipelineManager) loop(run *pipelineRun) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-run.cancelCh():
			return
		case <-ticker.C:
			m.renewLease(run)
			// 暂停 / 停止的 run 也要回收自行退出的终端，否则槽位会被一直占着。
			m.reconcileSessions(run)
			status := run.state()
			if status != "running" && status != "waiting" {
				continue
			}
			if err := m.step(run); err != nil {
				run.set("error", err.Error())
			}
		}
	}
}

func (m *PipelineManager) step(run *pipelineRun) error {
	state, path, err := readState(run.root, run.slug)
	if err != nil {
		return fmt.Errorf("读取 workflow-state.json 失败: %w", err)
	}
	idle := run.noteState(fileMtime(path))
	if state.LastEvent == "workflow_completed" || state.CurrentStage == "FINAL" {
		m.releaseLease(run)
		run.set("done", "工作流已完成")
		return nil
	}

	stage := state.CurrentStage
	if stage == "" || stage == "SOLO" {
		stage = nextPending(state)
	}
	if stage == "" {
		m.releaseLease(run)
		run.set("done", "所有阶段已完成")
		return nil
	}
	run.setStage(stage)

	status := state.status(stage)
	// 阶段不再是 completed/passed（被外部改回 running/pending 等）时清掉门禁计时，
	// 避免下一轮门禁失败直接吃掉上一轮残留的宽限期。
	if status != "completed" && status != "passed" {
		run.clearGateFailStage(stage)
	}

	switch status {
	case "completed", "passed":
		cfg := m.configFor(run.root)
		// 先判断门禁再收尾：产物可能由同一个 CLI 在标记 completed 之后才落盘，
		// 提前关掉终端就等不到晚到的产物；宽限期内不关终端，保持 running 复检。
		if err := m.checkGate(run, state, stage); err != nil {
			// 用户已经点过“继续”：确认只消费一次，直接把本阶段打回待执行重跑。
			if run.isConfirmed(stage) {
				run.clearConfirm(stage)
				run.clearGateFail()
				run.resetAttempt(stage)
				if perr := patchState(path, func(mp map[string]any) {
					setStageStatus(mp, stage, "pending")
					mp["updated_at"] = time.Now().Format(time.RFC3339)
				}); perr != nil {
					return perr
				}
				run.set("running", fmt.Sprintf("已确认，重新执行 %s", stageMeta[stage].Label))
				// 重跑前先按既有语义收尾：keepSessions=false 时关掉旧进程，
				// keepSessions=true 时保留原会话，让 dispatch 里的 reuseSession 继续复用。
				m.finishStage(run, stage, "completed")
				// 主动重派一次：原会话可能还活着，不能让 sessionAlive 把重跑挡在门外。
				return m.dispatch(run, stage)
			}
			// agent 可能先写 state、过几分钟才落盘产物：先给宽限期并保持 running
			// 继续复检，只有连续失败超过宽限期才暂停，避免晚到的产物把 run 卡死。
			if waited := run.noteGateFail(stage); waited < gateGracePeriod {
				run.set("running", fmt.Sprintf("%s 产物门禁未通过，宽限期内复检：%s", stage, err.Error()))
				return nil
			}
			// 超过宽限期仍未落盘：收尾终端再暂停，避免一直占着 CLI 的内存。
			m.finishStage(run, stage, "completed")
			logPath := filepath.Join("artifacts", run.slug, ".agentdeck", "stages", stage+".log")
			run.set("paused", fmt.Sprintf("%s 声称完成，但%s（终端日志：%s）", stage, err.Error(), logPath))
			return nil
		}
		run.clearGateFail()
		// 门禁通过后再收尾：等人工确认或进入下一阶段时终端已经关掉，
		// 4G 服务器不会因为一个暂停的 run 常驻 500MB 的 CLI。
		m.finishStage(run, stage, "completed")
		if !cfg.Auto && gateStages[stage] && !run.isConfirmed(stage) {
			run.set("paused", fmt.Sprintf("%s 已完成，等待人工确认（终端已归档，确认后进入下一阶段）", stage))
			return nil
		}
		next := nextStage(stage)
		if next == "" {
			if err := patchState(path, func(mp map[string]any) {
				mp["current_stage"] = "FINAL"
				mp["last_event"] = "workflow_completed"
				mp["next_target"] = ""
				mp["updated_at"] = time.Now().Format(time.RFC3339)
			}); err != nil {
				return err
			}
			m.releaseLease(run)
			run.set("done", "所有阶段已完成")
			return nil
		}
		if err := patchState(path, func(mp map[string]any) {
			mp["current_stage"] = next
			mp["last_event"] = stage + "_completed"
			mp["next_target"] = stageMeta[next].Executor
			mp["updated_at"] = time.Now().Format(time.RFC3339)
		}); err != nil {
			return err
		}
		run.setStage(next)
		// 上一阶段的结论提示不能带到下一阶段，否则界面会把“已打回/重新执行”挂在错误阶段上。
		run.set("running", "")
		return nil

	case "failed", "blocked":
		// 审查 / 测试失败时沿回退边回到开发阶段，而不是直接停下。
		// 无论打回还是停下，本阶段终端都先归档回收。
		cfg := m.configFor(run.root)
		m.finishStage(run, stage, "failed")
		target := reworkTarget(stage)
		if target != "" && run.reworkCount(target) < cfg.maxReworks() {
			round := run.bumpRework(target)
			run.resetAttempt(target)
			if err := patchState(path, func(mp map[string]any) {
				mp["current_stage"] = target
				mp["last_event"] = stage + "_failed"
				mp["next_target"] = stageMeta[target].Executor
				setStageStatus(mp, target, "pending")
				// 打回后本阶段的失败结论不能再留成终态，否则返工完成后回到这里会被旧状态立刻判失败。
				setStageStatus(mp, stage, "pending")
				mp["updated_at"] = time.Now().Format(time.RFC3339)
			}); err != nil {
				return err
			}
			run.clearGateFail()
			run.setStage(target)
			run.set("running", fmt.Sprintf("%s 未通过，已打回 %s（第 %d 轮）",
				stageMeta[stage].Label, stageMeta[target].Label, round))
			return nil
		}
		run.set("paused", fmt.Sprintf("%s 失败，需要人工处理", stage))
		return nil
	}

	if run.sessionAlive(m, stage) {
		cfg := m.configFor(run.root)
		// 阶段硬超时：CLI 空转刷屏时「状态文件不动 + 终端无输出」永远不成立，
		// 必须按本轮派发时长兜底；终端输出活跃度不能绕过它。
		if timeout := cfg.stageTimeout(); timeout > 0 {
			if at, ok := run.dispatchedAt(stage); ok && !at.IsZero() && time.Since(at) > timeout {
				ran := time.Since(at)
				// 硬超时是安全上限：keepSessions 也必须真正关闭终端并解绑。
				m.finishStageForce(run, stage, "timeout")
				// 清掉派发记录，恢复后才会重新派发并重新计时。
				run.resetAttempt(stage)
				run.set("paused", fmt.Sprintf("%s 已运行 %d 分钟超过上限，终端已回收；点继续重开",
					stage, int(ran.Minutes())))
				return nil
			}
		}
		// CLI 还在跑，但状态文件长时间没动，多半是 TUI 在等用户回答。
		// 等待太久就把终端归档回收，点“继续”时再重开一个。
		if recycle := cfg.idleRecycle(); recycle > 0 && !cfg.KeepSessions &&
			idle > recycle && idle > 4*time.Minute {
			outIdle := time.Duration(0)
			if id := run.session(stage); id != "" {
				outIdle = m.sessionIdle(id)
			}
			// 终端还在反复输出（TUI 动画）只说明进程活着，不代表任务有进展；
			// 两样都静止超过阈值才回收，避免误杀真的在跑的长任务。
			if outIdle >= recycle {
				m.finishStage(run, stage, "idle")
				// 回收是人工暂停的休息，不是启动失败；恢复后重新给足重试额度。
				run.resetAttempt(stage)
				run.set("paused", fmt.Sprintf("%s 已 %d 分钟没有进展，终端已归档并回收；点继续重开",
					stage, int(idle.Minutes())))
				return nil
			}
		}
		if idle > 4*time.Minute {
			run.set("waiting", fmt.Sprintf("%s 已 %d 分钟没有进展，可能在等你输入", stage, int(idle.Minutes())))
		} else if run.state() == "waiting" {
			run.set("running", "")
		}
		return nil
	}
	if run.state() == "waiting" {
		run.set("running", "")
	}
	if attempts, at := run.attempt(stage); attempts >= 3 && !at.IsZero() {
		run.set("error", fmt.Sprintf("%s 连续 %d 次启动失败", stage, attempts))
		return nil
	}
	if attempts, at := run.attempt(stage); attempts > 0 && time.Since(at) < 6*time.Second {
		return nil
	}
	return m.dispatch(run, stage)
}
