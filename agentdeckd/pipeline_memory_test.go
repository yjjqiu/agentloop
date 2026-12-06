package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// stubPty 是测试用的假终端：不启动进程，只记录 close。
type stubPty struct {
	closed bool
	closes int
}

func (p *stubPty) Read([]byte) (int, error)             { return 0, io.EOF }
func (p *stubPty) Write(b []byte) (int, error)          { return len(b), nil }
func (p *stubPty) Resize(int, int) error                { return nil }
func (p *stubPty) Wait(context.Context) (uint32, error) { return 0, nil }
func (p *stubPty) Close() error                         { p.closed = true; p.closes++; return nil }
func (p *stubPty) PID() int                             { return 0 }

func newPipelineTestManager(root string) (*PipelineManager, *pipelineRun) {
	app := &App{
		sessions: NewSessionManager(),
		config:   &Config{Pipelines: map[string]PipelineConfig{}},
	}
	m := &PipelineManager{
		app:        app,
		runs:       map[string]*pipelineRun{},
		live:       map[string]struct{}{},
		instanceID: "test-instance",
	}
	run := &pipelineRun{
		root:       root,
		slug:       "demo",
		runID:      "test-run",
		status:     "running",
		sessions:   map[string]string{},
		attempts:   map[string]int{},
		dispatched: map[string]time.Time{},
		confirmed:  map[string]bool{},
		reworks:    map[string]int{},
		editions:   map[string]string{},
	}
	return m, run
}

func addPipelineTestSession(m *PipelineManager, id, output, state string) *Session {
	s := &Session{ID: id, subs: map[chan Event]struct{}{}, pty: &stubPty{}, state: state}
	s.appendBuffer([]byte(output))
	m.app.sessions.items[id] = s
	return s
}

// TestMaxLiveTerminalsConfig 覆盖显式配置和按内存自动兜底。
func TestMaxLiveTerminalsConfig(t *testing.T) {
	if got := (PipelineConfig{MaxLiveTerminals: 3}).maxLiveTerminals(); got != 3 {
		t.Fatalf("显式配置应生效，得到 %d", got)
	}
	if got := (PipelineConfig{}).maxLiveTerminals(); got < 1 {
		t.Fatalf("自动模式至少允许 1 个终端，得到 %d", got)
	}
}

// TestIdleRecycleConfig 覆盖默认 30 分钟和负数关闭。
func TestIdleRecycleConfig(t *testing.T) {
	cases := []struct {
		min  int
		want time.Duration
	}{
		{-1, 0},
		{0, 30 * time.Minute},
		{10, 10 * time.Minute},
	}
	for _, tc := range cases {
		if got := (PipelineConfig{IdleRecycleMin: tc.min}).idleRecycle(); got != tc.want {
			t.Errorf("IdleRecycleMin=%d → %v，期望 %v", tc.min, got, tc.want)
		}
	}
}

// TestPipelineSlots 校验并发上限和幂等申请，防止槽位泄漏把后续阶段永久卡住。
func TestPipelineSlots(t *testing.T) {
	m, first := newPipelineTestManager(t.TempDir())
	second := &pipelineRun{root: first.root, slug: "other"}

	if !m.acquireSlot(first, "TASK-01", 1) {
		t.Fatal("空位时应拿到槽位")
	}
	if !m.acquireSlot(first, "TASK-01", 1) {
		t.Fatal("同阶段重复申请应幂等成功")
	}
	if m.acquireSlot(second, "TASK-02", 1) {
		t.Fatal("超过上限时不应再拿到槽位")
	}
	if m.liveCount() != 1 {
		t.Fatalf("槽位计数应为 1，实际 %d", m.liveCount())
	}
	m.releaseSlot(first, "TASK-01")
	if m.liveCount() != 0 {
		t.Fatalf("释放后槽位计数应为 0，实际 %d", m.liveCount())
	}
	if !m.acquireSlot(second, "TASK-02", 1) {
		t.Fatal("释放后应能把槽位让给下一位")
	}
}

