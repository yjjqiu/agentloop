package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeWorkflowState(t *testing.T, root, slug string, doc map[string]any) string {
	t.Helper()
	dir := filepath.Join(root, "artifacts", slug)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "workflow-state.json")
	raw, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(raw, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func stageStatuses(defaultStatus string, overrides map[string]string) map[string]any {
	stages := map[string]any{}
	for _, key := range stageOrder {
		status := defaultStatus
		if want, ok := overrides[key]; ok {
			status = want
		}
		stages[key] = map[string]any{"status": status}
	}
	return stages
}

// TestStepRejectsUnknownStage 校验未知 current_stage 不会被零值 stageMeta 派发。
func TestStepRejectsUnknownStage(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	writeWorkflowState(t, root, run.slug, map[string]any{
		"current_stage": "TASK-99",
		"stages":        stageStatuses("pending", nil),
	})

	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() != "paused" {
		t.Fatalf("未知阶段应 paused，实际 %q", run.state())
	}
	if msg := runMessage(run); !strings.Contains(msg, "不在阶段模型") {
		t.Fatalf("暂停提示应说明未知阶段: %s", msg)
	}
	if run.session("TASK-99") != "" {
		t.Fatal("未知阶段不应派发终端")
	}
}

// TestStepCompletionInconsistentPauses 校验声称完成但仍有阶段未完成时转 paused。
func TestStepCompletionInconsistentPauses(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	writeWorkflowState(t, root, run.slug, map[string]any{
		"current_stage": "FINAL",
		"last_event":    "workflow_completed",
		"stages":        stageStatuses("completed", map[string]string{"TASK-03": "pending"}),
	})

	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() != "paused" {
		t.Fatalf("状态不一致时应 paused，实际 %q", run.state())
	}
	msg := runMessage(run)
	if !strings.Contains(msg, "状态不一致") || !strings.Contains(msg, "TASK-03") {
		t.Fatalf("提示应指出未完成阶段: %s", msg)
	}
}

// writeFinalStageArtifacts 写入最终阶段（TASK-05）的产物和完整交接包。
func writeFinalStageArtifacts(t *testing.T, root, slug string) {
	t.Helper()
	art := filepath.Join(root, "artifacts", slug, stageMeta[finalStage()].Dir, "knowledge.md")
	if err := os.MkdirAll(filepath.Dir(art), 0o755); err != nil {
		t.Fatal(err)
	}
	writeArtifact(t, art, "# 沉淀\n")
	writeHandoff(t, root, slug, finalStage(), handoffFixture)
}

// TestStepCompletionAllDone 校验六阶段都完成且最终阶段门禁通过时才允许 done。
func TestStepCompletionAllDone(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	writeFinalStageArtifacts(t, root, run.slug)
	writeWorkflowState(t, root, run.slug, map[string]any{
		"current_stage": "FINAL",
		"last_event":    "workflow_completed",
		"stages":        stageStatuses("completed", nil),
	})

	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() != "done" {
		t.Fatalf("全部完成且门禁通过时应 done，实际 %q（%s）", run.state(), runMessage(run))
	}
}

// TestStepCompletionRequiresFinalGate 校验 workflow_completed 不能绕过最终阶段的
// 产物 / 交接包门禁；缺失时最多在宽限期内保持 running，超时后 paused，绝不 done。
func TestStepCompletionRequiresFinalGate(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	writeWorkflowState(t, root, run.slug, map[string]any{
		"current_stage": "FINAL",
		"last_event":    "workflow_completed",
		"stages":        stageStatuses("completed", nil),
	})

	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() == "done" {
		t.Fatal("缺少最终阶段产物 / 交接包时不得标记 done")
	}
	if msg := runMessage(run); !strings.Contains(msg, "最终阶段门禁") {
		t.Fatalf("应说明最终阶段门禁未通过: %s", msg)
	}

	run.mu.Lock()
	run.gateStage = "FINAL"
	run.gateFailSince = time.Now().Add(-gateGracePeriod - time.Second)
	run.mu.Unlock()
	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() != "paused" {
		t.Fatalf("宽限期后仍缺失门禁应 paused，实际 %q", run.state())
	}
}

// TestStepCompletionRejectsUnknownStage 校验完成事件同样不能绕过未知 current_stage。
func TestStepCompletionRejectsUnknownStage(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	writeWorkflowState(t, root, run.slug, map[string]any{
		"current_stage": "TASK-99",
		"last_event":    "workflow_completed",
		"stages":        stageStatuses("completed", nil),
	})

	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() != "paused" || !strings.Contains(runMessage(run), "不在阶段模型") {
		t.Fatalf("完成事件中的未知阶段应 paused，实际 status=%q msg=%q", run.state(), runMessage(run))
	}
}

// TestStepCompletionRejectsStaleFinalArtifact 校验显式复用旧 workspace 时，
// 早于本 run 开始时间的最终产物不能直接放行。
func TestStepCompletionRejectsStaleFinalArtifact(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	old := time.Now().Add(-2 * time.Hour)
	run.startedAt = time.Now()
	writeFinalStageArtifacts(t, root, run.slug)
	if err := os.Chtimes(filepath.Join(root, "artifacts", run.slug, stageMeta[finalStage()].Dir, "knowledge.md"), old, old); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(handoffPath(run, finalStage()), old, old); err != nil {
		t.Fatal(err)
	}
	writeWorkflowState(t, root, run.slug, map[string]any{
		"current_stage": "FINAL",
		"last_event":    "workflow_completed",
		"stages":        stageStatuses("completed", nil),
	})

	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() == "done" {
		t.Fatal("旧 workspace 的历史产物不得直接完成")
	}
	if msg := runMessage(run); !strings.Contains(msg, "早于本 run 开始时间") {
		t.Fatalf("应说明产物过期: %s", msg)
	}
}

// TestStepStateReadFailureRetriesThenPauses 校验瞬时读失败在窗口内保持 running，
// 超过窗口才转 paused（不是终止态 error）并回收当前阶段终端。
func TestStepStateReadFailureRetriesThenPauses(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	session := addPipelineTestSession(m, "s1", "running", "running")
	run.setStage("TASK-01")
	run.setSession("TASK-01", "s1")
	m.acquireSlot(run, "TASK-01", 2)

	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() != "running" {
		t.Fatalf("窗口内应保持 running，实际 %q", run.state())
	}
	if msg := runMessage(run); !strings.Contains(msg, "暂时不可读") {
		t.Fatalf("应提示状态文件暂时不可读: %s", msg)
	}
	if session.pty.(*stubPty).closed {
		t.Fatal("窗口内不应提前关闭终端")
	}

	run.mu.Lock()
	run.stateReadFail = time.Now().Add(-stateRetryWindow - time.Second)
	run.mu.Unlock()
	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() != "paused" {
		t.Fatalf("持续超过窗口应转 paused，实际 %q", run.state())
	}
	if !session.pty.(*stubPty).closed {
		t.Fatal("转 paused 时必须回收当前阶段终端")
	}
	if msg := runMessage(run); !strings.Contains(msg, "不可读") {
		t.Fatalf("暂停提示应说明状态文件不可读: %s", msg)
	}
}

// TestStepStateRecovery 校验状态文件恢复可读后继续推进，并清掉失败计时。
func TestStepStateRecovery(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)

	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() != "running" {
		t.Fatalf("读失败时应先 running 重试，实际 %q", run.state())
	}

	writeFinalStageArtifacts(t, root, run.slug)
	writeWorkflowState(t, root, run.slug, map[string]any{
		"current_stage": "FINAL",
		"last_event":    "workflow_completed",
		"stages":        stageStatuses("completed", nil),
	})
	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() != "done" {
		t.Fatalf("状态恢复后应继续推进到 done，实际 %q", run.state())
	}
	run.mu.Lock()
	failSince := run.stateReadFail
	run.mu.Unlock()
	if !failSince.IsZero() {
		t.Fatal("读成功后应清掉 stateReadFail 计时")
	}
}

