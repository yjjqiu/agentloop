package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func withFastPipelineTick(t *testing.T) {
	t.Helper()
	old := pipelineTick
	pipelineTick = 10 * time.Millisecond
	t.Cleanup(func() { pipelineTick = old })
}

// keepLeaseFresh 让测试里的 run 在 25 秒续租窗口内，避免没有租约文件时
// 快速 tick 触发“续租连续失败”暂停，干扰本来要验证的生命周期逻辑。
func keepLeaseFresh(run *pipelineRun) {
	run.mu.Lock()
	run.leaseAt = time.Now()
	run.mu.Unlock()
}

// TestConcurrentResumeSingleLoop 校验并发 Resume 只会 claim 一个调度循环。
func TestConcurrentResumeSingleLoop(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	withFastPipelineTick(t)
	run.set("stopped", "已停止")
	keepLeaseFresh(run)
	m.runs[pipeKey(root, run.slug)] = run

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.Resume(root, run.slug)
		}()
	}
	wg.Wait()
	time.Sleep(50 * time.Millisecond)

	run.mu.Lock()
	gen, running := run.gen, run.loopRunning
	run.mu.Unlock()
	if gen != 1 {
		t.Fatalf("并发 Resume 应只启动 1 个循环，代次实际为 %d", gen)
	}
	if !running {
		t.Fatal("Resume 后应有一个存活的调度循环")
	}
	if got := run.state(); got != "running" {
		t.Fatalf("Resume 后状态应为 running，实际 %q", got)
	}

	run.stopAndWait(time.Second)
}

// TestStaleGenerationCannotDispatch 校验 stop 推进代次后，旧循环不能再派发终端。
func TestStaleGenerationCannotDispatch(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	gen, _, done, ok := run.claimLoop()
	if !ok {
		t.Fatal("首次 claimLoop 应成功")
	}
	run.stop() // 推进代次，使 gen 过期

	if err := m.dispatch(run, "TASK-01", gen); err != nil {
		t.Fatalf("过期派发应安静返回，实际错误: %v", err)
	}
	if run.session("TASK-01") != "" {
		t.Fatal("过期循环不应绑定新终端")
	}
	if run.state() == "error" {
		t.Fatal("过期循环不应把 run 打成 error")
	}
	run.retireLoop(done)
}

// TestLoopExitsOnTerminalStatus 校验 done/stopped/error 后循环退出，不再空转续租。
func TestLoopExitsOnTerminalStatus(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	withFastPipelineTick(t)
	gen, cancel, done, ok := run.claimLoop()
	if !ok {
		t.Fatal("claimLoop 应成功")
	}
	go m.loop(run, gen, cancel, done)
	run.set("done", "完成")

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("终态后调度循环应在下一个 tick 退出")
	}
	if run.loopIsRunning() {
		t.Fatal("循环退出后 loopRunning 应为 false")
	}
}

// TestResumeRestartsLoopAfterTerminal 校验终态循环退出后 Resume 仍能重新拉起。
func TestResumeRestartsLoopAfterTerminal(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	withFastPipelineTick(t)
	m.runs[pipeKey(root, run.slug)] = run

	gen, cancel, done, ok := run.claimLoop()
	if !ok {
		t.Fatal("claimLoop 应成功")
	}
	go m.loop(run, gen, cancel, done)
	run.set("done", "完成")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("循环未退出")
	}

	keepLeaseFresh(run)
	m.Resume(root, run.slug)
	time.Sleep(50 * time.Millisecond)
	if !run.loopIsRunning() || run.state() != "running" {
		t.Fatalf("终态后 Resume 应重新拉起循环，running=%v status=%q", run.loopIsRunning(), run.state())
	}
	run.mu.Lock()
	newGen := run.gen
	run.mu.Unlock()
	if newGen != gen+1 {
		t.Fatalf("Resume 应推进循环代次，旧=%d 新=%d", gen, newGen)
	}
	run.stopAndWait(time.Second)
}