// TestFinishStageArchivesAndReleases 校验阶段收尾：归档日志与元信息、关闭终端、归还槽位。
func TestFinishStageArchivesAndReleases(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	session := addPipelineTestSession(m, "s1", "hello stage", "running")
	run.sessions["TASK-01"] = "s1"
	if !m.acquireSlot(run, "TASK-01", 2) {
		t.Fatal("应能拿到槽位")
	}

	m.finishStage(run, "TASK-01", "completed")

	if !session.pty.(*stubPty).closed {
		t.Fatal("keepSessions=false 时应关闭终端进程")
	}
	if m.app.sessions.Count() != 0 {
		t.Fatalf("会话应被移除，剩余 %d", m.app.sessions.Count())
	}
	if run.session("TASK-01") != "" {
		t.Fatal("阶段与会话的绑定应被清除")
	}
	if m.liveCount() != 0 {
		t.Fatalf("槽位应归还，实际仍占用 %d", m.liveCount())
	}

	dir := filepath.Join(root, "artifacts", "demo", ".agentdeck", "stages")
	logRaw, err := os.ReadFile(filepath.Join(dir, "TASK-01.log"))
	if err != nil {
		t.Fatalf("读取归档日志失败: %v", err)
	}
	if !strings.Contains(string(logRaw), "hello stage") {
		t.Fatalf("归档日志内容不对: %q", logRaw)
	}
	var meta stageArchiveMeta
	raw, err := os.ReadFile(filepath.Join(dir, "TASK-01.json"))
	if err != nil {
		t.Fatalf("读取归档元信息失败: %v", err)
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("解析归档元信息失败: %v", err)
	}
	if meta.Reason != "completed" || meta.Stage != "TASK-01" || meta.ArchivedAt == "" {
		t.Fatalf("归档元信息不完整: %+v", meta)
	}

	// 再次收尾必须幂等：绑定已经清空，不应重复写或报错。
	m.finishStage(run, "TASK-01", "completed")
}

// TestFinishStageKeepSessions 校验 keepSessions 只归档不关闭，但仍归还槽位。
func TestFinishStageKeepSessions(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	m.app.config.Pipelines[root] = PipelineConfig{KeepSessions: true}
	session := addPipelineTestSession(m, "s1", "keep me", "running")
	run.sessions["TASK-01"] = "s1"
	m.acquireSlot(run, "TASK-01", 2)

	m.finishStage(run, "TASK-01", "completed")

	if session.pty.(*stubPty).closed {
		t.Fatal("keepSessions=true 时不应关闭终端")
	}
	if m.app.sessions.Count() != 1 {
		t.Fatal("终端应保留在会话列表里")
	}
	if m.liveCount() != 0 {
		t.Fatalf("槽位仍应归还，实际占用 %d", m.liveCount())
	}
}

// TestFinishStageForceKeepSessions 校验硬超时即使 keepSessions=true 也强制关闭终端并解绑。
func TestFinishStageForceKeepSessions(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	m.app.config.Pipelines[root] = PipelineConfig{KeepSessions: true}
	session := addPipelineTestSession(m, "s1", "timeout", "running")
	run.sessions["TASK-01"] = "s1"
	m.acquireSlot(run, "TASK-01", 2)

	m.finishStageForce(run, "TASK-01", "timeout")

	if !session.pty.(*stubPty).closed {
		t.Fatal("硬超时即使 keepSessions=true 也应关闭终端")
	}
	if m.app.sessions.Count() != 0 {
		t.Fatalf("会话应被移除，剩余 %d", m.app.sessions.Count())
	}
	if run.session("TASK-01") != "" {
		t.Fatal("阶段与会话的绑定应被清除")
	}
	if m.liveCount() != 0 {
		t.Fatalf("槽位应归还，实际仍占用 %d", m.liveCount())
	}
}

