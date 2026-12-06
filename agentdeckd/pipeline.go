package main

// 流水线核心：阶段定义、运行态模型、调度循环和阶段推进（step）。

import (
	"bytes"
	"encoding/json"
	"errors"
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

// stateRetryWindow 是 workflow-state.json 读/写失败的容忍窗口：
// 外部 CLI 整文件写入时会短暂出现截断 JSON，不能一次失败就把 run 打成终态。
const stateRetryWindow = 30 * time.Second

// waitingDeadline 是内存 / 槽位不足时允许等待的最长时间，超时转人工处理。
const waitingDeadline = 30 * time.Minute

// minAvailableMemory 是派发新终端前要求的最低可用内存。
const minAvailableMemory = 512 << 20

// pipelineRunRetention 是终态 run 在内存 map 中的保留期，过期后从管理器驱逐。
// 变量形式便于测试缩短；生产保留 1 小时足够 UI 查看。
var pipelineRunRetention = time.Hour

// maxRetainedTerminalRuns 是终态 run 的数量上限，超出后按结束时间淘汰最旧的。
const maxRetainedTerminalRuns = 128

// pipelineTick 是调度轮询间隔；测试里会临时调小。
var pipelineTick = 2 * time.Second

// availableMemoryFn 是内存读取的测试注入点。
var availableMemoryFn = availableMemory

// errStateWriteRetry / errStateWriteAbort 是状态写失败的哨兵：
// 前者表示仍在重试窗口内，后者表示已超过窗口并设置了终态。
// 调度循环必须识别它们，不能把 handler 已经设置的终态再覆盖成普通 error。
var (
	errStateWriteRetry  = errors.New("workflow-state write retry")
	errStateWriteAbort  = errors.New("workflow-state write aborted")
	errLeaseWriteFailed = errors.New("lease renew failed")
	// errStepStale 表示 step 的代次 / 状态已经失效（Stop / 替换已发生）：
	// 调用方必须安静退出，不得再写状态文件或收尾终端。
	errStepStale = errors.New("step generation stale")
)

// memoryAdmissionError 返回当前是否允许启动新终端；0 表示平台读不到内存，按放行处理。
func memoryAdmissionError() error {
	avail := availableMemoryFn()
	if avail > 0 && avail < minAvailableMemory {
		return fmt.Errorf("可用内存不足（%dMB），暂缓启动终端", avail>>20)
	}
	return nil
}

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
	mu             sync.Mutex
	root           string
	slug           string
	status         string
	message        string
	stage          string
	sessions       map[string]string
	attempts       map[string]int
	dispatched     map[string]time.Time
	confirmed      map[string]bool
	reworks        map[string]int
	editions       map[string]string
	stateMtime     time.Time
	stateChanged   time.Time
	leaseAt        time.Time
	startedAt      time.Time
	gateStage      string    // 门禁连续失败对应的阶段
	gateFailSince  time.Time // 该阶段门禁首次失败时间，用于宽限期复检
	stateReadFail  time.Time // 状态文件首次读/解析失败时间
	stateWriteFail time.Time // 状态文件首次写失败时间
	waitingSince   time.Time // 内存/槽位不足开始等待的时间
	terminalAt     time.Time // 进入 done/stopped/error 的时间，用于保留期驱逐
	leaseFails     int       // 连续续租失败次数
	runID          string    // 本次 run 的唯一标识，用于租约归属校验
	lastGoodState  *wfStateSnapshot
	gen            int64 // 调度循环代次：过期循环不得再派发
	loopRunning    bool
	resuming       bool // Resume / Reject 正在恢复；此间终态驱逐必须跳过
	// mutMu 串行化会写状态文件 / 收尾终端的 step 与 Stop。Stop 先取得该锁，
	// 再标记 stopped 并推进代次，因此锁内不会再有旧 step 继续写回；锁外被
	// 代次校验挡下的 step 也必须在动作前复检。
	mutMu      sync.Mutex
	cancel     chan struct{}
	cancelOnce sync.Once
	loopDone   chan struct{}
}

// wfStateSnapshot 保留一份成功解析过的状态，供读失败时离线诊断。
type wfStateSnapshot struct {
	CurrentStage string                     `json:"current_stage"`
	LastEvent    string                     `json:"last_event"`
	RuntimeMode  string                     `json:"runtime_mode"`
	Stages       map[string]json.RawMessage `json:"stages"`
	SavedAt      string                     `json:"saved_at"`
}