// TestAcquireLeaseFailureDoesNotUpdateTime 校验租约写失败时 leaseAt 不前进（续租会持续重试并暴露问题）。
func TestAcquireLeaseFailureDoesNotUpdateTime(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	m.instanceID = "test-instance"
	run.runID = "run-1"
	// artifacts 是一个文件而不是目录，MkdirAll 必然失败。
	if err := os.WriteFile(filepath.Join(root, "artifacts"), []byte("blocked"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := m.acquireLease(run, false); err == nil {
		t.Fatal("租约写失败应返回 error")
	}
	run.mu.Lock()
	leaseAt := run.leaseAt
	run.mu.Unlock()
	if !leaseAt.IsZero() {
		t.Fatal("写失败时不应更新 leaseAt")
	}
}

// TestAcquireLeaseAtomic 校验成功的租约是完整 JSON，且能被 activeLease 认出。
func TestAcquireLeaseAtomic(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	m.instanceID = "test-instance"
	run.runID = "run-1"
	if err := m.acquireLease(run, false); err != nil {
		t.Fatal(err)
	}
	lease := activeLease(root, run.slug)
	if lease.Owner != "test-instance" || lease.Slug != run.slug || lease.RunID != "run-1" {
		t.Fatalf("租约内容不对: %+v", lease)
	}
	entries, err := os.ReadDir(filepath.Join(root, "artifacts", run.slug, ".agentdeck"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".tmp") || entry.Name() == "lease.json.lock" {
			t.Fatalf("不应残留临时文件 / 锁文件: %s", entry.Name())
		}
	}
}

// TestStartRejectsInvalidSlug 校验显式 slug 不能带路径分隔符或 ..。
func TestStartRejectsInvalidSlug(t *testing.T) {
	root := t.TempDir()
	m, _ := newPipelineTestManager(root)
	for _, slug := range []string{"../evil", "a/b", `a\b`, ".", ".."} {
		_, err := m.Start(root, slug, "", false)
		if err == nil || !strings.Contains(err.Error(), "slug 不合法") {
			t.Fatalf("slug %q 应被拒绝，实际: %v", slug, err)
		}
	}
}

// TestConcurrentStartSingleActiveLoop 直接并发调用 Start：lifecycleMu + claimLoop
// 必须保证最终只留下一个活跃调度循环，且没有 panic / 双开。
func TestConcurrentStartSingleActiveLoop(t *testing.T) {
	root := t.TempDir()
	slug, err := createRunWorkspace(root, "并发启动")
	if err != nil {
		t.Fatal(err)
	}
	m, _ := newPipelineTestManager(root)
	// 测试只需要验证循环归属，不要真的走到派发 PTY。
	oldTick := pipelineTick
	pipelineTick = time.Hour
	t.Cleanup(func() { pipelineTick = oldTick })

	const starts = 8
	var wg sync.WaitGroup
	panics := make(chan any, starts)
	errs := make(chan error, starts)
	for i := 0; i < starts; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					panics <- r
				}
			}()
			_, err := m.Start(root, slug, "", false)
			errs <- err
		}()
	}
	wg.Wait()
	close(panics)
	close(errs)
	for p := range panics {
		t.Fatalf("并发 Start 不应 panic: %v", p)
	}
	for err := range errs {
		if err != nil {
			t.Fatalf("并发 Start 失败: %v", err)
		}
	}

	// 最后一个循环由 goroutine 注册，可能比 Start 返回稍晚。
	deadline := time.Now().Add(time.Second)
	for m.activeLoopCount() != 1 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if got := m.activeLoopCount(); got != 1 {
		t.Fatalf("并发 Start 后应只剩 1 个活跃循环，实际 %d", got)
	}
	m.mu.Lock()
	run := m.runs[pipeKey(root, slug)]
	m.mu.Unlock()
	if run == nil {
		t.Fatal("最终 run 应仍在 m.runs 中")
	}
	run.mu.Lock()
	gen, running := run.gen, run.loopRunning
	run.mu.Unlock()
	if !running || gen != 1 {
		t.Fatalf("最终 run 应有唯一循环，running=%v gen=%d", running, gen)
	}

	m.Stop(root, slug)
	stopDeadline := time.Now().Add(time.Second)
	for m.activeLoopCount() != 0 && time.Now().Before(stopDeadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := m.activeLoopCount(); got != 0 {
		t.Fatalf("Stop 后循环应退出，仍剩 %d", got)
	}
}

