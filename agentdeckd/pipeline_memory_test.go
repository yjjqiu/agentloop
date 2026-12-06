package main

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// stubPty 是测试用的假终端：不启动进程，只记录 close。
type stubPty struct{ closed bool }

func (p *stubPty) Read([]byte) (int, error)             { return 0, io.EOF }
func (p *stubPty) Write(b []byte) (int, error)          { return len(b), nil }
func (p *stubPty) Resize(int, int) error                { return nil }
func (p *stubPty) Wait(context.Context) (uint32, error) { return 0, nil }
func (p *stubPty) Close() error                         { p.closed = true; return nil }
func (p *stubPty) PID() int                             { return 0 }

func newPipelineTestManager(root string) (*PipelineManager, *pipelineRun) {
	app := &App{
		sessions: NewSessionManager(),
		config:   &Config{Pipelines: map[string]PipelineConfig{}},
	}
	m := &PipelineManager{
		app:  app,
		runs: map[string]*pipelineRun{},
		live: map[string]struct{}{},
	}
	run := &pipelineRun{
		root:       root,
		slug:       "demo",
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