// TestStateUnreadableStillHonorsStageTimeout 校验状态不可读时阶段硬超时仍然生效。
func TestStateUnreadableStillHonorsStageTimeout(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	m.app.config.Pipelines[root] = PipelineConfig{StageTimeoutMin: 1}
	session := addPipelineTestSession(m, "s1", "spam", "running")
	run.setStage("TASK-01")
	run.setSession("TASK-01", "s1")
	run.mu.Lock()
	run.dispatched["TASK-01"] = time.Now().Add(-2 * time.Minute)
	run.mu.Unlock()
	m.acquireSlot(run, "TASK-01", 2)

	if err := m.step(run, 0); err != nil {
		t.Fatal(err)
	}
	if run.state() != "paused" {
		t.Fatalf("超时后应 paused，实际 %q", run.state())
	}
	if !session.pty.(*stubPty).closed {
		t.Fatal("状态不可读时也必须按硬超时回收终端")
	}
	if msg := runMessage(run); !strings.Contains(msg, "超过上限") {
		t.Fatalf("提示应说明超过运行上限: %s", msg)
	}
}

// TestStateWriteFailureRetriesThenErrors 校验 status 写失败也按窗口重试，
// 窗口内 / 超时后都必须返回错误让调用方停止推进，超时才转 error。
func TestStateWriteFailureRetriesThenErrors(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	session := addPipelineTestSession(m, "s1", "running", "running")
	run.setStage("TASK-01")
	run.setSession("TASK-01", "s1")
	m.acquireSlot(run, "TASK-01", 2)

	err := m.handleStateWriteFailure(run, errors.New("rename conflict"))
	if !errors.Is(err, errStateWriteRetry) {
		t.Fatalf("窗口内写失败应返回可重试哨兵，实际 %v", err)
	}
	if run.state() != "running" || !strings.Contains(runMessage(run), "暂时无法写入") {
		t.Fatalf("窗口内写失败应保持 running 并重试，实际 status=%q msg=%q", run.state(), runMessage(run))
	}
	if session.pty.(*stubPty).closed {
		t.Fatal("窗口内不应回收终端")
	}

	run.mu.Lock()
	run.stateWriteFail = time.Now().Add(-stateRetryWindow - time.Second)
	run.mu.Unlock()
	err = m.handleStateWriteFailure(run, errors.New("disk full"))
	if !errors.Is(err, errStateWriteAbort) {
		t.Fatalf("超时后应返回中止哨兵，实际 %v", err)
	}
	if run.state() != "error" || !session.pty.(*stubPty).closed {
		t.Fatalf("持续写失败应转 error 并回收终端，status=%q closed=%v",
			run.state(), session.pty.(*stubPty).closed)
	}
}