// TestResumeReacquiresLeaseAfterStop 校验 Stop 释放租约后，Resume 会重新获取租约。
func TestResumeReacquiresLeaseAfterStop(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	m.runs[pipeKey(root, run.slug)] = run
	if err := m.acquireLease(run, false); err != nil {
		t.Fatal(err)
	}
	m.Stop(root, run.slug)
	if lease := activeLease(root, run.slug); lease.Owner != "" {
		t.Fatalf("Stop 后租约应被释放，实际仍由 %s 持有", lease.Owner)
	}

	if err := m.Resume(root, run.slug); err != nil {
		t.Fatalf("Stop 后 Resume 应重新获取租约: %v", err)
	}
	lease := activeLease(root, run.slug)
	if lease.Owner != m.instanceID || lease.RunID != run.runID {
		t.Fatalf("Resume 后租约应归本实例 / 本 run，实际 %+v", lease)
	}
	if !run.loopIsRunning() {
		t.Fatal("Resume 后应有一个调度循环")
	}
	run.stopAndWait(time.Second)
}

// TestResumeFailsWhenLeaseOwnedByOther 校验租约被另一实例持有时拒绝恢复，且不启动循环。
func TestResumeFailsWhenLeaseOwnedByOther(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	m.runs[pipeKey(root, run.slug)] = run
	run.set("stopped", "已停止")

	dir := filepath.Join(root, "artifacts", run.slug, ".agentdeck")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	doc := leaseDoc{
		Owner:     "other-instance",
		RunID:     "other-run",
		Slug:      run.slug,
		UpdatedAt: time.Now().Format(time.RFC3339),
		ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339),
	}
	raw, _ := json.Marshal(doc)
	if err := os.WriteFile(leasePath(root, run.slug), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}

	err := m.Resume(root, run.slug)
	if err == nil || !strings.Contains(err.Error(), "租约") {
		t.Fatalf("租约被他人持有时 Resume 应返回明确错误，实际: %v", err)
	}
	if run.loopIsRunning() {
		t.Fatal("恢复失败时不应启动调度循环")
	}
	if got := run.state(); got != "stopped" {
		t.Fatalf("恢复失败不应改状态，实际 %q", got)
	}
}