// TestReconcileSessionsArchivesExited 校验进程已退出的终端会被补归档并释放槽位。
func TestReconcileSessionsArchivesExited(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	addPipelineTestSession(m, "s1", "bye", "exited")
	addPipelineTestSession(m, "s2", "still here", "running")
	run.sessions["TASK-01"] = "s1"
	run.sessions["TASK-02"] = "s2"
	m.acquireSlot(run, "TASK-01", 2)
	m.acquireSlot(run, "TASK-02", 2)

	m.reconcileSessions(run)

	if run.session("TASK-01") != "" {
		t.Fatal("已退出的终端应解除绑定")
	}
	if run.session("TASK-02") != "s2" {
		t.Fatal("还在运行的终端不应被回收")
	}
	if m.liveCount() != 1 {
		t.Fatalf("只应保留运行中终端的槽位，实际 %d", m.liveCount())
	}
	metaPath := filepath.Join(root, "artifacts", "demo", ".agentdeck", "stages", "TASK-01.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatalf("退出终端应留下归档元信息: %v", err)
	}
	if !strings.Contains(string(raw), `"exited"`) {
		t.Fatalf("收尾原因应为 exited：%s", raw)
	}
}

// TestSessionIdle 校验空闲时长来自最后一次输出。
func TestSessionIdle(t *testing.T) {
	m, _ := newPipelineTestManager(t.TempDir())
	addPipelineTestSession(m, "s1", "tick", "running")
	idle := m.sessionIdle("s1")
	if idle < 0 || idle > time.Minute {
		t.Fatalf("刚有输出的会话空闲时长应接近 0，实际 %v", idle)
	}
	if idle := m.sessionIdle("missing"); idle != 0 {
		t.Fatalf("不存在的会话应返回 0，实际 %v", idle)
	}
}

// TestEvictTerminalRuns 校验超过保留期的终态 run 被驱逐，活跃 / 新终态保留。
func TestEvictTerminalRuns(t *testing.T) {
	root := t.TempDir()
	m, _ := newPipelineTestManager(root)
	now := time.Now()

	oldRun := &pipelineRun{root: root, slug: "old", status: "done", terminalAt: now.Add(-2 * pipelineRunRetention)}
	newRun := &pipelineRun{root: root, slug: "new", status: "done", terminalAt: now.Add(-time.Minute)}
	activeRun := &pipelineRun{root: root, slug: "active", status: "running"}
	for _, run := range []*pipelineRun{oldRun, newRun, activeRun} {
		m.runs[pipeKey(root, run.slug)] = run
	}

	m.evictTerminalRunsLocked(now)

	if _, ok := m.runs[pipeKey(root, "old")]; ok {
		t.Fatal("超过保留期的终态 run 应被驱逐")
	}
	for _, slug := range []string{"new", "active"} {
		if _, ok := m.runs[pipeKey(root, slug)]; !ok {
			t.Fatalf("%s run 不应被驱逐", slug)
		}
	}
}