func snapshotWFState(state wfState) *wfStateSnapshot {
	stages := make(map[string]json.RawMessage, len(state.Stages))
	for k, v := range state.Stages {
		stages[k] = v
	}
	return &wfStateSnapshot{
		CurrentStage: state.CurrentStage,
		LastEvent:    state.LastEvent,
		RuntimeMode:  state.RuntimeMode,
		Stages:       stages,
		SavedAt:      time.Now().Format(time.RFC3339),
	}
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
	r.setLocked(status, message)
	r.mu.Unlock()
}

// setLocked 在已持有 r.mu 时更新状态。
func (r *pipelineRun) setLocked(status, message string) {
	r.status = status
	r.message = message
	if isTerminalStatus(status) {
		if r.terminalAt.IsZero() {
			r.terminalAt = time.Now()
		}
	} else {
		r.terminalAt = time.Time{}
	}
}

// setIfCurrent 只在代次仍然有效且 run 尚未进入终态时更新状态。
// Stop 与调度循环的收尾写回会竞争，终态一旦写入就不再被 done/paused/error 覆盖。
func (r *pipelineRun) setIfCurrent(gen int64, status, message string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if gen != 0 && (!r.loopRunning || r.gen != gen) {
		return false
	}
	if isTerminalStatus(r.status) {
		return false
	}
	r.setLocked(status, message)
	return true
}

// stepValid 判断给定代次的 step 是否仍然允许写回状态 / 收尾终端。
// gen==0 表示测试 / 直接调用，只校验非终态。
func (r *pipelineRun) stepValid(gen int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if gen != 0 && (!r.loopRunning || r.gen != gen) {
		return false
	}
	return !isTerminalStatus(r.status)
}

// isTerminalStatus 判断状态是否属于不会自动恢复的终态。
func isTerminalStatus(status string) bool {
	return status == "done" || status == "stopped" || status == "error"
}

// terminalTime 返回进入终态的时间；非终态返回零值。
func (r *pipelineRun) terminalTime() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !isTerminalStatus(r.status) {
		return time.Time{}
	}
	return r.terminalAt
}

// terminalTimeUnlessResuming 与 terminalTime 相同，但恢复中的 run 返回零值。
// 与 beginResume 的标记在同一把锁下读取，保证 Resume 取得指针后不会立刻被驱逐。
func (r *pipelineRun) terminalTimeUnlessResuming() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resuming || !isTerminalStatus(r.status) {
		return time.Time{}
	}
	return r.terminalAt
}

// startTime 返回本 run 的开始时间，用于显式复用旧 workspace 时做产物新鲜度兜底。
func (r *pipelineRun) startTime() time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.startedAt
}

// rememberState 保存最后一份成功解析的状态。
func (r *pipelineRun) rememberState(state wfState) {
	snap := snapshotWFState(state)
	r.mu.Lock()
	r.lastGoodState = snap
	r.mu.Unlock()
}

// lastGoodSnapshot 返回最后一份良好状态的副本。
func (r *pipelineRun) lastGoodSnapshot() *wfStateSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.lastGoodState == nil {
		return nil
	}
	snap := *r.lastGoodState
	return &snap
}

// noteLeaseFailure 记录一次续租失败并返回连续失败次数。
func (r *pipelineRun) noteLeaseFailure() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.leaseFails++
	return r.leaseFails
}

// clearLeaseFailure 在续租成功后清空连续失败计数。
func (r *pipelineRun) clearLeaseFailure() {
	r.mu.Lock()
	r.leaseFails = 0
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

// noteStateReadFail 记录状态文件首次读取失败的时间，返回已持续多久。
func (r *pipelineRun) noteStateReadFail() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stateReadFail.IsZero() {
		r.stateReadFail = time.Now()
	}
	return time.Since(r.stateReadFail)
}

func (r *pipelineRun) clearStateReadFail() {
	r.mu.Lock()
	r.stateReadFail = time.Time{}
	r.mu.Unlock()
}

// noteStateWriteFail 记录状态文件首次写入失败的时间，返回已持续多久。
func (r *pipelineRun) noteStateWriteFail() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stateWriteFail.IsZero() {
		r.stateWriteFail = time.Now()
	}
	return time.Since(r.stateWriteFail)
}

func (r *pipelineRun) clearStateWriteFail() {
	r.mu.Lock()
	r.stateWriteFail = time.Time{}
	r.mu.Unlock()
}