// TestRenewLeaseFailureBlocksDispatch 校验续租失败时循环不再执行 step。
// 用一个不存在的 agent 作探针：一旦 step 被调用就会把 run 打成 error。
func TestRenewLeaseFailureBlocksDispatch(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	m.app.config.Pipelines[root] = PipelineConfig{StageAgents: map[string]StageAgent{
		"TASK-01": {Agent: "definitely-not-an-agent"},
	}}
	dir := filepath.Join(root, "artifacts", run.slug)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	state := map[string]any{
		"current_stage": "TASK-01",
		"last_event":    "workflow_initialized",
		"stages": map[string]any{
			"TASK-01": map[string]any{"status": "pending"},
		},
	}
	raw, _ := json.Marshal(state)
	if err := os.WriteFile(filepath.Join(dir, "workflow-state.json"), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	withFastPipelineTick(t)

	gen, cancel, done, ok := run.claimLoop()
	if !ok {
		t.Fatal("claimLoop 应成功")
	}
	go m.loop(run, gen, cancel, done)

	deadline := time.Now().Add(2 * time.Second)
	for run.state() == "running" && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	got := run.state()
	if got == "error" {
		t.Fatal("续租失败时循环仍执行了 step（run 被打成 error）")
	}
	if got != "paused" {
		t.Fatalf("连续续租失败后应暂停，实际 %q", got)
	}
	if !strings.Contains(runMessage(run), "租约续租") {
		t.Fatalf("暂停原因应说明租约续租失败: %q", runMessage(run))
	}
	if m.app.sessions.Count() != 0 {
		t.Fatalf("没有租约时不应派发终端，实际有 %d 个会话", m.app.sessions.Count())
	}
	run.stopAndWait(time.Second)
}

// TestRenewLeaseReturnsFalseWhenTakenOver 校验租约被接管后续租失败并最终暂停。
func TestRenewLeaseReturnsFalseWhenTakenOver(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	if err := m.acquireLease(run, false); err != nil {
		t.Fatal(err)
	}
	doc := leaseDoc{
		Owner:     "other-instance",
		RunID:     "other-run",
		Slug:      run.slug,
		UpdatedAt: time.Now().Format(time.RFC3339),
		ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339),
	}
	raw, _ := json.Marshal(doc)
	if err := leaseWriteFile(leasePath(root, run.slug), append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	run.mu.Lock()
	run.leaseAt = time.Now().Add(-leaseRenew - time.Second)
	run.mu.Unlock()

	for i := 0; i < leaseFailureLimit; i++ {
		if m.renewLease(run, 0) {
			t.Fatalf("第 %d 次续租失败时应返回 false", i+1)
		}
	}
	if got := run.state(); got != "paused" {
		t.Fatalf("连续续租失败后应暂停，实际 %q", got)
	}
}

// TestReleaseLeaseHonorsOwnership 校验释放只删除“本实例 + 本 run”的租约。
func TestReleaseLeaseHonorsOwnership(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	if err := m.acquireLease(run, false); err != nil {
		t.Fatal(err)
	}
	other := &pipelineRun{root: run.root, slug: run.slug, runID: "another-run"}
	m.releaseLease(other)
	if lease := activeLease(root, run.slug); lease.RunID != run.runID {
		t.Fatalf("其他 run 不得删除本 run 的租约，实际 %+v", lease)
	}
	m.releaseLease(run)
	if lease := activeLease(root, run.slug); lease.Owner != "" {
		t.Fatalf("归属者释放后租约应消失，实际仍由 %s 持有", lease.Owner)
	}
}

// TestConcurrentAcquireLeaseSingleWinner 校验两个实例并发获取租约时只有一个成功。
func TestConcurrentAcquireLeaseSingleWinner(t *testing.T) {
	root := t.TempDir()
	mA, runA := newPipelineTestManager(root)
	mB, runB := newPipelineTestManager(root)
	mA.instanceID = "instance-a"
	mB.instanceID = "instance-b"
	runA.runID = "run-a"
	runB.runID = "run-b"
	runB.root, runB.slug = runA.root, runA.slug

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, pair := range []struct {
		m   *PipelineManager
		run *pipelineRun
	}{{mA, runA}, {mB, runB}} {
		wg.Add(1)
		go func(m *PipelineManager, run *pipelineRun) {
			defer wg.Done()
			<-start
			errs <- m.acquireLease(run, false)
		}(pair.m, pair.run)
	}
	close(start)
	wg.Wait()
	close(errs)

	success, conflicts := 0, 0
	for err := range errs {
		if err == nil {
			success++
		} else if strings.Contains(err.Error(), "另一个 AgentDeck 实例") {
			conflicts++
		} else {
			t.Fatalf("并发获取出现意外错误: %v", err)
		}
	}
	if success != 1 || conflicts != 1 {
		t.Fatalf("并发获取应 1 成功 1 冲突，实际 success=%d conflicts=%d", success, conflicts)
	}
}

// TestConcurrentAcquireLeaseRelease 校验多轮并发获取 / 释放后租约仍完整，
// 且不会因为锁文件残留而卡死。
func TestConcurrentAcquireLeaseRelease(t *testing.T) {
	root := t.TempDir()
	m, _ := newPipelineTestManager(root)
	const workers = 8
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			run := &pipelineRun{root: root, slug: "demo", runID: fmt.Sprintf("run-%d", i)}
			for j := 0; j < 5; j++ {
				if err := m.acquireLease(run, false); err != nil {
					errs <- err
					return
				}
				m.releaseLease(run)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		// 同实例互相覆盖是允许的；只有跨实例冲突才应报错，这里不应出现。
		t.Fatalf("同实例并发获取/释放不应失败: %v", err)
	}
}

// TestStaleLockReclaimAtomic 校验两个实例同时回收 stale 锁时只有一次 rename 成功，
// 且回收后锁路径是干净的（不会误删之后新建的锁）。
func TestStaleLockReclaimAtomic(t *testing.T) {
	root := t.TempDir()
	lock := leaseLockPath(root, "demo")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-2 * leaseLockTimeout)
	if err := os.WriteFile(lock, []byte("crashed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lock, stale, stale); err != nil {
		t.Fatal(err)
	}

	const workers = 8
	results := make(chan bool, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- reclaimStaleLock(lock)
		}()
	}
	wg.Wait()
	close(results)
	success := 0
	for ok := range results {
		if ok {
			success++
		}
	}
	if success != 1 {
		t.Fatalf("并发回收 stale 锁应只有 1 次成功，实际 %d", success)
	}
	if _, err := os.Stat(lock); !os.IsNotExist(err) {
		t.Fatalf("回收后锁路径应为空，实际 err=%v", err)
	}
}