// TestResumeSurvivesConcurrentSnapshotEviction 用真实 Resume + 并发 Snapshot 覆盖
// 终态驱逐链路：Resume 取得 run 指针后、循环启动前，Snapshot 不能把它从 map 里驱逐。
func TestResumeSurvivesConcurrentSnapshotEviction(t *testing.T) {
	root := t.TempDir()
	m, _ := newPipelineTestManager(root)
	run := &pipelineRun{
		root:       root,
		slug:       "demo",
		runID:      "run-resume",
		status:     "stopped",
		terminalAt: time.Now().Add(-2 * pipelineRunRetention),
		sessions:   map[string]string{},
		attempts:   map[string]int{},
		dispatched: map[string]time.Time{},
		confirmed:  map[string]bool{},
		reworks:    map[string]int{},
		editions:   map[string]string{},
	}
	m.runs[pipeKey(root, run.slug)] = run

	oldTick := pipelineTick
	pipelineTick = time.Hour
	t.Cleanup(func() { pipelineTick = oldTick })

	oldWriter := leaseWriteFile
	writeStarted := make(chan struct{})
	releaseWrite := make(chan struct{})
	var once sync.Once
	leaseWriteFile = func(path string, data []byte, perm os.FileMode) error {
		once.Do(func() { close(writeStarted) })
		<-releaseWrite
		return oldWriter(path, data, perm)
	}
	t.Cleanup(func() { leaseWriteFile = oldWriter })

	errs := make(chan error, 1)
	go func() { errs <- m.Resume(root, run.slug) }()
	select {
	case <-writeStarted:
	case err := <-errs:
		t.Fatalf("Resume 在租约写入前就返回了: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("等待 Resume 进入租约写入超时")
	}

	// 此时 beginResume 已标记 resuming，Snapshot 的终态驱逐必须跳过这个 run。
	views := m.Snapshot(root)
	if len(views) != 1 || views[0].Slug != run.slug {
		t.Fatalf("恢复中的 run 不应被 Snapshot 驱逐，views=%+v", views)
	}
	if _, ok := m.runs[pipeKey(root, run.slug)]; !ok {
		t.Fatal("恢复中的 run 不应从 runs map 中消失")
	}

	close(releaseWrite)
	if err := <-errs; err != nil {
		t.Fatalf("Resume 失败: %v", err)
	}
	if !run.loopIsRunning() || run.state() != "running" {
		t.Fatalf("Resume 后应有运行中的循环，running=%v status=%q", run.loopIsRunning(), run.state())
	}
	if views := m.Snapshot(root); len(views) != 1 {
		t.Fatalf("Resume 完成后 run 仍应保留在 Snapshot 中，实际 %d 条", len(views))
	}
	run.stopAndWait(time.Second)
}

// TestEvictTerminalRunsCap 校验终态 run 数量超过上限时优先淘汰最旧的。
func TestEvictTerminalRunsCap(t *testing.T) {
	root := t.TempDir()
	m, _ := newPipelineTestManager(root)
	now := time.Now()
	for i := 0; i < maxRetainedTerminalRuns+5; i++ {
		slug := fmt.Sprintf("run-%d", i)
		m.runs[pipeKey(root, slug)] = &pipelineRun{
			root: root, slug: slug, status: "done",
			terminalAt: now.Add(time.Duration(i) * time.Second),
		}
	}
	m.evictTerminalRunsLocked(now)
	if len(m.runs) != maxRetainedTerminalRuns {
		t.Fatalf("终态 run 应被限制到 %d 个，实际 %d", maxRetainedTerminalRuns, len(m.runs))
	}
	if _, ok := m.runs[pipeKey(root, "run-0")]; ok {
		t.Fatal("最旧的终态 run 应先被驱逐")
	}
	if _, ok := m.runs[pipeKey(root, fmt.Sprintf("run-%d", maxRetainedTerminalRuns+4))]; !ok {
		t.Fatal("最新的终态 run 应保留")
	}
}

// TestMemoryAdmission 校验低可用内存拒绝新终端，读不到内存时按放行处理。
func TestMemoryAdmission(t *testing.T) {
	old := availableMemoryFn
	t.Cleanup(func() { availableMemoryFn = old })

	availableMemoryFn = func() uint64 { return minAvailableMemory - 1 }
	if err := memoryAdmissionError(); err == nil {
		t.Fatal("可用内存低于阈值时应拒绝启动终端")
	}
	availableMemoryFn = func() uint64 { return minAvailableMemory + 1 }
	if err := memoryAdmissionError(); err != nil {
		t.Fatalf("可用内存充足时应放行: %v", err)
	}
	availableMemoryFn = func() uint64 { return 0 }
	if err := memoryAdmissionError(); err != nil {
		t.Fatalf("读不到内存时应放行: %v", err)
	}
}