// noteWaiting 记录因内存 / 槽位不足开始等待的时间；重复等待不重置计时。
func (r *pipelineRun) noteWaiting() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.waitingSince.IsZero() {
		r.waitingSince = time.Now()
	}
	return time.Since(r.waitingSince)
}

func (r *pipelineRun) clearWaiting() {
	r.mu.Lock()
	r.waitingSince = time.Time{}
	r.mu.Unlock()
}

func (r *pipelineRun) waitingFor() (time.Duration, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.waitingSince.IsZero() {
		return 0, false
	}
	return time.Since(r.waitingSince), true
}

// PipelineManager 负责按阶段把 CLI 拉起来并推进 workflow-state.json。
type PipelineManager struct {
	app        *App
	mu         sync.Mutex
	runs       map[string]*pipelineRun
	instanceID string
	// lifecycleMu 串行化 Start / Stop / Resume / Reject，避免同一 run 被并发替换；
	// 锁住整个 Start（包括等旧循环退出）才可能真正保证「同一 key 只有一个活跃循环」。
	lifecycleMu sync.Mutex
	loops       int // 当前存活的调度循环数，测试和诊断用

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
	RunID     string `json:"run_id"`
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
func (m *PipelineManager) SetConfig(root string, cfg PipelineConfig) error {
	return m.app.config.SetPipeline(root, cfg)
}

// Snapshot 返回该项目所有正在跑（或跑过）的流水线。
func (m *PipelineManager) Snapshot(root string) []PipelineRunView {
	m.mu.Lock()
	m.evictTerminalRunsLocked(time.Now())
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

// evictTerminalRunsLocked 驱逐超过保留期的终态 run，并限制终态 run 数量；
// 调用方必须持有 m.mu。循环计数器 / 槽位等由各自机制负责，这里只回收 map 条目。
func (m *PipelineManager) evictTerminalRunsLocked(now time.Time) {
	type terminalRun struct {
		key string
		at  time.Time
	}
	items := make([]terminalRun, 0, len(m.runs))
	for key, run := range m.runs {
		// 恢复中的 run 不能被驱逐：Resume 已取得指针，正要重新拉起循环。
		at := run.terminalTimeUnlessResuming()
		if at.IsZero() {
			continue
		}
		if now.Sub(at) > pipelineRunRetention {
			delete(m.runs, key)
			continue
		}
		items = append(items, terminalRun{key: key, at: at})
	}
	if len(items) <= maxRetainedTerminalRuns {
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].at.Before(items[j].at) })
	for i := 0; i < len(items)-maxRetainedTerminalRuns; i++ {
		delete(m.runs, items[i].key)
	}
}

// loop 是某个代次的调度循环。代次 / cancel 由 claimLoop 独占分配，
// 过期循环（run 被替换或 stop 已推进代次）不会续租，也不会再派发终端。
func (m *PipelineManager) loop(run *pipelineRun, gen int64, cancel <-chan struct{}, done chan struct{}) {
	// 先注册循环计数再 retire：retireLoop 关闭 done 时，计数已经归零，
	// 等待方（stopAndWait）返回后不会看到幽灵循环。
	defer run.retireLoop(done)
	m.mu.Lock()
	m.loops++
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		m.loops--
		m.mu.Unlock()
	}()
	ticker := time.NewTicker(pipelineTick)
	defer ticker.Stop()
	for {
		select {
		case <-cancel:
			return
		case <-ticker.C:
			if !run.loopCurrent(gen) {
				return
			}
			status := run.state()
			// done / stopped / error 是终态：不再续租、不再 2 秒空转。
			// run 对象按保留期留在管理器里供 UI 查看，Resume / Start 会重新 claim 循环。
			if isTerminalStatus(status) {
				return
			}
			// 没有可派发的租约（未持有 / 续租失败）时，这一轮不得碰终端：
			// 继续 step 会在租约已被接管的情况下与另一个实例重复驱动。
			if !m.renewLease(run, gen) {
				continue
			}
			// 暂停 / 等待的 run 也要回收自行退出的终端，否则槽位会被一直占着。
			// 回收同样要受 Stop 的变更锁 / 代次约束，不能在 stopped 之后关终端。
			m.reconcileSessionsFor(run, gen)
			if !run.loopCurrent(gen) {
				return
			}
			status = run.state()
			if status != "running" && status != "waiting" {
				continue
			}
			if err := m.step(run, gen); err != nil {
				// 状态写失败由 handler 负责：窗口内保持 running/暂停推进，
				// 超时后已经设置终态，调用方返回的哨兵不能被这里覆盖。
				// errStepStale 说明 Stop / 替换已经发生，同样静默退出本轮。
				if errors.Is(err, errStateWriteRetry) || errors.Is(err, errStateWriteAbort) ||
					errors.Is(err, errStepStale) {
					continue
				}
				// 代次失效或已进入终态时 setIfCurrent 会拒绝写回，避免把 stopped 覆盖成 error。
				run.setIfCurrent(gen, "error", err.Error())
			}
		}
	}
}