// TestLeaseLockStaleReclaimExclusive 校验带 stale 锁的并发临界区仍严格互斥。
func TestLeaseLockStaleReclaimExclusive(t *testing.T) {
	root := t.TempDir()
	lock := leaseLockPath(root, "demo")
	if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
		t.Fatal(err)
	}
	stale := time.Now().Add(-2 * leaseLockTimeout)
	if err := os.WriteFile(lock, []byte("crashed"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(lock, stale, stale); err != nil {
		t.Fatal(err)
	}

	var active, maxActive atomic.Int32
	const workers = 12
	var wg sync.WaitGroup
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs <- withLeaseLock(root, "demo", func() error {
				n := active.Add(1)
				for {
					old := maxActive.Load()
					if n <= old || maxActive.CompareAndSwap(old, n) {
						break
					}
				}
				time.Sleep(2 * time.Millisecond)
				active.Add(-1)
				return nil
			})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("并发临界区不应失败: %v", err)
		}
	}
	if got := maxActive.Load(); got != 1 {
		t.Fatalf("临界区应严格互斥，最大并发 %d", got)
	}
}

// TestStopWaitsForInflightStepAndKeepsStopped 覆盖高优先问题：
// 人为把 step 的状态写回卡住，Stop 必须等它结束才返回；返回后不再写入状态、
// 不再关闭 PTY，且内存状态保持 stopped。
func TestStopWaitsForInflightStepAndKeepsStopped(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	// TASK-01 已完成且产物 / 交接包齐全，step 会先收尾终端、再写下一阶段状态。
	art := filepath.Join(root, "artifacts", run.slug, "01-requirement", "report.md")
	if err := os.MkdirAll(filepath.Dir(art), 0o755); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, art, "# 需求\n")
	writeHandoff(t, root, run.slug, "TASK-01", handoffFixture)
	writeWorkflowState(t, root, run.slug, map[string]any{
		"current_stage": "TASK-01",
		"last_event":    "workflow_initialized",
		"stages":        stageStatuses("pending", map[string]string{"TASK-01": "completed"}),
	})
	session := addPipelineTestSession(m, "s1", "stage output", "running")
	run.sessions["TASK-01"] = "s1"
	m.acquireSlot(run, "TASK-01", 2)
	m.runs[pipeKey(root, run.slug)] = run

	gen, cancel, done, ok := run.claimLoop()
	if !ok {
		t.Fatal("claimLoop 应成功")
	}
	_ = cancel

	oldWriter := stateFileWriter
	t.Cleanup(func() { stateFileWriter = oldWriter })
	var writes atomic.Int32
	writeStarted := make(chan struct{})
	releaseWrite := make(chan struct{})
	var once sync.Once
	stateFileWriter = func(path string, data []byte, perm os.FileMode) error {
		n := writes.Add(1)
		if n == 1 {
			once.Do(func() { close(writeStarted) })
			<-releaseWrite
		}
		return oldWriter(path, data, perm)
	}

	stepErr := make(chan error, 1)
	go func() { stepErr <- m.step(run, gen) }()
	select {
	case <-writeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("等待 step 状态写回超时")
	}

	stopDone := make(chan struct{})
	go func() {
		m.Stop(root, run.slug)
		close(stopDone)
	}()
	select {
	case <-stopDone:
		t.Fatal("Stop 不应在在途 step 写回完成之前返回")
	case <-time.After(100 * time.Millisecond):
	}

	close(releaseWrite)
	if err := <-stepErr; err != nil {
		t.Fatalf("step 返回错误: %v", err)
	}
	select {
	case <-stopDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop 未返回")
	}

	if got := run.state(); got != "stopped" {
		t.Fatalf("Stop 返回后状态应保持 stopped，实际 %q", got)
	}
	writesAfterStop := writes.Load()
	closesAfterStop := session.pty.(*stubPty).closes
	time.Sleep(50 * time.Millisecond)
	if writes.Load() != writesAfterStop {
		t.Fatal("Stop 返回后仍发生了状态文件写入")
	}
	if session.pty.(*stubPty).closes != closesAfterStop {
		t.Fatal("Stop 返回后仍关闭了 PTY")
	}

	// 旧代次的 step 再被调用也必须静默退出，不能覆盖 stopped 或产生写回。
	if err := m.step(run, gen); err != nil {
		t.Fatalf("旧代次 step 应安静返回，实际 %v", err)
	}
	if writes.Load() != writesAfterStop {
		t.Fatal("旧代次 step 在 Stop 后仍写入了状态文件")
	}
	if session.pty.(*stubPty).closes != closesAfterStop {
		t.Fatal("旧代次 step 在 Stop 后仍关闭了 PTY")
	}
	if got := run.state(); got != "stopped" {
		t.Fatalf("旧代次 step 覆盖了 stopped，实际 %q", got)
	}
	run.retireLoop(done)
}