// TestStepWriteFailureDoesNotMarkDone 覆盖真实调用路径：最终阶段门禁通过后写 FINAL 失败时，
// step 必须返回错误，既不能 releaseLease / set done，也不能切阶段。
func TestStepWriteFailureDoesNotMarkDone(t *testing.T) {
	root := t.TempDir()
	m, run := newPipelineTestManager(root)
	run.runID = "run-write-fail"
	writeFinalStageArtifacts(t, root, run.slug)
	writeWorkflowState(t, root, run.slug, map[string]any{
		"current_stage": finalStage(),
		"last_event":    finalStage() + "_completed",
		"stages":        stageStatuses("pending", map[string]string{finalStage(): "completed"}),
	})
	if err := m.acquireLease(run, false); err != nil {
		t.Fatal(err)
	}
	stateFileWriter = func(string, []byte, os.FileMode) error {
		return errors.New("disk full")
	}
	t.Cleanup(func() { stateFileWriter = atomicWriteFile })

	err := m.step(run, 0)
	if !errors.Is(err, errStateWriteRetry) {
		t.Fatalf("写失败应返回可重试哨兵，实际 %v", err)
	}
	if run.state() == "done" {
		t.Fatal("写失败时不得标记 done")
	}
	if run.state() != "running" {
		t.Fatalf("窗口内应保持 running，实际 %q", run.state())
	}
	if lease := activeLease(root, run.slug); lease.RunID != run.runID {
		t.Fatalf("写失败时不得释放租约，实际 %+v", lease)
	}

	// 超过重试窗口后：handler 设置终态 error，调用方必须停止且不能覆盖。
	run.mu.Lock()
	run.stateWriteFail = time.Now().Add(-stateRetryWindow - time.Second)
	run.mu.Unlock()
	err = m.step(run, 0)
	if !errors.Is(err, errStateWriteAbort) {
		t.Fatalf("超时后应返回中止哨兵，实际 %v", err)
	}
	if run.state() != "error" {
		t.Fatalf("超时后应保持 handler 设置的 error，实际 %q", run.state())
	}
	if msg := runMessage(run); !strings.Contains(msg, "无法写入") {
		t.Fatalf("终态诊断信息被覆盖: %s", msg)
	}
	if lease := activeLease(root, run.slug); lease.RunID != "" {
		t.Fatalf("持续写失败后应释放本 run 租约，实际 %+v", lease)
	}
}