// activeLoopCount 返回当前存活的调度循环数。
func (m *PipelineManager) activeLoopCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.loops
}

// claimLoop 原子地占住这个 run 的唯一调度循环，并推进代次。
// 并发 Resume / Start 只有一个能成功，从而避免同一 run 双开循环、双派终端。
func (r *pipelineRun) claimLoop() (gen int64, cancel chan struct{}, done chan struct{}, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loopRunning {
		return 0, nil, nil, false
	}
	r.loopRunning = true
	r.gen++
	r.status = "running" // 原子完成 stopped/终态 → running，并占住唯一循环
	r.cancel = make(chan struct{})
	r.cancelOnce = sync.Once{}
	r.loopDone = make(chan struct{})
	return r.gen, r.cancel, r.loopDone, true
}

// retireLoop 在循环真正退出时清掉 loopRunning，并通知等待中的 Start / Resume。
func (r *pipelineRun) retireLoop(done chan struct{}) {
	r.mu.Lock()
	if r.loopDone == done {
		r.loopRunning = false
		close(done)
	}
	r.mu.Unlock()
}

// loopCurrent 判断给定代次的循环是否仍然有效。
func (r *pipelineRun) loopCurrent(gen int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.loopRunning && r.gen == gen
}

func (r *pipelineRun) loopIsRunning() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.loopRunning
}