// TestResumeFailsWhenLoopCannotRetire 校验旧循环超时未退出时 ensureLoop 上抛错误，
// Resume 保持原状态、不标 running，并释放本次获取的租约。
func TestResumeFailsWhenLoopCannotRetire(t *testing.T) {
	oldTimeout := loopRetireTimeout
	loopRetireTimeout = 10 * time.Millisecond
	t.Cleanup(func() { loopRetireTimeout = oldTimeout })

	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	m.runs[pipeKey(root, run.slug)] = run
	run.set("stopped", "已停止")
	run.mu.Lock()
	run.loopRunning = true
	run.loopDone = make(chan struct{})
	run.mu.Unlock()

	err := m.Resume(root, run.slug)
	if err == nil || !strings.Contains(err.Error(), "循环") {
		t.Fatalf("循环未退出时 Resume 应返回错误，实际 %v", err)
	}
	if got := run.state(); got != "stopped" {
		t.Fatalf("循环未确认启动时不得标 running，实际 %q", got)
	}
	if lease := activeLease(root, run.slug); lease.Owner != "" {
		t.Fatalf("Resume 失败后应释放本次获取的租约，实际仍由 %s 持有", lease.Owner)
	}
}

// TestRejectReleasesLeaseOnWriteFailure 校验 Reject 在 acquireLease 成功后写打回原因失败时
// 释放本次获取的租约，不留下空占的租约。
func TestRejectReleasesLeaseOnWriteFailure(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	run.set("stopped", "已停止")
	m.runs[pipeKey(root, run.slug)] = run
	writeWorkflowState(t, root, run.slug, map[string]any{
		"current_stage": "TASK-03",
		"stages":        stageStatuses("pending", nil),
	})

	dir := filepath.Join(root, "artifacts", run.slug, ".agentdeck")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// 把 reject 目录的位置放成普通文件：acquireLease 仍能写 lease.json，
	// 但紧随其后的 writeRejectReason 必然 MkdirAll 失败。
	if err := os.WriteFile(filepath.Join(dir, "reject"), []byte("blocked"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, err := m.Reject(root, run.slug, "TASK-03", "TASK-02", "请补测试")
	if err == nil {
		t.Fatal("写打回原因失败时 Reject 应返回错误")
	}
	if lease := activeLease(root, run.slug); lease.Owner != "" {
		t.Fatalf("Reject 失败后应释放租约，实际仍由 %s 持有", lease.Owner)
	}
	if got := run.state(); got != "stopped" {
		t.Fatalf("Reject 失败不应改变状态，实际 %q", got)
	}
}

// assertNoQuarantine 断言目录里没有遗留的隔离副本。
func assertNoQuarantine(t *testing.T, lock, kind string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Dir(lock))
	if err != nil {
		t.Fatal(err)
	}
	prefix := filepath.Base(lock) + "." + kind + "-"
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			t.Fatalf("隔离副本未清理: %s", entry.Name())
		}
	}
}

// TestStaleLockReclaimKeepsReplacement 覆盖「旧锁被替换」的两个时点：
// rename 隔离之前 / 之后（身份判定之前）路径被换成新锁，回收都必须保护新锁。
func TestStaleLockReclaimKeepsReplacement(t *testing.T) {
	cases := []struct {
		when      string
		reclaimed bool
	}{
		// 隔离前替换：rename 搬走的是新锁，身份不符，必须原样恢复。
		{when: "before-rename", reclaimed: false},
		// 隔离后替换：rename 搬走的是旧锁，身份匹配，只删除隔离副本，新锁留在路径上。
		{when: "after-rename", reclaimed: true},
	}
	for _, tc := range cases {
		t.Run(tc.when, func(t *testing.T) {
			root := t.TempDir()
			lock := leaseLockPath(root, "demo")
			if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
				t.Fatal(err)
			}
			stale := time.Now().Add(-2 * leaseLockTimeout)
			if err := os.WriteFile(lock, []byte("crashed"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(lock, stale, stale); err != nil {
				t.Fatal(err)
			}

			var replaced bool
			replace := func() {
				if replaced {
					return
				}
				replaced = true
				_ = os.Remove(lock)
				_ = os.WriteFile(lock, []byte("fresh-owner"), 0o644)
			}
			switch tc.when {
			case "before-rename":
				leaseReclaimBeforeRenameHook = replace
			case "after-rename":
				leaseReclaimAfterRenameHook = replace
			}
			t.Cleanup(func() {
				leaseReclaimBeforeRenameHook = nil
				leaseReclaimAfterRenameHook = nil
			})

			if got := reclaimStaleLock(lock); got != tc.reclaimed {
				t.Fatalf("回收结果应为 %v，实际 %v", tc.reclaimed, got)
			}
			raw, err := os.ReadFile(lock)
			if err != nil {
				t.Fatalf("有效新锁不应被删除: %v", err)
			}
			if string(raw) != "fresh-owner" {
				t.Fatalf("有效新锁内容被破坏: %q", raw)
			}
			assertNoQuarantine(t, lock, "stale")
		})
	}
}

// TestReleaseLeaseLockKeepsReplacement 校验释放锁时先隔离再复核 inode / token：
// 读取 token 之后、或 rename 隔离之后锁被替换，都绝不能误删新锁。
func TestReleaseLeaseLockKeepsReplacement(t *testing.T) {
	for _, when := range []string{"before-rename", "after-rename"} {
		t.Run(when, func(t *testing.T) {
			root := t.TempDir()
			lock := leaseLockPath(root, "demo")
			if err := os.MkdirAll(filepath.Dir(lock), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(lock, []byte("owner-token"), 0o644); err != nil {
				t.Fatal(err)
			}
			replace := func() {
				_ = os.Remove(lock)
				_ = os.WriteFile(lock, []byte("new-owner-token"), 0o644)
			}
			switch when {
			case "before-rename":
				leaseReleaseBeforeRenameHook = replace
			case "after-rename":
				leaseReleaseAfterRenameHook = replace
			}
			t.Cleanup(func() {
				leaseReleaseBeforeRenameHook = nil
				leaseReleaseAfterRenameHook = nil
			})

			releaseLeaseLock(lock, "owner-token")
			raw, err := os.ReadFile(lock)
			if err != nil {
				t.Fatalf("替换后的新锁不应被删除: %v", err)
			}
			if string(raw) != "new-owner-token" {
				t.Fatalf("替换后的新锁内容被破坏: %q", raw)
			}
			assertNoQuarantine(t, lock, "release")
		})
	}
}