func (m *PipelineManager) step(run *pipelineRun, gen int64) error {
	// gen==0 表示测试 / 直接调用，不做循环代次校验；正常调度必须持有有效代次。
	if gen != 0 && !run.loopCurrent(gen) {
		return nil
	}
	// 与 Stop 的变更锁串行化：Stop 返回前一定没有在途 step 还在写状态或关终端。
	run.mutMu.Lock()
	defer run.mutMu.Unlock()
	// 等到锁之后再复检一次：Stop 可能趁我们等待时已经标记 stopped / 推进代次。
	if !run.stepValid(gen) {
		return nil
	}
	if m.checkWaitingDeadline(run) {
		return nil
	}
	state, path, err := readState(run.root, run.slug)
	if err != nil {
		return m.handleStateReadFailure(run, err)
	}
	run.clearStateReadFail()
	run.rememberState(state)
	idle := run.noteState(fileMtime(path))
	if state.LastEvent == "workflow_completed" || state.CurrentStage == "FINAL" {
		// 完成事件不能绕过阶段模型：未知 current_stage 即使所有状态都已完成也要拦截。
		if stage := state.CurrentStage; stage != "" && stage != "FINAL" && stage != "SOLO" && stageIndex(stage) < 0 {
			run.set("paused", fmt.Sprintf(
				"workflow-state.json 的 current_stage=%q 不在阶段模型里，已暂停等待人工处理", stage))
			return nil
		}
		if pending := nextPending(state); pending != "" {
			run.set("paused", fmt.Sprintf(
				"workflow-state.json 声称工作流已完成，但 %s 还不是 completed/passed，状态不一致，请人工处理", pending))
			return nil
		}
		// 完成前必须对最终阶段执行同一套产物 + 交接包门禁；
		// 显式复用旧 workspace 时，最终阶段产物还必须是本 run 开始之后写的。
		if err := m.checkFinalCompletionGate(run, state); err != nil {
			if waited := run.noteGateFail("FINAL"); waited < gateGracePeriod {
				run.set("running", fmt.Sprintf("工作流声称完成，但最终阶段门禁未通过，宽限期内复检：%s", err.Error()))
				return nil
			}
			if !m.finishStageCurrent(run, gen, finalStage(), "completed") {
				return nil
			}
			run.set("paused", fmt.Sprintf("工作流声称完成，但最终阶段门禁持续未通过：%s", err.Error()))
			return nil
		}
		run.clearGateFail()
		// 外部只写了 FINAL 而终端还开着时，完成前也按正常语义收尾。
		if !m.finishStageCurrent(run, gen, finalStage(), "completed") {
			return nil
		}
		m.releaseLease(run)
		run.set("done", "工作流已完成")
		return nil
	}

	stage := state.CurrentStage
	if stage == "" || stage == "SOLO" {
		stage = nextPending(state)
	} else if stageIndex(stage) < 0 {
		// 未知阶段不能按零值 stageMeta 派发：那会让门禁走 artifacts/<slug> 的宽泛兜底。
		run.set("paused", fmt.Sprintf(
			"workflow-state.json 的 current_stage=%q 不在阶段模型里，已暂停等待人工处理", stage))
		return nil
	}
	if stage == "" {
		m.releaseLease(run)
		run.set("done", "所有阶段已完成")
		return nil
	}
	if gen != 0 && !run.loopCurrent(gen) {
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
				if perr := m.patchRunState(run, gen, path, func(mp map[string]any) {
					setStageStatus(mp, stage, "pending")
					mp["updated_at"] = time.Now().Format(time.RFC3339)
				}); perr != nil {
					return perr
				}
				run.set("running", fmt.Sprintf("已确认，重新执行 %s", stageMeta[stage].Label))
				// 重跑前先按既有语义收尾：keepSessions=false 时关掉旧进程，
				// keepSessions=true 时保留原会话，让 dispatch 里的 reuseSession 继续复用。
				if !m.finishStageCurrent(run, gen, stage, "completed") {
					return nil
				}
				// 主动重派一次：原会话可能还活着，不能让 sessionAlive 把重跑挡在门外。
				return m.dispatch(run, stage, gen)
			}
			// agent 可能先写 state、过几分钟才落盘产物：先给宽限期并保持 running
			// 继续复检，只有连续失败超过宽限期才暂停，避免晚到的产物把 run 卡死。
			if waited := run.noteGateFail(stage); waited < gateGracePeriod {
				run.set("running", fmt.Sprintf("%s 产物门禁未通过，宽限期内复检：%s", stage, err.Error()))
				return nil
			}
			// 超过宽限期仍未落盘：收尾终端再暂停，避免一直占着 CLI 的内存。
			if !m.finishStageCurrent(run, gen, stage, "completed") {
				return nil
			}
			logPath := filepath.Join("artifacts", run.slug, ".agentdeck", "stages", stage+".log")
			run.set("paused", fmt.Sprintf("%s 声称完成，但%s（终端日志：%s）", stage, err.Error(), logPath))
			return nil
		}
		run.clearGateFail()
		// 门禁通过后再收尾：等人工确认或进入下一阶段时终端已经关掉，
		// 4G 服务器不会因为一个暂停的 run 常驻 500MB 的 CLI。
		if !m.finishStageCurrent(run, gen, stage, "completed") {
			return nil
		}
		if !cfg.Auto && gateStages[stage] && !run.isConfirmed(stage) {
			run.set("paused", fmt.Sprintf("%s 已完成，等待人工确认（终端已归档，确认后进入下一阶段）", stage))
			return nil
		}
		next := nextStage(stage)
		if next == "" {
			if err := m.patchRunState(run, gen, path, func(mp map[string]any) {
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
		if err := m.patchRunState(run, gen, path, func(mp map[string]any) {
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
		if !m.finishStageCurrent(run, gen, stage, "failed") {
			return nil
		}
		target := reworkTarget(stage)
		if target != "" && run.reworkCount(target) < cfg.maxReworks() {
			round := run.bumpRework(target)
			run.resetAttempt(target)
			if err := m.patchRunState(run, gen, path, func(mp map[string]any) {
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
				if !m.finishStageForceCurrent(run, gen, stage, "timeout") {
					return nil
				}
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
				if !m.finishStageCurrent(run, gen, stage, "idle") {
					return nil
				}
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
	return m.dispatch(run, stage, gen)
}

// patchRunState 写状态文件；失败按有限重试窗口处理，不能把一次冲突直接打成终态。
// 无论窗口内外都返回非 nil 错误，让调用方立即停止推进（不得释放租约 / 标 done / 切阶段）。
func (m *PipelineManager) patchRunState(run *pipelineRun, gen int64, path string, mutate func(map[string]any)) error {
	// 状态写回前复检：Stop / 替换之后绝不能再把旧 step 的结果落盘。
	if !run.stepValid(gen) {
		return errStepStale
	}
	if err := patchState(path, mutate); err != nil {
		return m.handleStateWriteFailure(run, err)
	}
	run.clearStateWriteFail()
	return nil
}

// finishStageCurrent 只在代次 / 状态仍有效时收尾终端；Stop 之后绝不关闭 PTY。
func (m *PipelineManager) finishStageCurrent(run *pipelineRun, gen int64, stage, reason string) bool {
	if !run.stepValid(gen) {
		return false
	}
	m.finishStage(run, stage, reason)
	return true
}

// finishStageForceCurrent 是硬超时收尾的代次安全版本。
func (m *PipelineManager) finishStageForceCurrent(run *pipelineRun, gen int64, stage, reason string) bool {
	if !run.stepValid(gen) {
		return false
	}
	m.finishStageForce(run, stage, reason)
	return true
}

// handleStateReadFailure：state 读/解析失败在窗口内保持 running 并重试；
// 超时后转 paused（不是终止态 error），保留最后一份良好状态与诊断文件，租约继续持有。
func (m *PipelineManager) handleStateReadFailure(run *pipelineRun, err error) error {
	stage := run.currentStage()
	cfg := m.configFor(run.root)
	// 状态文件不可读时，阶段硬超时仍然生效。
	if stage != "" && cfg.stageTimeout() > 0 {
		if at, ok := run.dispatchedAt(stage); ok && !at.IsZero() && time.Since(at) > cfg.stageTimeout() {
			m.finishStageForce(run, stage, "timeout")
			run.resetAttempt(stage)
			run.set("paused", fmt.Sprintf("%s 已运行超过上限且状态文件不可读，终端已回收；点继续重开", stage))
			return nil
		}
	}
	waited := run.noteStateReadFail()
	if waited < stateRetryWindow {
		run.set("running", fmt.Sprintf("状态文件暂时不可读，等待重试：%v", err))
		return nil
	}
	if stage != "" {
		m.finishStageForce(run, stage, "state-error")
	}
	diag := m.writeStateReadDiagnostic(run, err)
	msg := fmt.Sprintf("workflow-state.json 持续 %d 秒不可读，已暂停调度并回收终端：%v",
		int(waited.Seconds()), err)
	if diag != "" {
		msg += "；最后良好状态与诊断已保存到 " + diag
	}
	run.set("paused", msg)
	return nil
}

// writeStateReadDiagnostic 把最后一份良好状态、错误和失败时间写到 .agentdeck 下，供人工排查。
func (m *PipelineManager) writeStateReadDiagnostic(run *pipelineRun, readErr error) string {
	if run == nil {
		return ""
	}
	dir := filepath.Join(run.root, "artifacts", run.slug, ".agentdeck")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	doc := map[string]any{
		"failed_at": time.Now().Format(time.RFC3339),
		"error":     readErr.Error(),
		"path":      filepath.Join(run.root, "artifacts", run.slug, "workflow-state.json"),
	}
	if snap := run.lastGoodSnapshot(); snap != nil {
		doc["last_good_state"] = snap
	}
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return ""
	}
	path := filepath.Join(dir, "state-read-failure.json")
	if err := atomicWriteFile(path, append(raw, '\n'), 0o644); err != nil {
		return ""
	}
	return path
}

// handleStateWriteFailure：patchState 的临时冲突 / 截断也会出现，窗口内返回可重试哨兵，
// 超时后设置终态并返回中止哨兵，调用方据此停止推进而不会覆盖 terminal 状态。
func (m *PipelineManager) handleStateWriteFailure(run *pipelineRun, err error) error {
	waited := run.noteStateWriteFail()
	if waited < stateRetryWindow {
		run.set("running", fmt.Sprintf("状态文件暂时无法写入，等待重试：%v", err))
		return fmt.Errorf("%w: %v", errStateWriteRetry, err)
	}
	stage := run.currentStage()
	if stage != "" {
		m.finishStageForce(run, stage, "state-error")
	}
	run.set("error", fmt.Sprintf("workflow-state.json 持续 %d 秒无法写入，已停止调度并回收终端：%v",
		int(waited.Seconds()), err))
	m.releaseLease(run)
	return fmt.Errorf("%w: %v", errStateWriteAbort, err)
}
